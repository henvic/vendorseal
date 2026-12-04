package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestGitDiscoveryBoundaries(t *testing.T) {
	outer := t.TempDir()
	testrepo.Git(t, outer, "init", "-q")
	testrepo.Git(t, outer, "-c", "user.name=Vendorseal Test", "-c", "user.email=test@example.com", "commit", "-qm", "base", "--allow-empty")
	nested := filepath.Join(outer, "nested")
	testrepo.Git(t, outer, "worktree", "add", "--detach", nested, "HEAD")
	project := filepath.Join(outer, "app")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(outer, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(bin, filepath.Base(git))
	if err := os.Symlink(git, launcher); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	outerInfo, err := os.Stat(outer)
	if err != nil {
		t.Fatal(err)
	}
	// Git still discovers the outer checkout from the empty marker, and the
	// linked worktree chooses its own boundary only after the discovery call.
	for _, tc := range []struct{ dir, repo string }{{project, outer}, {nested, nested}} {
		_, boundary, err := tool.DiscoveryBoundary(tc.dir)
		info, statErr := os.Stat(boundary)
		if err != nil || statErr != nil || !os.SameFile(info, outerInfo) {
			t.Fatalf("bootstrap boundary for %q = %v, %v", tc.dir, boundary, err)
		}
		selected, repo, _, err := repoLocation(t.Context(), tc.dir)
		want, pathErr := filepath.EvalSymlinks(tc.repo)
		if err != nil || pathErr != nil || repo != want {
			t.Fatalf("repoLocation(%q) = %q, %v; want %q", tc.dir, repo, err, want)
		}
		_, actual, err := tool.Boundary(tc.dir)
		info, statErr = os.Stat(repo)
		if err != nil || statErr != nil || !os.SameFile(actual, info) {
			t.Fatalf("tool boundary for %q = %v, %v; want %q", tc.dir, actual, err, repo)
		}
		if got := tool.InsideTree(selected.binary, outerInfo); got != (tc.repo == nested) {
			t.Errorf("selected Git %q under outer worktree = %v", selected.binary, got)
		}
	}

	// Neither a linked nor an independent worktree inherits the outer module.
	testrepo.EnsureModule(t, outer)
	testrepo.Write(t, outer, "vendor/pkg/data", "content")
	independent := filepath.Join(outer, "independent")
	testrepo.Git(t, outer, "init", "-q", independent)
	for _, child := range []string{nested, independent} {
		r, err := Open(t.Context(), child, Options{})
		if err == nil {
			r.Close()
			t.Errorf("Open from %s selected the outer module %q", child, r.Dir)
		}
	}
}

func TestOpenThroughStrayGitMarker(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\n")
	testrepo.Write(t, dir, "directory/.git/ordinary", "")
	testrepo.Write(t, dir, "incomplete/.git/HEAD", "ref: refs/heads/main\n")
	testrepo.Write(t, dir, "file/.git", "ordinary file\n")
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, child := range []string{"directory", "incomplete", "file"} {
		r, err := Open(t.Context(), filepath.Join(dir, child), Options{})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		if r.Dir != want {
			t.Errorf("Open from %s selected %q, want %q", child, r.Dir, want)
		}
	}
}

func TestNestedWorkingCopy(t *testing.T) {
	for _, tc := range []struct {
		name, replacement, work string
		vendoring, wantSibling  bool
	}{
		{"self-contained module", "./dep", "", true, false},
		{"sibling replacement", "../dep", "", true, true},
		{"vendored scan", "../dep", "", false, false},
		{"workspace snapshot", "./dep", "go 1.23\nuse ../dep\n", true, true},
		{"workspace scan", "./dep", "go 1.23\nuse ../dep\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			testrepo.Write(t, repo, "dep/dep.go", "package dep\n")
			testrepo.Write(t, repo, "app/app.go", "package app\n")
			testrepo.Write(t, repo, "app/go.mod", testrepo.GoMod("v1.0.0", tc.replacement))
			if tc.work != "" {
				testrepo.Write(t, repo, "app/go.work", tc.work)
			}
			dst := t.TempDir()
			vendor := ""
			if !tc.vendoring {
				vendor = t.TempDir()
			}
			if err := copyWorkingTree(t.Context(), repo, dst, "app", vendor); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dst, "app", "app.go")); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(filepath.Join(dst, "dep", "dep.go"))
			if tc.wantSibling && err != nil || !tc.wantSibling && !os.IsNotExist(err) {
				t.Errorf("stat copied sibling: %v (want present %v)", err, tc.wantSibling)
			}
		})
	}
}

func TestManifestDirectories(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod/ordinary", "")
	testrepo.Write(t, dir, "go.work/ordinary", "")
	testrepo.Write(t, dir, "pkg/child/go.mod/ordinary", "")
	testrepo.Write(t, dir, "pkg/child/child.go", "package child\n")
	testrepo.Write(t, dir, "pkg/nested/go.mod", "module example.org/nested\n")
	git, _, _, err := repoLocation(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	tree := testrepo.Tree(t, dir)
	if got, err := git.historicalSource(t.Context(), dir, tree); err != nil || got != emptySource {
		t.Fatalf("base source: %q, %v", got, err)
	}
	if got, err := workingSource(dir, "."); err != nil || got != emptySource {
		t.Fatalf("working source: %q, %v", got, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	s := snapshotInputs{root: root, checked: make(map[string]bool)}
	if err := s.checkDir(t.Context(), "pkg"); err != nil {
		t.Fatal(err)
	}
	if !s.checked["pkg/child"] || s.checked["pkg/nested"] {
		t.Errorf("visited ordinary package %v, visited nested module %v", s.checked["pkg/child"], s.checked["pkg/nested"])
	}
}

func TestCopyDuringNoteUpdates(t *testing.T) {
	dir := t.TempDir()
	testrepo.Write(t, dir, NotesDir+"/saved.json", "{}")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	note := filepath.Join(dir, NotesDir, "new.json")
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		for ctx.Err() == nil {
			if err := os.WriteFile(note+".tmp", []byte("{}"), 0600); err != nil {
				done <- err
				return
			}
			if err := os.Rename(note+".tmp", note); err != nil {
				done <- err
				return
			}
			if err := os.Remove(note); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, embedded := range []bool{false, true} {
		if embedded {
			// Windows cannot rename an embedded file while it is open for
			// reading. The static embed case is covered by TestStageNotebook.
			if runtime.GOOS == "windows" {
				break
			}
			testrepo.Write(t, dir, "app.go", "package app\nimport _ \"embed\"\n//go:embed .vendorseal/notes/*.json\nvar body string\n")
		}
		for range 8 {
			dst := t.TempDir()
			if err := copyWorkingTree(t.Context(), dir, dst, ".", ""); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(filepath.Join(dst, NotesDir, "saved.json"))
			if (err == nil) != embedded || err != nil && !os.IsNotExist(err) {
				t.Fatalf("stable note in stage with embed=%v: %v", embedded, err)
			}
		}
	}
}

func TestCopyWorkingTreeThroughSymlink(t *testing.T) {
	repo := t.TempDir()
	testrepo.Write(t, repo, "app/go.mod", "module example.org/app\n")
	testrepo.Write(t, repo, "sibling/data.txt", "contents\n")
	testrepo.Write(t, repo, "skip/data.txt", "excluded\n")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("../sibling", filepath.Join(repo, "app", "linked")); err != nil {
		t.Fatal(err)
	}
	skip := filepath.Join(alias, "skip")
	exclude := []string{skip}
	dst := t.TempDir()
	if err := copyWorkingTree(t.Context(), alias, dst, "app", "", exclude...); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "app", "linked", "data.txt")); err != nil || string(b) != "contents\n" {
		t.Errorf("copied sibling link: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "skip")); !os.IsNotExist(err) {
		t.Errorf("stat excluded directory: %v", err)
	}
	if exclude[0] != skip {
		t.Errorf("exclusion changed from %q to %q", skip, exclude[0])
	}
	if _, err := os.Stat(filepath.Join(repo, "APP")); err == nil {
		if err := copyWorkingTree(t.Context(), alias, t.TempDir(), "APP", ""); err != nil {
			t.Errorf("copy with alternate directory casing: %v", err)
		}
	}
}

func TestReadGoManifestEnforcesLocalToolchain(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.work", "go 1.24\ntoolchain go1.999.0\nuse ./dep\n")
	t.Setenv("GOTOOLCHAIN", "auto")
	m, err := workingManifest(t.Context(), dir, ".", "work")
	if err != nil {
		t.Fatalf("read workspace with a newer toolchain directive: %v", err)
	}
	if len(m.Use) != 1 || m.Use[0].DiskPath != "./dep" {
		t.Fatalf("unexpected workspace members: %+v", m.Use)
	}
}
