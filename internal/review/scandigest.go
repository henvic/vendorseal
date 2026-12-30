package review

import (
	"context"
	"crypto/sha256"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
)

// SourceDigest identifies the staged project, its position in the checkout, and
// the dependency files supplied to Go.
func (p *ScanProject) SourceDigest(ctx context.Context) ([sha256.Size]byte, error) {
	return p.FilteredSourceDigest(ctx, nil)
}

// FilteredSourceDigest omits regular files selected by their absolute path.
// With a filter, links could give an omitted file another name. Such trees
// return an error so callers can fall back to a complete comparison.
func (p *ScanProject) FilteredSourceDigest(ctx context.Context, omit func(string) bool) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	repo := filepath.Join(p.root, "repo")
	project, err := filepath.Rel(repo, p.Project)
	if err != nil {
		return sum, err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", filepath.ToSlash(project))
	dirs := []string{repo}
	if !p.InModuleMode() {
		dirs = append(dirs, p.VendorDir())
	}
	for _, dir := range dirs {
		if err := hashScanTree(ctx, h, dir, omit); err != nil {
			return sum, err
		}
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// hashScanTree walks dir and feeds entry names, types, symlink targets, and
// regular-file hashes into h, optionally omitting regular files selected by omit.
func hashScanTree(ctx context.Context, h hash.Hash, dir string, omit func(string) bool) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if omit != nil {
			if d.Type() == fs.ModeSymlink {
				return fmt.Errorf("cannot omit inputs from a tree containing link %q", name)
			}
			if d.Type().IsRegular() && omit(filepath.Join(dir, filepath.FromSlash(name))) {
				return nil
			}
		}
		fmt.Fprintf(h, "%s\x00%d\x00", name, d.Type())
		switch {
		case d.IsDir():
			return nil
		case d.Type() == fs.ModeSymlink:
			// A link whose contents aren't accounted for by this tree makes
			// the digest unsuitable for reuse. The regular scan can still run.
			if _, err := root.Stat(filepath.FromSlash(name)); err != nil {
				return err
			}
			target, err := root.Readlink(filepath.FromSlash(name))
			if err == nil {
				fmt.Fprintf(h, "%s\x00", target)
			}
			return err
		case d.Type().IsRegular():
			f, err := root.Open(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			defer f.Close()
			digest := sha256.New()
			if err := copyScanFile(ctx, digest, f); err != nil {
				return err
			}
			h.Write(digest.Sum(nil))
			return nil
		default:
			return fmt.Errorf("unsupported scan input %q", name)
		}
	})
}
