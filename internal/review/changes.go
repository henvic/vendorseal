package review

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"iter"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/henvic/vendorseal/internal/tool"
)

// A blob identifies the exact bytes Git stores, plus their file mode.
type blob struct{ mode, id string }

// Change identifies a dependency file and its revisions in this session.
type Change struct {
	Module, OldVersion, NewVersion string
	Path, Status                   string
	GeneratedManifest              bool // modules.txt supplied only by temporary snapshots
	before, after                  blob
	disk                           blob // original working bytes and mode for revalidation
}

// InBase reports whether the file exists in the base revision.
func (c Change) InBase() bool { return c.before.id != "" }

// RegularWorkingFile reports whether the working side is a regular file.
func (c Change) RegularWorkingFile() bool { return c.after.id != "" && c.after.mode != "120000" }

// ComparisonID identifies the path and the contents and Git modes on both
// sides, independently of other files, commits, and diff presentation.
func (c Change) ComparisonID() string {
	data := strings.Join([]string{c.Path, c.before.mode, c.before.id, c.after.mode, c.after.id}, "\x00")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

// Session owns a comparison against a pinned Git tree and any generated snapshots.
// Changes and Inventory are in module and path order. Callers must treat them as read-only.
type Session struct {
	Dir            string
	Workspace      bool // the review is rooted at go.work, even when reading vendor/ directly
	git            gitTool
	repo, rel      string // physical worktree and path of the reviewed module or workspace within it
	Changes        []Change
	Inventory      []Change  // complete inventory when browsing dependency source
	VendorManifest string    // working vendor/modules.txt, captured with Inventory
	views          viewCache // enabled for interactive use

	// Generated trees are immutable for the lifetime of this review.
	temp                       string
	tree                       string // resolved Git tree used for the base, even if the ref moves
	base, work                 dependencySource
	baseManifest, workManifest string // manifest actually used to generate each snapshot
}

type gitTool struct {
	binary, path, execPath string
}

// Relocated Git installations can supply their helper directory. Git prepends
// it to PATH, so only accept a single trusted, absolute directory.
func gitExecPath(tools tool.Path) string {
	dir, err := tools.Resolve(os.Getenv("GIT_EXEC_PATH"))
	if err != nil || strings.ContainsRune(dir, os.PathListSeparator) {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

func (git gitTool) env(env []string) []string {
	env = slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(strings.ToUpper(key), "GIT_") || strings.EqualFold(key, "PATH")
	})
	if git.execPath != "" {
		env = append(env, "GIT_EXEC_PATH="+git.execPath)
	}
	return append(env, "PATH="+git.path, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
}

func (git gitTool) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	opts := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "protocol.allow=never"}
	cmd := tool.Command(ctx, git.binary, append(opts, args...)...)
	cmd.Dir = dir
	cmd.Env = git.env(cmd.Environ())
	return cmd
}

func (git gitTool) output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return tool.Output(git.command(ctx, dir, args...))
}

func exitCode(err error, code int) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	return ok && exit.ExitCode() == code
}

// Resolve the user's ref once for discovery, generation and blob reads.
func (git gitTool) baseTree(ctx context.Context, dir, base string) (string, error) {
	ref := base
	if ref == "" {
		ref = "HEAD"
	}
	tree, err := git.output(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{tree}")
	if err != nil {
		if base == "" && exitCode(err, 1) {
			return "", nil // unborn branch
		}
		return "", fmt.Errorf("resolve Git base %q: %w", ref, err)
	}
	return strings.TrimSpace(string(tree)), nil
}

// ls-tree returns paths relative to the selected module or workspace.
func (git gitTool) baseFiles(ctx context.Context, dir, tree string) (map[string]blob, error) {
	files := make(map[string]blob)
	out, err := git.output(ctx, dir, "ls-tree", "-rz", tree, "--", "vendor")
	if err != nil {
		return nil, err
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		header, name, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[1] != "blob" || !strings.HasPrefix(name, "vendor/") {
			return nil, fmt.Errorf("unsupported vendored Git entry %q", name)
		}
		files[name] = blob{mode: fields[0], id: fields[2]}
	}
	return files, nil
}

func readWorking(root *os.Root, name string, info fs.FileInfo, sha256Repo bool) (blob, []byte, error) {
	var data []byte
	var err error
	mode := "100644"
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		var target string
		target, err = root.Readlink(name)
		data = []byte(target)
		mode = "120000"
	case info.Mode().IsRegular():
		data, err = root.ReadFile(name)
		if info.Mode().Perm()&0100 != 0 {
			mode = "100755"
		}
	default:
		return blob{}, nil, fmt.Errorf("unsupported file type for %q: %s", name, info.Mode().Type())
	}
	if err != nil {
		return blob{}, nil, err
	}
	return blob{mode: mode, id: blobID(data, sha256Repo)}, data, nil
}

func blobID(data []byte, sha256Repo bool) string {
	var h hash.Hash = sha1.New() // Git object identity, not a trust decision.
	if sha256Repo {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type checkout struct {
	git                          gitTool
	dir                          string
	ignoreMode, plainLinks, crlf bool
	index                        map[string]checkoutEntry
}

type checkoutEntry struct {
	mode, endings, attr string
}

func (git gitTool) readCheckout(ctx context.Context, dir string) (*checkout, error) {
	c := &checkout{git: git, dir: dir}
	out, err := git.output(ctx, dir, "config", "-z", "--get-regexp", `^core\.(filemode|symlinks|autocrlf)$`)
	if err != nil && !exitCode(err, 1) {
		return nil, err
	}
	for record := range strings.SplitSeq(string(out), "\x00") {
		key, value, explicit := strings.Cut(record, "\n")
		var enabled bool
		switch strings.ToLower(value) {
		case "true", "yes", "on", "input":
			enabled = true
		case "":
			enabled = !explicit
		default:
			n, _ := strconv.ParseInt(value, 0, 64)
			enabled = n != 0
		}
		switch key {
		case "core.filemode":
			c.ignoreMode = !enabled
		case "core.symlinks":
			c.plainLinks = !enabled
		case "core.autocrlf":
			c.crlf = enabled
		}
	}
	return c, nil
}

// Fetch index metadata only for checkouts that need it. Asking for the index
// EOL classification and attributes does not execute a content filter.
func (c *checkout) readIndex(ctx context.Context) error {
	out, err := c.git.output(ctx, c.dir, "ls-files", "-z", "--format=%(stage) %(objectmode) %(eolinfo:index) %(eolattr)%x09%(path)", "--", "vendor")
	if err != nil {
		return err
	}
	c.index = make(map[string]checkoutEntry)
	for record := range strings.SplitSeq(string(out), "\x00") {
		header, name, _ := strings.Cut(record, "\t")
		header, ok := strings.CutPrefix(header, "0 ")
		if !ok {
			continue
		}
		mode, header, _ := strings.Cut(header, " ")
		endings, attr, _ := strings.Cut(header, " ")
		c.index[name] = checkoutEntry{mode, endings, attr}
	}
	return nil
}

func (c *checkout) workingBlob(ctx context.Context, name string, disk blob, data []byte, sha256Repo bool) (blob, error) {
	if disk.mode == "120000" {
		return disk, nil
	}
	crlf := bytes.Contains(data, []byte("\r\n")) && !bytes.ContainsRune(data, 0)
	if !c.ignoreMode && !c.plainLinks && !crlf {
		return disk, nil
	}
	if c.index == nil {
		if err := c.readIndex(ctx); err != nil {
			return blob{}, err
		}
	}
	entry := c.index[name]
	b := disk
	if c.plainLinks && entry.mode == "120000" {
		b.mode = "120000"
		return b, nil
	}
	if c.ignoreMode {
		b.mode = "100644"
		if entry.mode == "100755" {
			b.mode = entry.mode
		}
	}
	// Normalize an ordinary CRLF text checkout. Keep opaque data, mixed
	// endings, and files with CRLF already stored in the index byte-exact.
	if crlf && (entry.endings == "lf" || entry.endings == "none") &&
		(strings.HasPrefix(entry.attr, "text") || (entry.attr == "" && c.crlf)) {
		lf := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		if checkoutText(lf) && len(data)-len(lf) == bytes.Count(lf, []byte("\n")) {
			b.id = blobID(lf, sha256Repo)
		}
	}
	return b, nil
}

// Apply Git's byte-based text heuristic to LF content. A lone CR, NUL or
// more than one nonprinting byte per 128 printable bytes indicates binary.
func checkoutText(lf []byte) bool {
	printable, controls := 0, 0
	for i, b := range lf {
		switch b {
		case 0, '\r':
			return false
		case '\n':
		case '\b', '\t', '\f', '\x1b':
			printable++
		default:
			if b >= ' ' && b != 0x7f {
				printable++
			} else if b != 0x1a || i != len(lf)-1 {
				controls++
			}
		}
	}
	return controls <= printable/128
}

// ModuleVersions reads vendor/modules.txt. Workspace members can require
// different versions of a module. The header with package entries identifies
// the vendored version. For modules without packages, keep the first versioned
// header so a trailing unused replacement cannot override it.
func ModuleVersions(data []byte) map[string]string {
	versions := make(map[string]string)
	var module, version string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if header, ok := strings.CutPrefix(line, "# "); ok {
			module = ""
			fields := strings.Fields(header)
			if len(fields) < 2 || fields[1] == "=>" {
				continue
			}
			module, version = fields[0], strings.Join(fields[1:], " ")
			if versions[module] == "" {
				versions[module] = version
			}
		} else if module != "" && line != "" && line[0] != '#' {
			versions[module] = version
			module = ""
		}
	}
	return versions
}

func ModuleForPath(name string, versions map[string]string) string {
	for p := path.Dir(strings.TrimPrefix(name, "vendor/")); p != "."; p = path.Dir(p) {
		if _, ok := versions[p]; ok {
			return p
		}
	}
	return "vendor"
}

var errNoVendor = errors.New("no vendor directory in either revision")

// A side may have neither a vendor tree nor a Go manifest, for example
// before a module was introduced. That side contributes an empty baseline.
type dependencySource string

const (
	emptySource     dependencySource = "empty"
	generatedSource dependencySource = "generated"
	vendorSource    dependencySource = "vendor/"
)

func (git gitTool) historicalSource(ctx context.Context, dir, tree string) (dependencySource, error) {
	source := emptySource
	if tree == "" {
		return source, nil
	}
	out, err := git.output(ctx, dir, "ls-tree", "-z", tree, "--", "vendor", "go.mod", "go.work")
	if err != nil {
		return emptySource, err
	}
	for record := range strings.SplitSeq(string(out), "\x00") {
		header, name, _ := strings.Cut(record, "\t")
		switch name {
		case "vendor":
			if !strings.HasPrefix(header, "040000 tree ") {
				return emptySource, errors.New("vendor in Git base must be a directory")
			}
			return vendorSource, nil
		case "go.mod", "go.work":
			// A regular file or a link is a blob. Resolve linked manifests
			// in the private checkout before reading them.
			if _, kind, _ := strings.Cut(header, " "); strings.HasPrefix(kind, "blob ") {
				source = generatedSource
			}
		}
	}
	return source, nil
}

func workingSource(repo, rel string) (dependencySource, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return emptySource, err
	}
	defer root.Close()
	if info, err := root.Lstat(filepath.Join(rel, "vendor")); err == nil {
		if !info.IsDir() {
			return emptySource, errors.New("vendor must be a directory")
		}
		return vendorSource, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return emptySource, err
	}
	for _, name := range []string{"go.work", "go.mod"} {
		if ok, err := regularManifest(root, filepath.Join(rel, name)); err != nil {
			return emptySource, err
		} else if ok {
			return generatedSource, nil
		}
	}
	return emptySource, nil
}

// When invoked inside a workspace member, its own vendor tree takes
// precedence over the enclosing workspace, even if only present in the base.
func (git gitTool) hasVendor(ctx context.Context, repo, dir, base string) (bool, error) {
	rel, err := filepath.Rel(repo, dir)
	if err != nil {
		return false, err
	}
	work, err := workingSource(repo, rel)
	if err != nil || work == vendorSource {
		return work == vendorSource, err
	}
	tree, err := git.baseTree(ctx, dir, base)
	if err != nil {
		return false, err
	}
	old, err := git.historicalSource(ctx, dir, tree)
	return old == vendorSource, err
}

// RepoRoot is the physical worktree used to resolve external tools.
func (r *Session) RepoRoot() string { return r.repo }

// HasBase reports whether the base revision contains dependency sources.
func (r *Session) HasBase() bool { return r.base != emptySource }

// ProjectName returns the module path when it is available.
func (r *Session) ProjectName(ctx context.Context) string {
	if m, err := workingManifest(ctx, r.repo, r.rel, "mod"); err == nil && m.Module.Path != "" {
		return m.Module.Path
	}
	return filepath.Base(r.Dir)
}

// Close releases the generated snapshots. Call it after all session users finish.
func (r *Session) Close() error {
	if r.temp == "" {
		return nil
	}
	return os.RemoveAll(r.temp)
}

// Sources identifies the base and working dependency trees when either was generated.
func (r *Session) Sources() (base, work string) {
	if r.base != generatedSource && r.work != generatedSource {
		return "", ""
	}
	return string(r.base), string(r.work)
}

// SourceInputs reports the manifest or directory used on each side, or "empty".
func (r *Session) SourceInputs() (base, work string) {
	return cmp.Or(r.baseManifest, string(r.base)), cmp.Or(r.workManifest, string(r.work))
}

func walkVendor(ctx context.Context, dir string, sha256Repo bool, visit func(string, blob, []byte) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), "vendor", func(name string, d fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, data, err := readWorking(root, name, info, sha256Repo)
		if err != nil {
			return err
		}
		return visit(name, b, data)
	})
}

func loadReviewFiles(ctx context.Context, dir, base string, all bool) (_ *Session, err error) {
	git, repo, rel, err := repoLocation(ctx, dir)
	if err != nil {
		return nil, err
	}
	tree, err := git.baseTree(ctx, dir, base)
	if err != nil {
		return nil, err
	}
	old, err := git.historicalSource(ctx, dir, tree)
	if err != nil {
		return nil, err
	}
	work, err := workingSource(repo, rel)
	if err != nil {
		return nil, err
	}
	if old == emptySource && work == emptySource {
		return nil, errNoVendor
	}
	format, err := git.output(ctx, dir, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	sha256Repo := strings.TrimSpace(string(format)) == "sha256"
	r := &Session{Dir: dir, git: git, repo: repo, rel: rel, tree: tree, base: old, work: work}
	if old == generatedSource || work == generatedSource {
		r.temp, err = os.MkdirTemp("", "vendorseal-")
		if err != nil {
			return nil, err
		}
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.Close())
		}
	}()

	files := []Change{}
	var oldManifest, newManifest []byte
	const manifest = "vendor/modules.txt"
	before := make(map[string]blob)
	switch old {
	case vendorSource:
		before, err = git.baseFiles(ctx, dir, tree)
		if err != nil {
			return nil, err
		}
		if b, ok := before[manifest]; ok && b.mode != "120000" {
			oldManifest, err = git.output(ctx, dir, "cat-file", "blob", b.id)
			if err != nil {
				return nil, err
			}
		}
	case generatedSource:
		r.baseManifest, err = git.generateVendor(ctx, repo, rel, tree, filepath.Join(r.temp, "base"))
		if err != nil {
			return nil, fmt.Errorf("prepare base dependency sources: %w", err)
		}
		err = walkVendor(ctx, filepath.Join(r.temp, "base"), sha256Repo, func(name string, b blob, data []byte) error {
			before[name] = b
			if name == manifest {
				oldManifest = data
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	workDir := dir
	var checkout *checkout
	switch work {
	case vendorSource:
		checkout, err = git.readCheckout(ctx, dir)
		if err != nil {
			return nil, err
		}
	case generatedSource:
		workDir = filepath.Join(r.temp, "work")
		r.workManifest, err = git.generateVendor(ctx, repo, rel, "", workDir)
		if err != nil {
			return nil, fmt.Errorf("prepare working dependency sources: %w", err)
		}
	}
	if work != emptySource {
		err = walkVendor(ctx, workDir, sha256Repo, func(name string, disk blob, data []byte) error {
			after := disk
			if checkout != nil {
				var err error
				after, err = checkout.workingBlob(ctx, name, disk, data, sha256Repo)
				if err != nil {
					return err
				}
			}
			if name == manifest && after.mode != "120000" {
				newManifest = data
			}
			old, ok := before[name]
			delete(before, name)
			status := "M"
			switch {
			case old == after:
				if !all {
					return nil
				}
				status = "="
			case !ok:
				status = "A"
			}
			files = append(files, Change{Path: name, Status: status, before: old, after: after, disk: disk})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for name, old := range before {
		files = append(files, Change{Path: name, Status: "D", before: old})
	}
	oldVersions, newVersions := ModuleVersions(oldManifest), ModuleVersions(newManifest)
	for i := range files {
		f := &files[i]
		if f.Path == manifest {
			inVendorTree := old == vendorSource && f.InBase() || work == vendorSource && f.after.id != ""
			f.GeneratedManifest = !inVendorTree
		}
		f.Module = ModuleForPath(f.Path, newVersions)
		if f.Status == "D" || f.Module == "vendor" {
			f.Module = ModuleForPath(f.Path, oldVersions)
		}
		f.OldVersion = oldVersions[f.Module]
		f.NewVersion = newVersions[f.Module]
	}
	sort.Slice(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if a.Module != b.Module {
			return a.Module < b.Module
		}
		return a.Path < b.Path
	})
	if all {
		r.Inventory = files
		r.VendorManifest = string(newManifest)
		for _, c := range r.Inventory {
			if c.Status != "=" {
				r.Changes = append(r.Changes, c)
			}
		}
	} else {
		r.Changes = files
	}
	return r, nil
}

func (r *Session) Patch(ctx context.Context, c Change) (string, error) {
	view, err := r.CachedFile(ctx, c)
	return view.Patch, err
}

// View holds the source and patch computed from the same file contents.
type View struct {
	Patch, PatchID   string
	Source, SourceID string
	Binary           bool
}

// Interactive requests can share completed views. Filesystem reads, Git
// commands and live-tree revalidation all run outside the cache lock.
type viewCache struct {
	mu    sync.Mutex
	files map[Change]View
}

func (v *viewCache) load(c Change) (View, bool) {
	if v == nil {
		return View{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	view, ok := v.files[c]
	return view, ok
}

func (v *viewCache) store(c Change, view View) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.files == nil {
		v.files = make(map[Change]View)
	}
	v.files[c] = view
}

var ErrChanged = errors.New("changed since opening the review; reopen to refresh")

// Lstat can resolve a different spelling on case-insensitive volumes.
// Match directory entries exactly, just as WalkDir does during discovery.
func exactEntry(root *os.Root, dir, name string) (fs.DirEntry, error) {
	d, err := root.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(32)
		for _, entry := range entries {
			if entry.Name() == name {
				return entry, nil
			}
		}
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// Match the file that WalkDir would discover. It skips directory symlinks
// and treats a file replaced by a directory as a deletion at its old path.
func vendorFile(root *os.Root, name string) (fs.FileInfo, error) {
	dir := "."
	for part := range strings.SplitSeq(name, "/") {
		entry, err := exactEntry(root, dir, part)
		if err != nil || entry == nil {
			return nil, err
		}
		dir = path.Join(dir, part)
		if !entry.IsDir() {
			if dir == name {
				return root.Lstat(dir)
			}
			break
		}
	}
	return nil, nil
}

func snapshotData(dir, name string, b blob) ([]byte, error) {
	if b.id == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if b.mode == "120000" {
		target, err := root.Readlink(name)
		return []byte(target), err
	}
	return root.ReadFile(name)
}

// withBaseReader supplies the base contents in file order. For a Git tree,
// the caller must consume every requested blob once and in the same order.
func (r *Session) withBaseReader(ctx context.Context, files []Change, use func(func(Change) ([]byte, error)) error) error {
	if r.base != vendorSource {
		return use(func(c Change) ([]byte, error) {
			return snapshotData(filepath.Join(r.temp, "base"), c.Path, c.before)
		})
	}
	// Stream the requested blobs in a single Git process.
	var ids strings.Builder
	for _, c := range files {
		if c.before.id != "" {
			ids.WriteString(c.before.id)
			ids.WriteByte('\n')
		}
	}
	cmd := r.git.command(ctx, r.Dir, "cat-file", "--batch=%(objectsize)")
	cmd.Stdin = strings.NewReader(ids.String())
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	reader := bufio.NewReader(out)
	err = use(func(c Change) ([]byte, error) {
		if !c.InBase() {
			return nil, nil
		}
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSuffix(header, "\n"))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("cannot read base blob %s for %q: %s", c.before.id, c.Path, strings.TrimSpace(header))
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		if end, err := reader.ReadByte(); err != nil || end != '\n' {
			return nil, fmt.Errorf("incomplete Git blob for %q", c.Path)
		}
		return data, nil
	})
	out.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.Join(err, waitErr)
}

func (r *Session) working(c Change) ([]byte, error) {
	if r.work == generatedSource {
		return snapshotData(filepath.Join(r.temp, "work"), c.Path, c.after)
	}
	root, err := os.OpenRoot(r.Dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := vendorFile(root, c.Path)
	if errors.Is(err, fs.ErrNotExist) {
		info, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info == nil && c.after.id == "" {
		return nil, nil
	}
	if info == nil || c.after.id == "" || (!info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0) {
		return nil, fmt.Errorf("%q %w", c.Path, ErrChanged)
	}
	b, data, err := readWorking(root, c.Path, info, len(c.after.id) == sha256.Size*2)
	if errors.Is(err, fs.ErrNotExist) || err == nil && b != c.disk {
		return nil, fmt.Errorf("%q %w", c.Path, ErrChanged)
	}
	if c.disk.id != c.after.id {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	}
	return data, err
}

// Validate checks that the live input still matches the reviewed change.
func (r *Session) Validate(c Change) error {
	if r.work == generatedSource {
		return nil
	}
	_, err := r.working(c)
	return err
}

// CachedFile reuses completed views while revalidating live working files.
func (r *Session) CachedFile(ctx context.Context, c Change) (View, error) {
	return r.readFile(ctx, c, &r.views)
}

// File reads a view without retaining its contents in the interactive cache.
func (r *Session) File(ctx context.Context, c Change) (View, error) {
	return r.readFile(ctx, c, nil)
}

func (r *Session) readFile(ctx context.Context, c Change, cache *viewCache) (View, error) {
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	view, cached := cache.load(c)
	if cached && r.work == generatedSource {
		return view, nil
	}
	current, err := r.working(c)
	if err != nil {
		return View{}, err
	}
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	if cached {
		return view, nil
	}
	if c.Status == "=" {
		return sourceView(current), nil
	}
	var old []byte
	if c.before.id != "" {
		if r.base == generatedSource {
			old, err = snapshotData(filepath.Join(r.temp, "base"), c.Path, c.before)
		} else {
			old, err = r.git.output(ctx, r.Dir, "cat-file", "blob", c.before.id)
		}
		if err != nil {
			return View{}, err
		}
	}

	patch, err := r.git.filePatch(ctx, c, old, current)
	if err != nil {
		return View{}, err
	}
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	source := current
	if c.after.id == "" {
		source = old
	}
	view = sourceView(source)
	view.Patch, view.PatchID = patch, PatchID(patch)
	cache.store(c, view)
	return view, nil
}

func sourceView(source []byte) View {
	if binaryPrefix(source) {
		return View{Binary: true}
	}
	if len(source) == 0 {
		return View{}
	}
	return View{Source: string(source), SourceID: fmt.Sprintf("%x", sha256.Sum256(source))}
}

// Git's binary heuristic looks for a NUL within the first 8000 bytes.
func binaryPrefix(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// Git's default bigFileThreshold also excludes larger inputs from text diffs.
const bigFileThreshold = 512 << 20

// With one empty side, Git emits one hunk containing the whole nonempty file.
func writeFileHunk(patch *strings.Builder, data []byte, prefix byte) {
	count := bytes.Count(data, []byte{'\n'})
	unterminated := data[len(data)-1] != '\n'
	if unterminated {
		count++
	}
	lines := "1"
	if count > 1 {
		lines += "," + strconv.Itoa(count)
	}
	old, current := "0,0", lines
	if prefix == '-' {
		old, current = lines, "0,0"
	}
	fmt.Fprintf(patch, "@@ -%s +%s @@\n", old, current)
	for line := range bytes.Lines(data) {
		patch.WriteByte(prefix)
		patch.Write(line)
	}
	if unterminated {
		patch.WriteString("\n\\ No newline at end of file\n")
	}
}

func (git gitTool) filePatch(ctx context.Context, c Change, old, current []byte) (string, error) {
	var patch strings.Builder
	oldName, newName := "/dev/null", "/dev/null"
	if c.before.id != "" {
		oldName = "a/" + c.Path
	}
	if c.after.id != "" {
		newName = "b/" + c.Path
	}
	if c.before.mode != c.after.mode {
		if c.before.mode != "" {
			fmt.Fprintf(&patch, "old mode %s\n", c.before.mode)
		}
		if c.after.mode != "" {
			fmt.Fprintf(&patch, "new mode %s\n", c.after.mode)
		}
	}
	fmt.Fprintf(&patch, "--- %s\n+++ %s\n", patchName(oldName), patchName(newName))
	if bytes.Equal(old, current) {
		return patch.String(), nil
	}
	if len(old) == 0 || len(current) == 0 {
		data, prefix := current, byte('+')
		if len(current) == 0 {
			data, prefix = old, '-'
		}
		// Leave Git's big-file and binary classifications to the diff below.
		if len(data) <= bigFileThreshold && !binaryPrefix(data) {
			writeFileHunk(&patch, data, prefix)
			return patch.String(), nil
		}
	}

	hunks, err := git.gitHunks(ctx, old, current)
	if err != nil {
		return "", err
	}
	switch {
	case hunks != "":
		patch.WriteString(hunks)
	case c.before.id == "":
		fmt.Fprintf(&patch, "Binary file added (%s)\n", c.after.id)
	case c.after.id == "":
		fmt.Fprintf(&patch, "Binary file deleted (%s)\n", c.before.id)
	default:
		fmt.Fprintf(&patch, "Binary files differ (%s -> %s)\n", c.before.id, c.after.id)
	}
	return patch.String(), nil
}

// Compare different contents in isolation from project filters, textconv and
// the index. Binary diffs have no text hunks.
func (git gitTool) gitHunks(ctx context.Context, old, current []byte) (string, error) {
	tmp, err := os.MkdirTemp("", "vendorseal-diff-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(filepath.Join(tmp, "old"), old, 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "new"), current, 0600); err != nil {
		return "", err
	}
	out, err := git.diffOutput(ctx, tmp, "-U3")
	if err != nil {
		return "", err
	}
	if i := bytes.Index(out, []byte("\n@@ ")); i >= 0 {
		return string(out[i+1:]), nil
	}
	return "", nil
}

// Compare the private old and new inputs independently of the caller's Git
// configuration and attributes. Patches and line counts use the same algorithm.
func (git gitTool) diffOutput(ctx context.Context, tmp string, format ...string) ([]byte, error) {
	args := []string{"-c", "core.autocrlf=false", "-c", "core.attributesFile=" + os.DevNull,
		"-c", "diff.suppressBlankEmpty=false", "diff", "--no-index", "--no-ext-diff",
		"--no-textconv", "--no-color", "--diff-algorithm=myers", "--indent-heuristic",
		"--inter-hunk-context=0"}
	args = append(args, format...)
	cmd := git.command(ctx, tmp, append(args, "--", "old", "new")...)
	cmd.Env = append(git.env(nil), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES="+filepath.Dir(tmp),
	)
	// Relocated installations may need their toolchain and library search paths.
	for _, key := range []string{"DEVELOPER_DIR", "LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH", "DYLD_FALLBACK_LIBRARY_PATH"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if runtime.GOOS == "windows" {
		// os/exec supplies SYSTEMROOT. Keep Git's temporary files local.
		cmd.Env = append(cmd.Env, "TEMP="+tmp, "TMP="+tmp)
	}
	out, err := tool.Output(cmd)
	if err == nil {
		return nil, errors.New("Git reported no diff between different file contents")
	}
	if exitCode(err, 1) {
		err = nil // --no-index returns 1 for differences.
	}
	return out, err
}

func patchName(s string) string {
	if strconv.CanBackquote(s) && !strings.ContainsAny(s, "\t\r\n\\\"") {
		return s
	}
	return strconv.Quote(s)
}

func VendorRelative(path string) string {
	return strings.TrimPrefix(path, "vendor/")
}

// Row is a unified diff line with its source line numbers on both sides.
type Row struct {
	Text     string
	Old, New int // zero for a side that has no source line here
	Before   int // for a deletion, the working-tree line that follows it
}

func (r Row) Number(old bool) int {
	if old {
		return r.Old
	}
	return r.New
}

func Rows(patch string) []Row {
	return slices.Collect(PatchRows(patch))
}

// PatchRows yields unified diff rows in display order.
func PatchRows(patch string) iter.Seq[Row] {
	return func(yield func(Row) bool) {
		old, next := 0, 0
		for line := range strings.SplitSeq(strings.TrimSuffix(patch, "\n"), "\n") {
			row := Row{Text: line}
			if a, _, b, count, ok := parseHunk(line); ok {
				old, next = a, b
				if count == 0 {
					next++ // An empty range names the line before the deletion.
				}
			} else if old != 0 || next != 0 {
				switch {
				case strings.HasPrefix(line, "-"):
					row.Before = next
					row.Old = old
					old++
				case strings.HasPrefix(line, "+"):
					row.New = next
					next++
				case strings.HasPrefix(line, " "):
					row.Old, row.New = old, next
					old++
					next++
				}
			}
			if !yield(row) {
				return
			}
		}
	}
}
