package webui

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/henvic/vendorseal/internal/review"
)

// reviewChecklist stores per-project reviewed-file markers and target preferences
// under the user configuration directory. An empty file marks an exact file
// comparison as reviewed so creating or removing one mark is atomic across web
// sessions and leaves other marks alone.
type reviewChecklist struct {
	userDir string // OS user configuration directory
	repo    string // worktree boundary
	project string // physical path of the reviewed module or workspace
}

// open returns an os.Root scoped to subdir within this project's private review state directory.
func (s reviewChecklist) open(subdir string, create bool) (*os.Root, error) {
	dir := filepath.Join("reviews", review.ProjectKey(s.project), subdir)
	return review.OpenPrivateDir(s.userDir, s.repo, dir, create)
}

// load returns the set of file comparison keys currently marked as reviewed.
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
		if entry.Type().IsRegular() && review.ValidProjectKey(entry.Name()) {
			marks[entry.Name()] = true
		}
	}
	return marks, nil
}

// set creates or removes the reviewed marker for comparison key.
func (s reviewChecklist) set(key string, reviewed bool) error {
	if !review.ValidProjectKey(key) {
		return fs.ErrInvalid
	}
	return s.setMarker("", key, reviewed)
}

// setMarker atomically creates or removes the empty regular marker file name under subdir.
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

// targetPreferenceFile is the filename storing the persisted GOOS/GOARCH analysis target preference.
const targetPreferenceFile = "target"

// loadTarget reads the saved analysis target preference for this project, if present and valid.
func (s reviewChecklist) loadTarget() (review.Target, bool) {
	root, err := s.open("", false)
	if err != nil {
		return review.Target{}, false
	}
	defer root.Close()
	info, err := root.Lstat(targetPreferenceFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 64 {
		return review.Target{}, false
	}
	f, err := root.Open(targetPreferenceFile)
	if err != nil {
		return review.Target{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil || len(data) > 64 {
		return review.Target{}, false
	}
	target, err := review.ParseTarget(strings.TrimSpace(string(data)))
	if err != nil {
		return review.Target{}, false
	}
	return target, true
}

// saveTarget persists target as the project's preferred analysis target, or removes
// the preference file when target is the host default.
func (s reviewChecklist) saveTarget(target review.Target) error {
	target = target.Normalize()
	if target == review.HostTarget() {
		root, err := s.open("", false)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer root.Close()
		err = root.Remove(targetPreferenceFile)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	root, err := s.open("", true)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := "." + targetPreferenceFile + "-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = io.WriteString(f, target.String()+"\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, targetPreferenceFile)
}
