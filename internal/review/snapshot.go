package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// Locate the selected directory within the physical Git worktree.
func repoLocation(ctx context.Context, dir string) (git gitTool, repo, rel string, err error) {
	dir, outer, err := tool.DiscoveryBoundary(dir)
	if err != nil {
		return git, "", "", err
	}
	boundary, err := os.Stat(outer)
	if err != nil {
		return git, "", "", err
	}
	selectGit := func(root os.FileInfo) error {
		tools := tool.Outside(root).ForGo()
		git.path = tools.String()
		git.execPath = gitExecPath(tools)
		var err error
		git.binary, err = tools.Lookup("git")
		return err
	}
	if err := selectGit(boundary); err != nil {
		return git, "", "", err
	}
	up, err := git.output(ctx, dir, "rev-parse", "--show-cdup")
	if err != nil {
		return git, "", "", err
	}
	repo = filepath.Join(dir, strings.TrimSuffix(strings.TrimSuffix(string(up), "\n"), "\r"))
	root, err := os.Stat(repo)
	if err != nil {
		return git, "", "", err
	}
	if !os.SameFile(root, boundary) {
		inside, err := filepath.Rel(outer, repo)
		if err != nil || !filepath.IsLocal(inside) {
			return git, "", "", errors.New("Git reported a worktree outside the discovery boundary")
		}
		// In a nested worktree, the outer checkout only constrained discovery.
		if err := selectGit(root); err != nil {
			return git, "", "", err
		}
	}
	rel, err = filepath.Rel(repo, dir)
	return git, repo, rel, err
}

// generateVendor reconstructs the repository layout so that imports, workspace
// members and relative replacements are resolved from the same revision. An
// empty tree selects the working files. It returns the manifest used by Go.
func (git gitTool) generateVendor(ctx context.Context, repo, rel, tree, dest string) (string, error) {
	if err := os.Mkdir(dest, 0700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(dest, "source-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, "repo")
	if err := os.Mkdir(src, 0700); err != nil {
		return "", err
	}
	if tree == "" {
		err = copyWorkingTree(ctx, repo, src, rel, "", filepath.Dir(dest))
	} else {
		err = git.checkoutTree(ctx, repo, src, filepath.Join(tmp, "git"), tree, rel, true)
	}
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if _, err := checkStagedLinks(ctx, root); err != nil {
		return "", err
	}
	project := filepath.Join(src, rel)
	kind, work := "mod", "off"
	if ok, err := regularManifest(root, filepath.Join(rel, "go.work")); err != nil {
		return "", err
	} else if ok {
		kind, work = "work", filepath.Join(project, "go.work")
	}
	tools := tool.SearchPath(repo).ForGo()
	inputs := snapshotInputs{tools: tools, root: root, checked: make(map[string]bool)}
	if tree != "" {
		entries, err := git.output(ctx, repo, "ls-tree", "-rz", tree)
		if err != nil {
			return "", err
		}
		inputs.submodules = make(map[string]bool)
		for record := range strings.SplitSeq(string(entries), "\x00") {
			header, name, _ := strings.Cut(record, "\t")
			if strings.HasPrefix(header, "160000 commit ") {
				inputs.submodules[name] = true
			}
		}
	}
	if err := inputs.checkManifest(ctx, rel, kind); err != nil {
		return "", err
	}
	output := filepath.Join(dest, "vendor")
	if _, err := snapshotGo(ctx, tools, project, work, kind, "vendor", "-o", output); err != nil {
		return "", err
	}
	// Go can leave the output absent when there are no dependencies.
	return "go." + kind, os.MkdirAll(output, 0755)
}

// Use a private index and object-store link. Checking the tree out here also
// works for tree IDs with no commit, and never registers a worktree in repo.
func (git gitTool) checkoutTree(ctx context.Context, repo, dir, db, tree, rel string, vendoring bool) error {
	command := func(args ...string) *exec.Cmd {
		cmd := git.command(ctx, dir, args...)
		// Use neither the source repository's checkout filters nor the user's
		// hooks, templates and attributes when materializing review inputs.
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1")
		return cmd
	}
	// Only the clone from the selected local repository needs a transport.
	clone := command("clone", "--local", "--bare", "--shared", "--template=", "--", repo, db)
	clone.Env = append(clone.Env, "GIT_ALLOW_PROTOCOL=file")
	if _, err := tool.Output(clone); err != nil {
		return err
	}
	args := []string{"--git-dir=" + db, "--work-tree=" + dir, "-c", "core.attributesFile=" + os.DevNull}
	config, err := git.output(ctx, repo, "config", "-z", "--get-regexp", `^core\.(autocrlf|eol|symlinks)$`)
	if err != nil && !exitCode(err, 1) {
		return err
	}
	for entry := range strings.SplitSeq(string(config), "\x00") {
		if entry != "" {
			key, value, set := strings.Cut(entry, "\n")
			if !set {
				value = "true"
			}
			args = append(args, "-c", key+"="+value)
		}
	}
	checkout := func(action ...string) error {
		_, err := tool.Output(command(append(args, action...)...))
		return err
	}
	if rel == "." {
		return checkout("read-tree", "--reset", "-u", tree)
	}
	// Populate the private index first so checkout still applies attributes
	// inherited from ancestors outside the selected project.
	if err := checkout("read-tree", "--reset", tree); err != nil {
		return err
	}
	if err := checkout("--literal-pathspecs", "restore", "--worktree", "--", filepath.ToSlash(rel)); err != nil {
		return err
	}
	needed, err := needsWorkingSiblings(ctx, repo, dir, rel, vendoring)
	if err != nil {
		return err
	}
	if !needed {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		start := filepath.ToSlash(rel)
		err = fs.WalkDir(root.FS(), start, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !vendoring && name == start+"/vendor" && d.IsDir() {
				return fs.SkipDir
			}
			if d.Type()&fs.ModeSymlink != 0 {
				target, err := root.Readlink(filepath.FromSlash(name))
				if err != nil {
					return err
				}
				if name == start || linkNeedsSiblings(target) {
					needed = true
					return fs.SkipAll
				}
			}
			return nil
		})
		if err != nil || !needed {
			return err
		}
	}
	return checkout("checkout-index", "--all", "--force")
}

func linkNeedsSiblings(target string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(target), "/"), "..")
}

// A build artifact may be larger than the rest of the tree. Check cancellation
// between chunks, both when staging and when hashing the staged inputs.
func copyScanFile(ctx context.Context, dst io.Writer, src io.Reader) error {
	for ctx.Err() == nil {
		if _, err := io.CopyN(dst, src, 8<<20); err != nil {
			if err == io.EOF {
				break
			}
			return errors.Join(ctx.Err(), err)
		}
	}
	return ctx.Err()
}

// Start with the selected project. Workspaces and source links can need its
// siblings. Generating vendor also needs the source of local replacements.
func copyWorkingTree(ctx context.Context, repo, dst, start, scanVendor string, exclude ...string) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	// Match file identity so a temporary directory inside the checkout is
	// excluded even through a symlinked root or a different path spelling.
	excluded := make(map[fs.FileMode][]fs.FileInfo)
	for _, path := range exclude {
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		mode := info.Mode().Type()
		excluded[mode] = append(excluded[mode], info)
	}
	notes := filepath.ToSlash(filepath.Join(start, NotesDir))
	metadata := filepath.Dir(filepath.FromSlash(notes))
	var needSiblings, haveMetadata, haveNotes, copyNotes bool
	copyEntry := func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == filepath.ToSlash(metadata) && d.IsDir() {
			haveMetadata = true
		}
		if name == notes && d.IsDir() && !copyNotes {
			entries, err := fs.ReadDir(root.FS(), notes)
			if err != nil {
				return err
			}
			if onlyNoteRecords(entries) {
				haveNotes = true
				return fs.SkipDir
			}
			// This directory also contains project files. Copy it now so
			// links into sibling projects affect the staged scope.
			copyNotes = true
		}
		skip := strings.EqualFold(d.Name(), ".git")
		if entries := excluded[d.Type()]; len(entries) > 0 && !skip {
			info, err := d.Info()
			if err != nil {
				return err
			}
			skip = slices.ContainsFunc(entries, func(entry fs.FileInfo) bool { return os.SameFile(entry, info) })
		}
		if skip {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name = filepath.FromSlash(name)
		out := filepath.Join(dst, name)
		switch {
		case d.IsDir():
			return os.MkdirAll(out, 0700)
		case d.Type()&fs.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return err
			}
			// A source link can lead outside the selected module, including
			// through a chain of intermediate links inside the worktree.
			if name == start || linkNeedsSiblings(target) {
				needSiblings = true
			}
			return os.Symlink(target, out)
		case d.Type().IsRegular():
			in, err := root.Open(name)
			if err != nil {
				return err
			}
			defer in.Close()
			info, err := in.Stat()
			if err != nil {
				return err
			}
			f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600|info.Mode().Perm()&0111)
			if err != nil {
				return err
			}
			return errors.Join(copyScanFile(ctx, f, in), f.Close())
		}
		return nil // Go does not load sockets, devices or named pipes.
	}
	walk := func(start string) error {
		return fs.WalkDir(root.FS(), filepath.ToSlash(start), func(name string, d fs.DirEntry, err error) error {
			err = copyEntry(name, d, err)
			// A note update can rename or unlink a record after ReadDir.
			if copyNotes && errors.Is(err, fs.ErrNotExist) && filepath.ToSlash(filepath.Dir(name)) == notes && noteRecord(filepath.Base(name)) {
				return nil
			}
			return err
		})
	}
	if err := walk(start); err != nil {
		return err
	}
	if start != "." {
		if !needSiblings {
			needSiblings, err = needsWorkingSiblings(ctx, repo, dst, start, scanVendor == "")
			if err != nil {
				return err
			}
		}
		if needSiblings {
			copied, err := root.Lstat(start)
			if err != nil {
				return err
			}
			mode := copied.Mode().Type()
			excluded[mode] = append(excluded[mode], copied)
			if err := walk("."); err != nil {
				return err
			}
		}
	}
	if !haveMetadata || copyNotes {
		return nil
	}
	if haveNotes {
		copyNotes, err = notebookInput(ctx, dst, filepath.Join(dst, filepath.FromSlash(notes)), scanVendor)
		if err != nil {
			return err
		}
		if copyNotes {
			return walk(notes)
		}
	}
	out, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	return removeEmptyDir(out, metadata)
}

// Inspect the staged manifest so an edit during the copy can't leave a
// sibling replacement out of the snapshot.
func needsWorkingSiblings(ctx context.Context, repo, stage, rel string, vendoring bool) (bool, error) {
	root, err := os.OpenRoot(stage)
	if err != nil {
		return false, err
	}
	defer root.Close()
	if info, err := root.Lstat(filepath.Join(rel, "go.work")); err == nil {
		if info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if !vendoring {
		return false, nil // Scanners get their dependencies from the reviewed vendor tree.
	}
	info, err := root.Lstat(filepath.Join(rel, "go.mod"))
	if err != nil {
		return false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		// Resolve a linked manifest through the complete staging root.
		return true, nil
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	m, err := isolatedManifest(ctx, tool.SearchPath(repo).ForGo(), root, rel, "mod")
	if err != nil {
		return false, err
	}
	for _, r := range m.Replace {
		if r.New.Version == "" && !filepath.IsLocal(filepath.FromSlash(r.New.Path)) {
			return true, nil
		}
	}
	return false, nil
}

type goManifest struct {
	Module  struct{ Path string }
	Use     []struct{ DiskPath string }
	Require []struct {
		Path     string
		Indirect bool
	}
	Replace []struct {
		New struct{ Path, Version string }
	}
}

// Read the working manifest in isolation, including when it is a symlink.
func workingManifest(ctx context.Context, repo, rel, kind string) (goManifest, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return goManifest{}, err
	}
	defer root.Close()
	return isolatedManifest(ctx, tool.SearchPath(repo).ForGo(), root, rel, kind)
}

func isolatedManifest(ctx context.Context, tools tool.Path, root *os.Root, rel, kind string) (goManifest, error) {
	name := "go." + kind
	path := filepath.Join(rel, name)
	info, err := root.Stat(path)
	if err != nil {
		return goManifest{}, err
	}
	if !info.Mode().IsRegular() {
		return goManifest{}, fmt.Errorf("%s is not a regular file", name)
	}
	data, err := root.ReadFile(path)
	if err != nil {
		return goManifest{}, err
	}
	return parseManifest(ctx, tools, kind, data)
}

func parseManifest(ctx context.Context, tools tool.Path, kind string, data []byte) (goManifest, error) {
	tmp, err := os.MkdirTemp("", "vendorseal-manifest-")
	if err != nil {
		return goManifest{}, err
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(filepath.Join(tmp, "go."+kind), data, 0600); err != nil {
		return goManifest{}, err
	}
	return readGoManifest(ctx, tools, tmp, kind)
}

func readGoManifest(ctx context.Context, tools tool.Path, dir, kind string) (goManifest, error) {
	return decodeGoManifest(snapshotGo(ctx, tools, dir, "off", kind, "edit", "-json", "go."+kind))
}

func decodeGoManifest(out []byte, err error) (goManifest, error) {
	var m goManifest
	if err == nil {
		err = json.Unmarshal(out, &m)
	}
	return m, err
}

type snapshotInputs struct {
	tools      tool.Path
	root       *os.Root
	checked    map[string]bool
	submodules map[string]bool
}

// A directory called go.mod is ordinary source, including when a package below
// it belongs to the enclosing module. A manifest link must resolve inside root.
func regularManifest(root *os.Root, name string) (bool, error) {
	info, err := root.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && info.Mode().IsRegular(), err
}

// External tools open ordinary paths in the staged tree, including paths in
// nested modules. Check links even in directories excluded from Go packages.
// A missing target is inert but may become available when vendor is installed.
func checkStagedLinks(ctx context.Context, root *os.Root) ([]string, error) {
	var missing []string
	err := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			local := filepath.FromSlash(name)
			if _, err := root.Stat(local); errors.Is(err, fs.ErrNotExist) {
				missing = append(missing, local)
			} else if err != nil {
				return fmt.Errorf("check staged link %q: %w", name, err)
			}
		}
		return nil
	})
	return missing, err
}

func (s *snapshotInputs) checkManifest(ctx context.Context, dir, kind string) error {
	marker := filepath.Join(dir, "go."+kind)
	if ok, err := regularManifest(s.root, marker); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%s must be a regular file", marker)
	}
	sum := filepath.Join(dir, "go.sum")
	if kind == "work" {
		sum = marker + ".sum"
	}
	if _, err := s.root.Stat(sum); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	m, err := readGoManifest(ctx, s.tools, filepath.Join(s.root.Name(), dir), kind)
	if err != nil {
		return err
	}
	check := func(p string) error {
		if filepath.IsAbs(p) || !filepath.IsLocal(filepath.Join(dir, p)) {
			return fmt.Errorf("go.%s: local path %q must be relative and inside the Git repository to review its source", kind, p)
		}
		return nil
	}
	for _, r := range m.Replace {
		if r.New.Version == "" {
			if err := check(r.New.Path); err != nil {
				return err
			}
			if err := s.checkDir(ctx, filepath.Join(dir, r.New.Path)); err != nil {
				return err
			}
		}
	}
	for _, u := range m.Use {
		if err := check(u.DiskPath); err != nil {
			return err
		}
		if err := s.checkManifest(ctx, filepath.Join(dir, u.DiskPath), "mod"); err != nil {
			return err
		}
	}
	if kind == "mod" {
		return s.checkDir(ctx, dir)
	}
	return nil
}

// Inspect source reachable from the selected modules, including package
// directories reached via an in-repository symlink. Other modules in a
// monorepo and unrelated workspace siblings are outside the review.
func (s *snapshotInputs) checkDir(ctx context.Context, dir string) error {
	if _, err := s.root.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The Go command diagnoses missing replacements if it needs them.
			return nil
		}
		return err
	}
	canonical, err := filepath.EvalSymlinks(filepath.Join(s.root.Name(), dir))
	if err != nil {
		return err
	}
	rootPath, err := filepath.EvalSymlinks(s.root.Name())
	if err != nil {
		return err
	}
	dir, err = filepath.Rel(rootPath, canonical)
	if err != nil {
		return err
	}
	start := filepath.ToSlash(dir)
	return fs.WalkDir(s.root.FS(), start, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.submodules[name] {
			return fmt.Errorf("cannot reconstruct Git submodule %q as dependency source", name)
		}
		local := filepath.FromSlash(name)
		if d.IsDir() {
			if s.checked[name] {
				return fs.SkipDir
			}
			if name != start {
				if ok, err := regularManifest(s.root, filepath.Join(local, "go.mod")); err != nil {
					return err
				} else if ok {
					return fs.SkipDir
				}
			}
			s.checked[name] = true
		}
		if d.Type()&fs.ModeSymlink != 0 {
			info, err := s.root.Stat(local)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("check source link %q: %w", name, err)
			}
			if info.IsDir() {
				return s.checkDir(ctx, local)
			}
		}
		return nil
	})
}

func snapshotGo(ctx context.Context, tools tool.Path, dir, work, kind, action string, args ...string) ([]byte, error) {
	goBin, err := tools.Lookup("go")
	if err != nil {
		return nil, err
	}
	cmd := tool.Command(ctx, goBin, append([]string{kind, action}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "PATH="+tools.String(), "GO111MODULE=on", "GOWORK="+work, "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local", "GOCACHEPROG=", "GOPACKAGESDRIVER=off")
	if action == "edit" {
		// Manifest parsing is local. Vendoring uses the user's saved
		// module proxy and private-module settings.
		cmd.Env = append(cmd.Env, "GOENV=off", "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off")
	}
	out, err := tool.Output(cmd)
	if err != nil {
		return nil, fmt.Errorf("go %s %s: %w", kind, action, err)
	}
	return out, nil
}
