package main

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
)

// Locate the selected directory within the physical Git worktree.
func repoLocation(dir string) (repo, rel string, err error) {
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	up, err := gitOutput(dir, "rev-parse", "--show-cdup")
	if err != nil {
		return "", "", err
	}
	repo = filepath.Join(dir, strings.TrimSpace(string(up)))
	rel, err = filepath.Rel(repo, dir)
	return repo, rel, err
}

// generateVendor reconstructs the repository layout so that imports, workspace
// members and relative replacements are resolved from the same revision. An
// empty tree selects the working files. dest belongs to the caller.
func generateVendor(dir, tree, dest string) error {
	repo, rel, err := repoLocation(dir)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dest, "source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, "repo")
	if err := os.Mkdir(src, 0700); err != nil {
		return err
	}
	if tree == "" {
		err = copyWorkingTree(context.Background(), repo, src, ".", filepath.Dir(dest))
	} else {
		err = checkoutTree(context.Background(), repo, src, filepath.Join(tmp, "git"), tree)
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	project := filepath.Join(src, rel)
	kind, work := "mod", "off"
	if _, err := root.Stat(filepath.Join(rel, "go.work")); err == nil {
		kind, work = "work", filepath.Join(project, "go.work")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	inputs := snapshotInputs{root: root, checked: make(map[string]bool)}
	if tree != "" {
		entries, err := gitOutput(repo, "ls-tree", "-rz", tree)
		if err != nil {
			return err
		}
		inputs.submodules = make(map[string]bool)
		for record := range strings.SplitSeq(string(entries), "\x00") {
			header, name, _ := strings.Cut(record, "\t")
			if strings.HasPrefix(header, "160000 commit ") {
				inputs.submodules[name] = true
			}
		}
	}
	if err := inputs.checkManifest(rel, kind); err != nil {
		return err
	}
	_, err = snapshotGo(project, work, kind, "vendor", "-o", filepath.Join(dest, "vendor"))
	return err
}

// Use a private index and object-store link. Checking the tree out here also
// works for tree IDs with no commit, and never registers a worktree in repo.
func checkoutTree(ctx context.Context, repo, dir, db, tree string) error {
	git := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		// Use neither the source repository's checkout filters nor the user's
		// hooks, templates and attributes when materializing review inputs.
		for _, env := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(env), "GIT_") {
				cmd.Env = append(cmd.Env, env)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1")
		_, err := commandOutput(cmd)
		return err
	}
	if err := git("clone", "--bare", "--shared", "--template=", "--", repo, db); err != nil {
		return err
	}
	args := []string{"--git-dir=" + db, "--work-tree=" + dir, "-c", "core.attributesFile=" + os.DevNull}
	config, err := gitOutput(repo, "config", "-z", "--get-regexp", `^core\.(autocrlf|eol|symlinks)$`)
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
	return git(append(args, "read-tree", "--reset", "-u", tree)...)
}

func copyWorkingTree(ctx context.Context, repo, dst, start string, exclude ...string) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	for i, path := range exclude {
		if path == "" {
			continue
		}
		exclude[i], err = filepath.EvalSymlinks(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	var needSiblings bool
	var skip string
	copyEntry := func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name = filepath.FromSlash(name)
		if name == skip || strings.EqualFold(d.Name(), ".git") || slices.Contains(exclude, filepath.Join(repo, name)) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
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
			if start != "." && slices.Contains(strings.Split(filepath.ToSlash(target), "/"), "..") {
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
			_, err = io.Copy(f, in)
			return errors.Join(err, f.Close())
		}
		return nil // Go does not load sockets, devices or named pipes.
	}
	if err := fs.WalkDir(root.FS(), filepath.ToSlash(start), copyEntry); err != nil || !needSiblings {
		return err
	}
	skip = start // Already copied. Complete the rest of the repository.
	return fs.WalkDir(root.FS(), ".", copyEntry)
}

type goManifest struct {
	Module  struct{ Path string }
	Use     []struct{ DiskPath string }
	Replace []struct {
		New struct{ Path, Version string }
	}
}

// Read the working manifest in isolation, including when it is a symlink.
func workingManifest(dir, kind string) (goManifest, error) {
	repo, rel, err := repoLocation(dir)
	if err != nil {
		return goManifest{}, err
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return goManifest{}, err
	}
	defer root.Close()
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
	tmp, err := os.MkdirTemp("", "vendorseal-manifest-")
	if err != nil {
		return goManifest{}, err
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(filepath.Join(tmp, name), data, 0600); err != nil {
		return goManifest{}, err
	}
	if kind == "mod" {
		// Looking up the web title should never download a Go toolchain.
		cmd := exec.Command("go", "mod", "edit", "-json", name)
		cmd.Dir = tmp
		cmd.Env = append(cmd.Environ(), "GO111MODULE=on", "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local")
		return decodeGoManifest(commandOutput(cmd))
	}
	return readGoManifest(tmp, kind)
}

func readGoManifest(dir, kind string) (goManifest, error) {
	return decodeGoManifest(snapshotGo(dir, "off", kind, "edit", "-json", "go."+kind))
}

func decodeGoManifest(out []byte, err error) (goManifest, error) {
	var m goManifest
	if err == nil {
		err = json.Unmarshal(out, &m)
	}
	return m, err
}

type snapshotInputs struct {
	root       *os.Root
	checked    map[string]bool
	submodules map[string]bool
}

func (s *snapshotInputs) checkManifest(dir, kind string) error {
	marker := filepath.Join(dir, "go."+kind)
	if _, err := s.root.Stat(marker); err != nil {
		return err
	}
	sum := filepath.Join(dir, "go.sum")
	if kind == "work" {
		sum = marker + ".sum"
	}
	if _, err := s.root.Stat(sum); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	m, err := readGoManifest(filepath.Join(s.root.Name(), dir), kind)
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
			if err := s.checkDir(filepath.Join(dir, r.New.Path)); err != nil {
				return err
			}
		}
	}
	for _, u := range m.Use {
		if err := check(u.DiskPath); err != nil {
			return err
		}
		if err := s.checkManifest(filepath.Join(dir, u.DiskPath), "mod"); err != nil {
			return err
		}
	}
	if kind == "mod" {
		return s.checkDir(dir)
	}
	return nil
}

// Inspect source reachable from the selected modules, including package
// directories reached via an in-repository symlink. Other modules in a
// monorepo and unrelated workspace siblings are outside the review.
func (s *snapshotInputs) checkDir(dir string) error {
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
		if s.submodules[name] {
			return fmt.Errorf("cannot reconstruct Git submodule %q as dependency source", name)
		}
		local := filepath.FromSlash(name)
		if d.IsDir() {
			if s.checked[name] {
				return fs.SkipDir
			}
			if name != start {
				if _, err := s.root.Stat(filepath.Join(local, "go.mod")); err == nil {
					return fs.SkipDir
				} else if !errors.Is(err, fs.ErrNotExist) {
					return err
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
				return s.checkDir(local)
			}
		}
		return nil
	})
}

func snapshotGo(dir, work string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GO111MODULE=on", "GOWORK="+work, "GOFLAGS=-mod=readonly")
	out, err := commandOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("go %s %s: %w", args[0], args[1], err)
	}
	return out, nil
}
