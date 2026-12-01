package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// A blob identifies the exact bytes Git stores, plus their file mode.
type blob struct{ mode, id string }

type change struct {
	Module, OldVersion, NewVersion string
	Path, Status                   string
	before, after                  blob
	disk                           blob // original working bytes and mode for revalidation
}

type review struct {
	dir      string
	Files    []change
	allFiles []change            // complete inventory when browsing dependency source
	views    map[change]fileView // enabled for interactive use

	// Generated trees are immutable for the lifetime of this review.
	temp       string
	tree       string // resolved Git tree used for the base, even if the ref moves
	base, work dependencySource
}

// gitOutput keeps diagnostics out of blob and patch contents. Git's diff
// --no-index and rev-parse --quiet have meaningful non-zero exit codes.
func gitOutput(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return commandOutput(cmd)
}

func commandOutput(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return out, err
}

func exitCode(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

// Resolve the user's ref once for discovery, generation and blob reads.
func baseTree(dir, base string) (string, error) {
	ref := base
	if ref == "" {
		ref = "HEAD"
	}
	tree, err := gitOutput(dir, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{tree}")
	if err != nil {
		if base == "" && exitCode(err, 1) {
			return "", nil // unborn branch
		}
		return "", fmt.Errorf("resolve Git base %q: %w", ref, err)
	}
	return strings.TrimSpace(string(tree)), nil
}

// ls-tree returns paths relative to the selected module or workspace.
func baseFiles(dir, tree string) (map[string]blob, error) {
	files := make(map[string]blob)
	out, err := gitOutput(dir, "ls-tree", "-rz", tree, "--", "vendor")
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
	dir                          string
	ignoreMode, plainLinks, crlf bool
	index                        map[string]checkoutEntry
}

type checkoutEntry struct {
	mode, endings, attr string
}

func readCheckout(dir string) (*checkout, error) {
	c := &checkout{dir: dir}
	out, err := gitOutput(dir, "config", "-z", "--get-regexp", `^core\.(filemode|symlinks|autocrlf)$`)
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
func (c *checkout) readIndex() error {
	out, err := gitOutput(c.dir, "ls-files", "-z", "--format=%(stage) %(objectmode) %(eolinfo:index) %(eolattr)%x09%(path)", "--", "vendor")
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

func (c *checkout) workingBlob(name string, disk blob, data []byte, sha256Repo bool) (blob, error) {
	if disk.mode == "120000" {
		return disk, nil
	}
	crlf := bytes.Contains(data, []byte("\r\n")) && !bytes.ContainsRune(data, 0)
	if !c.ignoreMode && !c.plainLinks && !crlf {
		return disk, nil
	}
	if c.index == nil {
		if err := c.readIndex(); err != nil {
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

// moduleVersions reads the module headers written by go mod vendor. A
// replacement may also appear in a trailing versionless header.
func moduleVersions(data []byte) map[string]string {
	versions := make(map[string]string)
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, "# ") {
			continue
		}
		fields := strings.Fields(line[2:])
		if len(fields) >= 2 && fields[1] != "=>" {
			versions[fields[0]] = strings.Join(fields[1:], " ")
		}
	}
	return versions
}

func owner(name string, versions map[string]string) string {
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

func historicalSource(dir, tree string) (dependencySource, error) {
	source := emptySource
	if tree == "" {
		return source, nil
	}
	out, err := gitOutput(dir, "ls-tree", "-z", tree, "--", "vendor", "go.mod", "go.work")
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
			source = generatedSource
		}
	}
	return source, nil
}

func workingSource(dir string) (dependencySource, error) {
	source := emptySource
	entries, err := os.ReadDir(dir)
	if err != nil {
		return emptySource, err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "vendor":
			if !entry.IsDir() {
				return emptySource, errors.New("vendor must be a directory")
			}
			return vendorSource, nil
		case "go.mod", "go.work":
			source = generatedSource
		}
	}
	return source, nil
}

// When invoked inside a workspace member, its own vendor tree takes
// precedence over the enclosing workspace, even if only present in the base.
func hasVendor(dir, base string) (bool, error) {
	work, err := workingSource(dir)
	if err != nil || work == vendorSource {
		return work == vendorSource, err
	}
	tree, err := baseTree(dir, base)
	if err != nil {
		return false, err
	}
	old, err := historicalSource(dir, tree)
	return old == vendorSource, err
}

func (r *review) Close() error {
	if r.temp == "" {
		return nil
	}
	return os.RemoveAll(r.temp)
}

func (r *review) sources() string {
	if r.base != generatedSource && r.work != generatedSource {
		return ""
	}
	return fmt.Sprintf("Base: %s · Working tree: %s", r.base, r.work)
}

func (r *review) generate(tree, side string) error {
	dir := filepath.Join(r.temp, side)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := generateVendor(r.dir, tree, dir); err != nil {
		return err
	}
	// Go can leave the output absent when there are no dependencies.
	return os.MkdirAll(filepath.Join(dir, "vendor"), 0755)
}

func walkVendor(dir string, sha256Repo bool, visit func(string, blob, []byte) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), "vendor", func(name string, d fs.DirEntry, err error) error {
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

func loadReview(dir, base string) (*review, error) {
	return loadReviewFiles(dir, base, false)
}

func loadReviewFiles(dir, base string, all bool) (_ *review, err error) {
	tree, err := baseTree(dir, base)
	if err != nil {
		return nil, err
	}
	old, err := historicalSource(dir, tree)
	if err != nil {
		return nil, err
	}
	work, err := workingSource(dir)
	if err != nil {
		return nil, err
	}
	if old == emptySource && work == emptySource {
		return nil, errNoVendor
	}
	format, err := gitOutput(dir, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	sha256Repo := strings.TrimSpace(string(format)) == "sha256"
	r := &review{dir: dir, tree: tree, base: old, work: work}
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

	var oldManifest, newManifest []byte
	const manifest = "vendor/modules.txt"
	before := make(map[string]blob)
	switch old {
	case vendorSource:
		before, err = baseFiles(dir, tree)
		if err != nil {
			return nil, err
		}
		if b, ok := before[manifest]; ok && b.mode != "120000" {
			oldManifest, err = gitOutput(dir, "cat-file", "blob", b.id)
			if err != nil {
				return nil, err
			}
		}
	case generatedSource:
		if err := r.generate(tree, "base"); err != nil {
			return nil, fmt.Errorf("prepare base dependency sources: %w", err)
		}
		err = walkVendor(filepath.Join(r.temp, "base"), sha256Repo, func(name string, b blob, data []byte) error {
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
		checkout, err = readCheckout(dir)
		if err != nil {
			return nil, err
		}
	case generatedSource:
		if err := r.generate("", "work"); err != nil {
			return nil, fmt.Errorf("prepare working dependency sources: %w", err)
		}
		workDir = filepath.Join(r.temp, "work")
	}
	if work != emptySource {
		err = walkVendor(workDir, sha256Repo, func(name string, disk blob, data []byte) error {
			after := disk
			if checkout != nil {
				var err error
				after, err = checkout.workingBlob(name, disk, data, sha256Repo)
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
			r.Files = append(r.Files, change{Path: name, Status: status, before: old, after: after, disk: disk})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for name, old := range before {
		r.Files = append(r.Files, change{Path: name, Status: "D", before: old})
	}
	oldVersions, newVersions := moduleVersions(oldManifest), moduleVersions(newManifest)
	for i := range r.Files {
		f := &r.Files[i]
		f.Module = owner(f.Path, newVersions)
		if f.Status == "D" || f.Module == "vendor" {
			f.Module = owner(f.Path, oldVersions)
		}
		f.OldVersion = oldVersions[f.Module]
		f.NewVersion = newVersions[f.Module]
	}
	sort.Slice(r.Files, func(i, j int) bool {
		a, b := r.Files[i], r.Files[j]
		if a.Module != b.Module {
			return a.Module < b.Module
		}
		return a.Path < b.Path
	})
	if all {
		r.allFiles = r.Files
		r.Files = nil
		for _, c := range r.allFiles {
			if c.Status != "=" {
				r.Files = append(r.Files, c)
			}
		}
	}
	return r, nil
}

func (r *review) Patch(c change) (string, error) {
	view, err := r.File(c)
	return view.Patch, err
}

type fileView struct {
	Patch, PatchID string
	Source         string
	Binary         bool
}

var errReviewChanged = errors.New("changed since opening the review; reopen to refresh")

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

func (r *review) working(c change) ([]byte, error) {
	if r.work == generatedSource {
		return snapshotData(filepath.Join(r.temp, "work"), c.Path, c.after)
	}
	root, err := os.OpenRoot(r.dir)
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
		return nil, fmt.Errorf("%q %w", c.Path, errReviewChanged)
	}
	b, data, err := readWorking(root, c.Path, info, len(c.after.id) == sha256.Size*2)
	if errors.Is(err, fs.ErrNotExist) || err == nil && b != c.disk {
		return nil, fmt.Errorf("%q %w", c.Path, errReviewChanged)
	}
	if c.disk.id != c.after.id {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	}
	return data, err
}

// File builds both views from the same bytes. Revalidate files in a live
// vendor directory before serving a cached view.
func (r *review) File(c change) (fileView, error) {
	view, cached := r.views[c]
	if cached && r.work == generatedSource {
		return view, nil
	}
	current, err := r.working(c)
	if err != nil {
		return fileView{}, err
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
			old, err = gitOutput(r.dir, "cat-file", "blob", c.before.id)
		}
		if err != nil {
			return fileView{}, err
		}
	}

	patch, err := filePatch(c, old, current)
	if err != nil {
		return fileView{}, err
	}
	source := current
	if c.after.id == "" {
		source = old
	}
	view = sourceView(source)
	view.Patch, view.PatchID = patch, patchID(patch)
	if r.views != nil {
		r.views[c] = view
	}
	return view, nil
}

func sourceView(source []byte) fileView {
	if binaryPrefix(source) {
		return fileView{Binary: true}
	}
	return fileView{Source: string(source)}
}

// Git's binary heuristic looks for a NUL within the first 8000 bytes.
func binaryPrefix(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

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

func filePatch(c change, old, current []byte) (string, error) {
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
		if len(data) <= 512<<20 && !binaryPrefix(data) {
			writeFileHunk(&patch, data, prefix)
			return patch.String(), nil
		}
	}

	hunks, err := gitHunks(old, current)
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
func gitHunks(old, current []byte) (string, error) {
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
	// The patch bytes identify saved notes. Generate the same hunks
	// regardless of the caller's Git configuration, attributes and locale.
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "-c", "core.attributesFile="+os.DevNull,
		"-c", "diff.suppressBlankEmpty=false", "diff", "--no-index", "--no-ext-diff",
		"--no-textconv", "--no-color", "--diff-algorithm=myers", "--indent-heuristic",
		"--inter-hunk-context=0", "-U3", "--", "old", "new")
	cmd.Dir = tmp
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES=" + filepath.Dir(tmp),
	}
	// Relocated installations may need their toolchain and library search paths.
	for _, key := range []string{"DEVELOPER_DIR", "GIT_EXEC_PATH", "LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH", "DYLD_FALLBACK_LIBRARY_PATH"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if runtime.GOOS == "windows" {
		// os/exec supplies SYSTEMROOT. Keep Git's temporary files local.
		cmd.Env = append(cmd.Env, "TEMP="+tmp, "TMP="+tmp)
	}
	out, err := commandOutput(cmd)
	if !exitCode(err, 1) {
		if err == nil {
			return "", errors.New("Git reported no diff between different file contents")
		}
		return "", err
	}
	if i := bytes.Index(out, []byte("\n@@ ")); i >= 0 {
		return string(out[i+1:]), nil
	}
	return "", nil
}

func patchName(s string) string {
	if strconv.CanBackquote(s) && !strings.ContainsAny(s, "\t\r\n\\\"") {
		return s
	}
	return strconv.Quote(s)
}
