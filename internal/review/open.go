// Package review compares dependency snapshots and stores notes on their diffs.
package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/henvic/vendorseal/internal/tool"
)

// Options selects the Git revision and the dependency files to retain.
type Options struct {
	Base             string
	IncludeUnchanged bool // populate Inventory for dependency browsing and scans
}

// Open finds the enclosing Go project and captures its dependencies for review.
// The caller must Close the session after all readers and scans finish.
func Open(ctx context.Context, path string, opts Options) (*Session, error) {
	if path == "" {
		path = "."
	}
	dir, err := tool.PhysicalDir(path)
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
	var module string
	for {
		for _, marker := range []string{"go.work", "go.mod"} {
			if marker == "go.mod" && module != "" {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, marker))
			if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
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
				use, err := useWorkspace(ctx, dir, module, opts.Base)
				if err != nil {
					return nil, err
				}
				if !use {
					return loadReviewFiles(ctx, module, opts.Base, opts.IncludeUnchanged)
				}
			}
			r, err := loadReviewFiles(ctx, dir, opts.Base, opts.IncludeUnchanged)
			if err != nil {
				return nil, err
			}
			r.Workspace = true
			return r, nil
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
			_, repo, _, err := repoLocation(ctx, dir)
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
		return loadReviewFiles(ctx, module, opts.Base, opts.IncludeUnchanged)
	}
	return nil, errors.New("no go.mod or go.work found in this directory or its parents within the repository")
}

// A module with its own vendor tree has a review of its own. Otherwise,
// members of a workspace share the dependency tree rooted beside go.work.
func useWorkspace(ctx context.Context, work, module, base string) (bool, error) {
	git, repo, rel, err := repoLocation(ctx, work)
	if err != nil {
		return false, err
	}
	vendored, err := git.hasVendor(ctx, repo, module, base)
	if err != nil || vendored {
		return false, err
	}
	manifest, err := workingManifest(ctx, repo, rel, "work")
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
