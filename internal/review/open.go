// Package review compares dependency snapshots and stores notes on their diffs.
package review

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/henvic/vendorseal/internal/tool"
)

// Open finds the enclosing Go project and captures its dependencies for review.
// The caller must Close the session after all readers and scans finish.
func Open(ctx context.Context, startPath string, opts Options) (*Session, error) {
	project, err := Locate(ctx, startPath, opts)
	if err != nil {
		return nil, err
	}
	return project.Open(ctx, opts.IncludeUnchanged, nil)
}

// Env holds the process environment values used when locating repositories,
// invoking Git and Go tools, and resolving Go workspaces.
type Env struct {
	Path             string   // PATH value used to locate external tools outside the worktree
	DisableWorkspace bool     // true when GOWORK=off disables go.work discovery and loading
	GitExecPath      string   // GIT_EXEC_PATH for relocated Git installations
	ToolchainEnv     []string // KEY=VALUE entries forwarded to isolated git diff subprocesses
}

// Locate resolves the project and pins the compared Git revisions without building snapshots.
func Locate(ctx context.Context, startPath string, opts Options) (*Project, error) {
	if opts.Base != "" && opts.Range != "" {
		return nil, errors.New("cannot use -base and -range together")
	}
	env := opts.Env
	if startPath == "" {
		startPath = "."
	}
	dir, err := tool.PhysicalDir(startPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	if opts.Range != "" {
		git, repo, rel, err := repoLocation(ctx, dir, env)
		if err != nil {
			return nil, err
		}
		baseSnap, targetSnap, comp, err := git.resolveComparison(ctx, repo, opts)
		if err != nil {
			return nil, err
		}
		startRel := filepath.ToSlash(rel)
		baseRel, hasBaseProj, err := discoverProjectInTree(ctx, git, repo, startRel, baseSnap.tree)
		if err != nil {
			return nil, err
		}
		targetRel, hasTargetProj, err := discoverProjectInTree(ctx, git, repo, startRel, targetSnap.tree)
		if err != nil {
			return nil, err
		}
		if !hasBaseProj && !hasTargetProj {
			return nil, errors.New("no go.mod or go.work found in this directory or its parents within the compared revisions")
		}
		if hasBaseProj {
			baseSnap.rel = filepath.FromSlash(baseRel)
		}
		if hasTargetProj {
			targetSnap.rel = filepath.FromSlash(targetRel)
		}
		return projectForRange(ctx, git, repo, baseSnap, targetSnap, comp, env)
	}
	startDir := dir
	locate := func(target string) (*Project, error) {
		p, err := locateProject(ctx, target, opts.Base, env)
		if err != nil {
			return nil, err
		}
		if rel, relErr := filepath.Rel(p.repo, startDir); relErr == nil && filepath.IsLocal(rel) {
			p.startRel = filepath.Clean(rel)
		}
		return p, nil
	}
	var module string
	workOff := env.DisableWorkspace
	for {
		for _, marker := range []string{"go.work", "go.mod"} {
			if marker == "go.work" && workOff {
				continue
			}
			if marker == "go.mod" && module != "" {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, marker))
			if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
				continue
			}
			if err != nil {
				return nil, err
			}
			if marker == "go.mod" {
				module = dir
				continue
			}
			if module != "" {
				use, err := useWorkspace(ctx, dir, module, opts.Base, env)
				if err != nil {
					return nil, err
				}
				if !use {
					return locate(module)
				}
			}
			return locate(dir)
		}
		parent := filepath.Dir(dir)
		worktree, err := tool.HasWorktreeMarker(dir)
		if err != nil {
			return nil, err
		}
		if dir == parent {
			break
		}
		if worktree {
			// Git can walk past incomplete metadata to an enclosing worktree.
			_, repo, _, err := repoLocation(ctx, dir, env)
			if err != nil {
				return nil, err
			}
			if repo == dir {
				break
			}
		}
		dir = parent
	}
	if module != "" {
		return locate(module)
	}
	return nil, errors.New("no go.mod or go.work found in this directory or its parents within the repository")
}

// discoverProjectInTree finds the module or enclosing workspace within a single
// pinned Git tree, ignoring uncommitted manifests or branch differences on disk.
func discoverProjectInTree(ctx context.Context, git gitTool, repo, startRel, tree string) (string, bool, error) {
	if tree == "" {
		return "", false, nil
	}
	cur := path.Clean(startRel)
	if cur == "" {
		cur = "."
	}
	moduleRel := ""
	workOff := git.cfg.DisableWorkspace
	for {
		if !workOff {
			workData, err := git.treeManifestFile(ctx, repo, tree, repoSlashPath(cur, "go.work"))
			if err == nil {
				if moduleRel != "" {
					use, err := useWorkspaceInTree(ctx, git, repo, cur, moduleRel, tree, workData)
					if err != nil {
						return "", false, err
					}
					if !use {
						return moduleRel, true, nil
					}
				}
				return cur, true, nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return "", false, err
			}
		}
		if moduleRel == "" {
			_, err := git.treeManifestFile(ctx, repo, tree, repoSlashPath(cur, "go.mod"))
			if err == nil {
				moduleRel = cur
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", false, err
			}
		}
		if cur == "." {
			break
		}
		cur = path.Dir(cur)
	}
	if moduleRel != "" {
		return moduleRel, true, nil
	}
	return "", false, nil
}

// useWorkspaceInTree reports whether moduleRel in pinned Git tree belongs to
// the enclosing workspace workRel rather than having its own vendor tree.
func useWorkspaceInTree(ctx context.Context, git gitTool, repo, workRel, moduleRel, tree string, workData []byte) (bool, error) {
	src, err := git.historicalSource(ctx, repo, filepath.FromSlash(moduleRel), tree)
	if err != nil {
		return false, err
	}
	if src == vendorSource {
		return false, nil
	}
	manifest, err := parseManifest(ctx, tool.SearchPath(repo, git.cfg.Path).ForGo(), "work", workData)
	if err != nil {
		return false, err
	}
	for _, entry := range manifest.Use {
		if filepath.IsAbs(entry.DiskPath) {
			continue
		}
		if path.Clean(path.Join(workRel, filepath.ToSlash(entry.DiskPath))) == moduleRel {
			return true, nil
		}
	}
	return false, nil
}

// useWorkspace reports whether module belongs to the enclosing working-tree
// workspace at work rather than having its own vendor tree in the working tree or base.
func useWorkspace(ctx context.Context, work, module, base string, env Env) (bool, error) {
	git, repo, rel, err := repoLocation(ctx, work, env)
	if err != nil {
		return false, err
	}
	vendored, err := git.hasVendor(ctx, repo, module, base)
	if err != nil || vendored {
		return false, err
	}
	manifest, err := workingManifest(ctx, repo, rel, "work", env.Path)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(module)
	if err != nil {
		return false, err
	}
	for _, entry := range manifest.Use {
		path := filepath.FromSlash(entry.DiskPath)
		if !filepath.IsAbs(path) {
			path = filepath.Join(work, path)
		}
		if member, err := os.Stat(path); err == nil && os.SameFile(info, member) {
			return true, nil
		}
	}
	return false, nil
}
