package webui

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestReviewChecklist(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "config")
	repo := t.TempDir()
	s := reviewChecklist{userDir: dir, repo: repo, project: repo}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("first comparison")))
	changed := fmt.Sprintf("%x", sha256.Sum256([]byte("different working blob")))
	if marks, err := s.load(); err != nil || len(marks) != 0 {
		t.Fatalf("initial marks = %v, %v", marks, err)
	}
	if err := s.set(key, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unused checklist created state: %v", err)
	}
	if err := s.set("../outside", true); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("invalid key: %v", err)
	}
	if err := s.set(key, true); err != nil {
		t.Fatal(err)
	}
	reopened := reviewChecklist{userDir: dir, repo: repo, project: repo}
	if err := reopened.set(key, true); err != nil {
		t.Fatal(err)
	}
	if marks, err := reopened.load(); err != nil || len(marks) != 1 || !marks[key] || marks[changed] {
		t.Fatalf("reopened marks = %v, %v", marks, err)
	}
	module := s
	module.project = filepath.Join(repo, "submodule")
	if marks, err := module.load(); err != nil || len(marks) != 0 {
		t.Fatalf("marks leaked to another module: %v, %v", marks, err)
	}
	if err := reopened.set(changed, true); err != nil {
		t.Fatal(err)
	}
	if err := s.set(key, false); err != nil {
		t.Fatal(err)
	}
	if marks, err := reopened.load(); err != nil || len(marks) != 1 || !marks[changed] {
		t.Fatalf("clearing an older comparison affected a newer mark: %v, %v", marks, err)
	}
}

func TestConcurrentReviewChecklists(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	s := reviewChecklist{userDir: t.TempDir(), repo: repo, project: repo}
	var writers sync.WaitGroup
	for i := range 12 {
		writers.Go(func() {
			key := fmt.Sprintf("%064x", i)
			if err := s.set(key, true); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	if marks, err := s.load(); err != nil || len(marks) != 12 {
		t.Fatalf("concurrent marks = %v, %v", marks, err)
	}
}

func TestReviewChecklistConfinement(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	key := fmt.Sprintf("%064x", 1)
	s := reviewChecklist{userDir: filepath.Join(repo, ".config"), repo: repo, project: repo}
	if err := s.set(key, true); err == nil {
		t.Fatal("created a checklist under the reviewed worktree")
	}
	if _, err := os.Stat(s.userDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("modified reviewed worktree: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // symbolic links can require administrator privileges
	}
	s.userDir = t.TempDir()
	if err := os.Mkdir(filepath.Join(s.userDir, "vendorseal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(s.userDir, "vendorseal", "reviews")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.load(); err == nil {
		t.Fatal("read through symlinked state directory")
	}
	if err := s.set(key, true); err == nil {
		t.Fatal("wrote through symlinked state directory")
	}
	entries, err := os.ReadDir(repo)
	if err != nil || len(entries) != 0 {
		t.Fatalf("checkout contents after rejected write: %v, %v", entries, err)
	}
}
