package review

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/henvic/vendorseal/internal/tool"
)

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

// Project identifies the two dependency sources before their files are read.
type Project struct {
	Dir          string
	git          gitTool
	env          Env
	repo         string // physical worktree containing the reviewed project
	startRel     string // repo-relative directory passed to Locate, for staleness tracking
	base, target snapshot
	comparison   Comparison
}

// Comparison returns the resolved comparison metadata for this project.
func (p *Project) Comparison() Comparison { return p.comparison }

// side returns the base snapshot when base is true, or the target snapshot otherwise.
func (p *Project) side(base bool) snapshot {
	if base {
		return p.base
	}
	return p.target
}

// Session owns a comparison against pinned Git trees and any generated snapshots.
// Changes and Inventory are in module and path order. Callers must treat them as read-only.
type Session struct {
	Project
	Changes        []Change
	Inventory      []Change  // complete inventory when browsing dependency source
	VendorManifest string    // target vendor/modules.txt, captured with Inventory
	views          viewCache // enabled for interactive use
	manifests      []manifestSnapshot

	// Generated trees are immutable for the lifetime of this review.
	temp string
}

// sideDir returns the temporary directory for generated base or target dependency snapshots.
func (r *Session) sideDir(base bool) string {
	if base {
		return filepath.Join(r.temp, "base")
	}
	return filepath.Join(r.temp, "work")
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

// ModuleForPath returns the owning module path for a vendored file, or "vendor".
func ModuleForPath(name string, versions map[string]string) string {
	for p := path.Dir(strings.TrimPrefix(name, "vendor/")); p != "."; p = path.Dir(p) {
		if _, ok := versions[p]; ok {
			return p
		}
	}
	return "vendor"
}

// VendorRelative strips a leading "vendor/" prefix from path.
func VendorRelative(path string) string {
	return strings.TrimPrefix(path, "vendor/")
}

// errNoVendor reports that neither compared revision has a vendor tree or Go manifest.
var errNoVendor = errors.New("no vendor directory in either revision")

// dependencySource classifies how one side of a comparison provides dependency
// files. A side may have neither a vendor tree nor a Go manifest, for example
// before a module was introduced, contributing an empty baseline.
type dependencySource string

// dependencySource values distinguish absent, synthesized, and committed vendor trees.
const (
	emptySource     dependencySource = "empty"
	generatedSource dependencySource = "generated"
	vendorSource    dependencySource = "vendor/"
)

// workingSource determines whether the working tree at rel under repo provides
// dependencies via vendor/, a Go manifest, or neither.
func workingSource(repo, rel string, disableWorkspace bool) (dependencySource, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return emptySource, err
	}
	defer root.Close()
	info, err := root.Lstat(filepath.Join(rel, "vendor"))
	if err == nil {
		if !info.IsDir() {
			return emptySource, errors.New("vendor must be a directory")
		}
		return vendorSource, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return emptySource, err
	}
	for _, name := range []string{"go.work", "go.mod"} {
		if name == "go.work" && disableWorkspace {
			continue
		}
		ok, err := regularManifest(root, filepath.Join(rel, name))
		if err != nil {
			return emptySource, err
		}
		if ok {
			return generatedSource, nil
		}
	}
	return emptySource, nil
}

// HasBase reports whether the base revision contains dependency sources.
func (r *Session) HasBase() bool { return r.base.source != emptySource }

// Close releases the generated snapshots. Call it after all session users finish.
func (r *Session) Close() error {
	if r.temp == "" {
		return nil
	}
	return os.RemoveAll(r.temp)
}

// SourceInputs reports the manifest or directory used on each side, or "empty".
func (r *Session) SourceInputs() (base, work string) {
	return cmp.Or(r.base.manifest, string(r.base.source)), cmp.Or(r.target.manifest, string(r.target.source))
}

// locateProject resolves dir's Git worktree, pins base against the live working
// tree, and classifies both sides' dependency sources.
func locateProject(ctx context.Context, dir, base string, env Env) (*Project, error) {
	git, repo, rel, err := repoLocation(ctx, dir, env)
	if err != nil {
		return nil, err
	}
	baseSnap, targetSnap, comp, err := git.resolveComparison(ctx, repo, Options{Base: base})
	if err != nil {
		return nil, err
	}
	baseSnap.rel, targetSnap.rel = rel, rel
	baseSnap.source, err = git.historicalSource(ctx, repo, baseSnap.rel, baseSnap.tree)
	if err != nil {
		return nil, err
	}
	targetSnap.source, err = workingSource(repo, targetSnap.rel, env.DisableWorkspace)
	if err != nil {
		return nil, err
	}
	if baseSnap.source == emptySource && targetSnap.source == emptySource {
		return nil, errNoVendor
	}
	return &Project{Dir: dir, git: git, env: env, repo: repo, base: baseSnap, target: targetSnap, comparison: comp}, nil
}

// projectForRange classifies both historical snapshots for a revision-range
// comparison and returns the resolved Project.
func projectForRange(ctx context.Context, git gitTool, repo string, baseSnap, targetSnap snapshot, comp Comparison, env Env) (*Project, error) {
	baseSnap.source, targetSnap.source = emptySource, emptySource
	fallbackRel := cmp.Or(targetSnap.rel, baseSnap.rel)
	resolveSide := func(snap *snapshot) error {
		rel := cmp.Or(snap.rel, fallbackRel)
		if rel == "" {
			return nil
		}
		src, err := git.historicalSource(ctx, repo, rel, snap.tree)
		if err != nil {
			return err
		}
		if snap.rel == "" {
			// A revision without go.mod or go.work can still carry a committed vendor/ tree.
			if src != vendorSource {
				return nil
			}
			snap.rel = rel
		}
		snap.source = src
		return nil
	}
	if err := resolveSide(&baseSnap); err != nil {
		return nil, err
	}
	if err := resolveSide(&targetSnap); err != nil {
		return nil, err
	}
	if baseSnap.source == emptySource && targetSnap.source == emptySource {
		return nil, errNoVendor
	}
	primaryRel := cmp.Or(targetSnap.rel, baseSnap.rel)
	dir := repo
	if primaryRel != "" && primaryRel != "." {
		dir = filepath.Join(repo, primaryRel)
	}
	return &Project{Dir: dir, git: git, env: env, repo: repo, base: baseSnap, target: targetSnap, comparison: comp}, nil
}

// RepoRoot is the physical worktree used to resolve external tools.
func (p *Project) RepoRoot() string { return p.repo }

// SearchPath returns the filtered external-tool search path for this project's
// worktree using the environment captured when the project was located.
func (p *Project) SearchPath() tool.Path { return tool.SearchPath(p.repo, p.env.Path) }

// ProjectName returns the module path when it is available.
func (p *Project) ProjectName(ctx context.Context) string {
	if p.target.live {
		if m, err := workingManifest(ctx, p.repo, p.target.rel, "mod", p.env.Path); err == nil && m.Module.Path != "" {
			return m.Module.Path
		}
		return filepath.Base(p.Dir)
	}
	tools := p.SearchPath().ForGo()
	for _, snap := range []snapshot{p.target, p.base} {
		if snap.rel == "" || snap.tree == "" {
			continue
		}
		data, err := p.git.treeManifestFile(ctx, p.repo, snap.tree, filepath.Join(snap.rel, "go.mod"))
		if err != nil {
			continue
		}
		if m, err := parseManifest(ctx, tools, "mod", data); err == nil && m.Module.Path != "" {
			return m.Module.Path
		}
	}
	return filepath.Base(p.Dir)
}

// Stage is the work currently in progress while opening a comparison.
type Stage string

// Opening stages reported to Project.Open progress callbacks.
const (
	PreparingBase    Stage = "base"
	PreparingWorking Stage = "working"
	ComparingFiles   Stage = "compare"
)

// discoverHistorical enumerates vendored blobs and vendor/modules.txt for a
// pinned Git snapshot, reading vendor/ from Git or generating it into dest.
func (r *Session) discoverHistorical(ctx context.Context, snap *snapshot, dest, label string, sha256Repo bool) (map[string]blob, []byte, error) {
	const manifest = "vendor/modules.txt"
	files := make(map[string]blob)
	var manifestData []byte
	switch snap.source {
	case vendorSource:
		var err error
		files, err = r.git.treeFiles(ctx, r.repo, snap.rel, snap.tree)
		if err != nil {
			return nil, nil, err
		}
		if b, ok := files[manifest]; ok && b.mode != "120000" {
			manifestData, err = r.git.output(ctx, r.repo, "cat-file", "blob", b.id)
			if err != nil {
				return nil, nil, err
			}
		}
	case generatedSource:
		var err error
		snap.manifest, err = r.git.generateVendor(ctx, r.repo, snap.rel, snap.tree, dest)
		if err != nil {
			return nil, nil, fmt.Errorf("prepare %s dependency sources: %w", label, err)
		}
		err = walkVendor(ctx, dest, sha256Repo, func(name string, b blob, data []byte) error {
			files[name] = b
			if name == manifest {
				manifestData = data
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return files, manifestData, nil
}

// Open captures the dependency snapshots. The caller must Close the session.
func (p *Project) Open(ctx context.Context, all bool, progress func(Stage)) (_ *Session, err error) {
	if progress == nil {
		progress = func(Stage) {}
	}
	progress(PreparingBase)
	git := p.git
	format, err := git.output(ctx, p.repo, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	sha256Repo := strings.TrimSpace(string(format)) == "sha256"
	r := &Session{Project: *p}
	if p.base.source == generatedSource || p.target.source == generatedSource {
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

	files := []Change{} // non-nil distinguishes an empty IncludeUnchanged inventory from nil
	const manifest = "vendor/modules.txt"
	before, oldManifest, err := r.discoverHistorical(ctx, &r.base, r.sideDir(true), "base", sha256Repo)
	if err != nil {
		return nil, err
	}

	progress(PreparingWorking)
	var newManifest []byte
	recordTarget := func(name string, after, disk blob) {
		old, ok := before[name]
		delete(before, name)
		status := "M"
		switch {
		case old == after:
			if !all {
				return
			}
			status = "="
		case !ok:
			status = "A"
		}
		files = append(files, Change{Path: name, Status: status, before: old, after: after, disk: disk})
	}
	if !r.target.live {
		var afterMap map[string]blob
		afterMap, newManifest, err = r.discoverHistorical(ctx, &r.target, r.sideDir(false), "target", sha256Repo)
		if err != nil {
			return nil, err
		}
		progress(ComparingFiles)
		for name, after := range afterMap {
			recordTarget(name, after, after)
		}
	} else {
		r.manifests = r.captureManifests(ctx)
		workDir := p.Dir
		var checkout *checkout
		switch r.target.source {
		case vendorSource:
			checkout, err = git.readCheckout(ctx, p.Dir)
			if err != nil {
				return nil, err
			}
		case generatedSource:
			workDir = r.sideDir(false)
			r.target.manifest, err = git.generateVendor(ctx, p.repo, r.target.rel, "", workDir)
			if err != nil {
				return nil, fmt.Errorf("prepare working dependency sources: %w", err)
			}
		}
		progress(ComparingFiles)
		if r.target.source != emptySource {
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
				recordTarget(name, after, disk)
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	for name, old := range before {
		files = append(files, Change{Path: name, Status: "D", before: old})
	}
	oldVersions, newVersions := ModuleVersions(oldManifest), ModuleVersions(newManifest)
	for i := range files {
		f := &files[i]
		if f.Path == manifest {
			inVendorTree := r.base.source == vendorSource && f.InBase() || r.target.source == vendorSource && f.after.id != ""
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

// Patch returns the cached unified diff patch for c.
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

// viewCache memoizes computed file views for interactive requests. Filesystem
// reads, Git commands, and live-tree revalidation run outside the cache lock.
type viewCache struct {
	mu    sync.Mutex
	files map[Change]View
}

// load returns the cached view for c, or false if v is nil or c is absent.
func (v *viewCache) load(c Change) (View, bool) {
	if v == nil {
		return View{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	view, ok := v.files[c]
	return view, ok
}

// store saves view for c in the cache when v is non-nil.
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

// ErrChanged reports that a live working-tree file changed after the session opened.
var ErrChanged = errors.New("changed since opening the review; reload to refresh")

// sideBlob returns c's base blob when base is true, or its target blob otherwise.
func sideBlob(c Change, base bool) blob {
	if base {
		return c.before
	}
	return c.after
}

// withSideReader supplies one side's contents in file order. For a Git tree,
// the caller must consume every requested blob once and in the same order.
func (r *Session) withSideReader(ctx context.Context, files []Change, base bool, use func(func(Change) ([]byte, error)) error) error {
	snap := r.side(base)
	if snap.live {
		return use(func(c Change) ([]byte, error) {
			return r.readSide(ctx, false, c)
		})
	}
	if snap.source != vendorSource {
		return use(func(c Change) ([]byte, error) {
			return snapshotData(r.sideDir(base), c.Path, sideBlob(c, base))
		})
	}
	// Stream the requested blobs in a single Git process.
	var ids strings.Builder
	for _, c := range files {
		if b := sideBlob(c, base); b.id != "" {
			ids.WriteString(b.id)
			ids.WriteByte('\n')
		}
	}
	if ids.Len() == 0 {
		return use(func(Change) ([]byte, error) { return nil, nil })
	}
	cmd := r.git.command(ctx, r.repo, "cat-file", "--batch=%(objectsize)")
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
		b := sideBlob(c, base)
		if b.id == "" {
			return nil, nil
		}
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSuffix(header, "\n"))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("cannot read Git blob %s for %q: %s", b.id, c.Path, strings.TrimSpace(header))
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		end, err := reader.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("incomplete Git blob for %q: %w", c.Path, err)
		}
		if end != '\n' {
			return nil, fmt.Errorf("incomplete Git blob for %q", c.Path)
		}
		return data, nil
	})
	out.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil && (err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		return waitErr
	}
	if err != nil {
		return err
	}
	return nil
}

// readSide reads c's file contents from the generated snapshot, Git object store, or live working tree.
func (r *Session) readSide(ctx context.Context, base bool, c Change) ([]byte, error) {
	snap := r.side(base)
	b := sideBlob(c, base)
	if snap.source == generatedSource {
		return snapshotData(r.sideDir(base), c.Path, b)
	}
	if !snap.live {
		if b.id == "" {
			return nil, nil
		}
		return r.git.output(ctx, r.repo, "cat-file", "blob", b.id)
	}
	return r.liveWorking(c)
}

// liveWorking reads c from the live working tree, returning ErrChanged if the
// file was modified since opening and applying checkout LF normalization when needed.
func (r *Session) liveWorking(c Change) ([]byte, error) {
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

// immutableTarget reports whether the target side comes from a pinned Git tree
// or generated snapshot rather than the live working tree.
func (r *Session) immutableTarget() bool {
	return !r.target.live || r.target.source == generatedSource
}

// Validate checks that the live input still matches the reviewed change.
func (r *Session) Validate(c Change) error {
	if r.immutableTarget() {
		return nil
	}
	_, err := r.liveWorking(c)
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

// readFile computes or reuses the View for c, revalidating live working files
// and caching changed-file views when cache is non-nil.
func (r *Session) readFile(ctx context.Context, c Change, cache *viewCache) (View, error) {
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	view, cached := cache.load(c)
	if cached && r.immutableTarget() {
		return view, nil
	}
	current, err := r.readSide(ctx, false, c)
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
	old, err := r.readSide(ctx, true, c)
	if err != nil {
		return View{}, err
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
