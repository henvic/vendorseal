package webui

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// An empty file marks an exact file comparison as reviewed. Creating or
// removing one mark is atomic across web sessions and leaves other marks alone.
type reviewChecklist struct {
	userDir string // OS user configuration directory
	repo    string // worktree boundary
	project string // physical path of the reviewed module or workspace
}

func (s reviewChecklist) open(subdir string, create bool) (*os.Root, error) {
	dir := filepath.Join("reviews", reviewKey(s.project), subdir)
	return openPrivateDir(s.userDir, s.repo, dir, create)
}

func reviewKey(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}

func validReviewKey(key string) bool {
	return len(key) == 2*sha256.Size && strings.Trim(key, "0123456789abcdef") == ""
}

func (s reviewChecklist) load() (map[string]bool, error) {
	root, err := s.open("", false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	marks := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.Type().IsRegular() && validReviewKey(entry.Name()) {
			marks[entry.Name()] = true
		}
	}
	return marks, nil
}

func (s reviewChecklist) set(key string, reviewed bool) error {
	if !validReviewKey(key) {
		return fs.ErrInvalid
	}
	return s.setMarker("", key, reviewed)
}

func (s reviewChecklist) setMarker(subdir, name string, present bool) error {
	root, err := s.open(subdir, present)
	if !present && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if present {
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			return file.Close()
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // already cleared, possibly by a concurrent session
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fs.ErrInvalid
	}
	if present {
		return nil
	}
	err = root.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
