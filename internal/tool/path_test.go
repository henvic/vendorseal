package tool

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUnknownBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	search := SearchPath(filepath.Join(dir, "missing"), dir)
	if !search.InsideTree(dir) {
		t.Fatal("failed search treated a path as outside the project")
	}
	if got := Outside(nil, dir).String(); got != "" {
		t.Fatalf("Outside(nil) accepted search path %q", got)
	}
}

func TestLookPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixtures")
	}
	project, outside := t.TempDir(), t.TempDir()
	for _, p := range []string{project, outside} {
		if err := os.WriteFile(filepath.Join(p, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "bin")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	unsafe := strings.Join([]string{".", project, alias}, string(os.PathListSeparator))
	if _, err := SearchPath(project, unsafe).Lookup("claude"); err == nil {
		t.Fatal("accepted project-supplied executable")
	}
	got, err := SearchPath(project, unsafe+string(os.PathListSeparator)+outside).Lookup("claude")
	want, _ := filepath.EvalSymlinks(filepath.Join(outside, "claude"))
	if err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

func TestLookupPreservesLauncherName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	launcher := "stty"
	if runtime.GOOS == "windows" {
		launcher += ".exe"
	}
	target := filepath.Join(dir, "multicall"+filepath.Ext(launcher))
	if err := os.WriteFile(target, nil, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(target), filepath.Join(dir, launcher)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	tools := SearchPath(t.TempDir(), dir)
	bin, err := tools.Lookup(launcher)
	if err != nil || filepath.Base(bin) != launcher {
		t.Fatalf("Lookup(%q) = %q, %v", launcher, bin, err)
	}
	for _, name := range []string{"", ".", "..", "./stty", "sub/../stty", target} {
		if got, err := tools.Lookup(name); err == nil {
			t.Errorf("Lookup(%q) accepted %q", name, got)
		}
	}
}

func TestInsideTreeTraversals(t *testing.T) {
	t.Parallel()
	repo, outside := t.TempDir(), t.TempDir()
	root, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	in, out := filepath.Join(outside, "in"), filepath.Join(sub, "out")
	if err := os.Symlink(sub, in); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(outside, out); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		in, out, filepath.Join(in, "out"), out + string(filepath.Separator) + "..",
	} {
		if !InsideTree(path, root) {
			t.Errorf("missed reviewed tree along %q", path)
		}
	}
	if InsideTree(filepath.Join(outside, "new", "cache"), root) {
		t.Fatal("rejected uncreated directory outside reviewed tree")
	}
}
