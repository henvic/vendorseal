package review

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// ProjectKey hashes a physical project path or comparison ID for private state filenames.
func ProjectKey(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}

// ValidProjectKey reports whether key is a lowercase 64-character SHA-256 hex digest.
func ValidProjectKey(key string) bool {
	return len(key) == 2*sha256.Size && strings.Trim(key, "0123456789abcdef") == ""
}

// NotesPath returns the local directory storing notes for project under userDir.
func NotesPath(userDir, project string) string {
	return filepath.Join(userDir, "vendorseal", "reviews", ProjectKey(project), "notes")
}

// OpenPrivateDir opens a private vendorseal directory outside the reviewed
// checkout. The OS user directory may itself be a symlink outside the checkout.
// Pin each component below it, refusing symlinks even when created concurrently.
func OpenPrivateDir(userDir, repo, subdir string, create bool) (*os.Root, error) {
	project, err := os.Stat(repo)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(userDir) || tool.InsideTree(userDir, project) {
		return nil, fs.ErrPermission
	}
	parent := userDir
	for {
		_, err := os.Lstat(parent)
		if err == nil {
			break
		}
		if !create || !errors.Is(err, fs.ErrNotExist) || filepath.Dir(parent) == parent {
			return nil, err
		}
		parent = filepath.Dir(parent)
	}
	physical, err := tool.ResolveOutside(parent, project)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(parent, filepath.Join(userDir, "vendorseal", subdir))
	if err != nil {
		return nil, err
	}
	before, err := os.Lstat(physical)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, fs.ErrPermission
	}
	root, err := os.OpenRoot(physical + string(filepath.Separator) + ".")
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(info, before) || tool.InsideTree(physical, project) {
		root.Close()
		return nil, fs.ErrPermission
	}
	after, err := os.Lstat(physical)
	if err != nil || !after.IsDir() || !os.SameFile(info, after) {
		root.Close()
		return nil, fs.ErrPermission
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	owned := 1
	if clean := filepath.ToSlash(filepath.Clean(subdir)); clean != "" && clean != "." {
		owned += len(strings.Split(clean, "/"))
	}
	ownedStart := max(0, len(parts)-owned)
	for i, name := range parts {
		before, err = root.Lstat(name)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err := root.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
				root.Close()
				return nil, err
			}
			before, err = root.Lstat(name)
		}
		if err != nil {
			root.Close()
			return nil, err
		}
		if !before.IsDir() || os.SameFile(before, project) {
			root.Close()
			return nil, fs.ErrPermission
		}
		child, err := root.OpenRoot(name + "/.")
		root.Close()
		if err != nil {
			return nil, err
		}
		root = child
		info, err = root.Stat(".")
		if err != nil || !os.SameFile(info, before) {
			root.Close()
			return nil, fs.ErrPermission
		}
		if i >= ownedStart && !IsPrivateDir(info) {
			root.Close()
			return nil, fmt.Errorf("private directory %q must not be accessible to other users: %w", name, fs.ErrPermission)
		}
	}
	return root, nil
}
