package review

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestGitDiscoveryBoundaries(t *testing.T) {
	t.Parallel()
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
	env := testEnv()
	env.Path = bin + string(os.PathListSeparator) + env.Path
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
		selected, repo, _, err := repoLocation(t.Context(), tc.dir, env)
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
		r, err := Open(t.Context(), child, Options{Env: env})
		if err == nil {
			r.Close()
			t.Errorf("Open from %s selected the outer module %q", child, r.Dir)
		}
	}
}

func TestOpenThroughStrayGitMarker(t *testing.T) {
	t.Parallel()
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
		r, err := Open(t.Context(), filepath.Join(dir, child), Options{Env: testEnv()})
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
	t.Parallel()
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
			if err := copyWorkingTree(t.Context(), repo, dst, "app", tc.vendoring, testEnv()); err != nil {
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
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod/ordinary", "")
	testrepo.Write(t, dir, "go.work/ordinary", "")
	testrepo.Write(t, dir, "pkg/child/go.mod/ordinary", "")
	testrepo.Write(t, dir, "pkg/child/child.go", "package child\n")
	testrepo.Write(t, dir, "pkg/nested/go.mod", "module example.org/nested\n")
	git, _, _, err := repoLocation(t.Context(), dir, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	tree := testrepo.Tree(t, dir)
	if got, err := git.historicalSource(t.Context(), dir, ".", tree); err != nil || got != emptySource {
		t.Fatalf("base source: %q, %v", got, err)
	}
	if got, err := workingSource(dir, ".", false); err != nil || got != emptySource {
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

func TestCopyWorkingTreeThroughSymlink(t *testing.T) {
	t.Parallel()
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
	if err := copyWorkingTree(t.Context(), alias, dst, "app", true, testEnv(), exclude...); err != nil {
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
		if err := copyWorkingTree(t.Context(), alias, t.TempDir(), "APP", true, testEnv()); err != nil {
			t.Errorf("copy with alternate directory casing: %v", err)
		}
	}
}

func TestReadGoManifestEnforcesLocalToolchain(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.work", "go 1.24\ntoolchain go1.999.0\nuse ./dep\n")
	t.Setenv("GOTOOLCHAIN", "auto")
	m, err := workingManifest(t.Context(), dir, ".", "work", os.Getenv("PATH"))
	if err != nil {
		t.Fatalf("read workspace with a newer toolchain directive: %v", err)
	}
	if len(m.Use) != 1 || m.Use[0].DiskPath != "./dep" {
		t.Fatalf("unexpected workspace members: %+v", m.Use)
	}
}

func TestLocateRespectsGOWORKOff(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.work", "go 1.24\nuse ./app\n")
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Git(t, dir, "add", "-A")
	testrepo.Git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "init")
	env := testEnv()
	env.DisableWorkspace = true
	want, err := filepath.EvalSymlinks(filepath.Join(dir, "app"))
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []Options{{Env: env}, {Range: "HEAD..HEAD", Env: env}} {
		proj, err := Locate(t.Context(), filepath.Join(dir, "app"), opts)
		if err != nil {
			t.Fatalf("Locate(%+v): %v", opts, err)
		}
		if proj.Dir != want {
			t.Fatalf("Locate(%+v) with GOWORK=off selected %q, want %q", opts, proj.Dir, want)
		}
	}
}

func TestCheckoutTreeOverridesHostGitConfig(t *testing.T) {
	home := t.TempDir()
	testrepo.Write(t, home, ".gitconfig", "[core]\n\tautocrlf = true\n\tsymlinks = false\n")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	linked := os.Symlink("./dep", filepath.Join(dir, "linked")) == nil
	base := testrepo.Tree(t, dir)

	r, err := Open(t.Context(), dir, Options{Base: base, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.Changes) != 0 {
		t.Fatalf("host core.autocrlf leaked into base snapshot: %+v", r.Changes)
	}
	p, err := r.StageBase(t.Context(), t.TempDir(), Target{})
	if err != nil {
		t.Fatal(err)
	}
	if linked {
		if info, err := os.Lstat(filepath.Join(p.Project, "linked")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("host core.symlinks leaked into base checkout: %v, %v", info, err)
		}
	}
}

func TestRepairCopiedDirLinks(t *testing.T) {
	t.Parallel()
	dst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dst, "app"), 0700); err != nil {
		t.Fatal(err)
	}
	specs := []struct{ name, target string }{
		// Create every symlink before its target exists so Windows initially
		// creates all of them as file symlinks.
		{"alink", "zdir"},
		{"app/alias", "linked"},
		{"app/sublink", "linked/sub"},
		{"app/linked", "../dep"},
		{"app/filelink", "../zdir/data.txt"},
		{"app/dangling", "missing"},
		{"app/cycleA", "cycleB"},
		{"app/cycleB", "cycleA"},
	}
	var links []copiedLink
	for _, s := range specs {
		name := filepath.FromSlash(s.name)
		out := filepath.Join(dst, name)
		if err := os.Symlink(s.target, out); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		links = append(links, copiedLink{name: name, out: out, target: s.target})
	}
	testrepo.Write(t, dst, "dep/sub/file.go", "package sub\n")
	testrepo.Write(t, dst, "zdir/data.txt", "ok\n")
	if err := repairCopiedDirLinks(dst, links); err != nil {
		t.Fatal(err)
	}
	for _, dirPath := range []string{"alink", "app/alias", "app/sublink", "app/linked"} {
		full := filepath.Join(dst, filepath.FromSlash(dirPath))
		if info, err := os.Lstat(full); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is not a symlink: %v, %v", dirPath, info, err)
		}
		entries, err := os.ReadDir(full)
		if err != nil || len(entries) == 0 {
			t.Errorf("ReadDir(%s) = %v, %v", dirPath, entries, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dst, "app", "filelink")); err != nil || string(data) != "ok\n" {
		t.Errorf("file symlink broken: %q, %v", data, err)
	}
	for _, unchanged := range []string{"app/dangling", "app/cycleA", "app/cycleB"} {
		if info, err := os.Lstat(filepath.Join(dst, filepath.FromSlash(unchanged))); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s missing after repair: %v, %v", unchanged, info, err)
		}
	}
}

func TestCopyWorkingTreeNestedSymlinkChain(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	testrepo.Write(t, repo, "dep/dep.go", "package dep\n")
	testrepo.Write(t, repo, "app/go.mod", "module example.org/app\n")
	testrepo.Write(t, repo, "zdir/data.txt", "root\n")
	if err := os.Symlink("../dep", filepath.Join(repo, "app", "linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("linked", filepath.Join(repo, "app", "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("zdir", filepath.Join(repo, "alink")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, start, checkDir, checkFile string
	}{
		{"nested chain", "app", "app/alias", "app/alias/dep.go"},
		{"repo root", ".", "alink", "alink/data.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			if err := copyWorkingTree(t.Context(), repo, dst, tc.start, false, testEnv()); err != nil {
				t.Fatal(err)
			}
			if entries, err := os.ReadDir(filepath.Join(dst, filepath.FromSlash(tc.checkDir))); err != nil || len(entries) == 0 {
				t.Fatalf("ReadDir(%s) = %v, %v", tc.checkDir, entries, err)
			}
			if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(tc.checkFile))); err != nil {
				t.Fatalf("Stat(%s): %v", tc.checkFile, err)
			}
		})
	}
}
