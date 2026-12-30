package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestMain(m *testing.M) {
	os.Exit(testrepo.Main(m))
}

func testReviewEnv() review.Env {
	env := readProcessEnv().review
	env.DisableWorkspace = false
	return env
}

func TestReviewFromSubdirectory(t *testing.T) {
	t.Parallel()
	userDir := t.TempDir()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	r, err := openFixture(t, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{UserDir: userDir, Repo: r.RepoRoot(), Project: r.Dir}
	if err := book.Add(c, review.View{Patch: patch}, review.NoteInput{Start: 1, End: 1, Comment: "Verify dependency"}); err != nil {
		t.Fatal(err)
	}
	sub, err := review.Open(t.Context(), filepath.Join(dir, "vendor"), review.Options{Env: testReviewEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if sub.Dir != r.Dir || len(sub.Changes) != 1 || sub.Changes[0].Path != "vendor/dep.go" {
		t.Fatalf("subdirectory review: dir=%q changes=%+v", sub.Dir, sub.Changes)
	}
	loaded, err := review.OpenNotebook(t.Context(), userDir, sub.RepoRoot(), sub.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if notes := loaded.For(sub.Changes[0], patch); len(notes) != 1 || notes[0].Comment != "Verify dependency" {
		t.Fatalf("notes from subdirectory: %+v", notes)
	}

	broken := filepath.Join(review.NotesPath(userDir, r.Dir), "broken.json")
	if err := os.WriteFile(broken, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err = review.OpenNotebook(t.Context(), userDir, sub.RepoRoot(), sub.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Skipped) != 1 || !strings.Contains(loaded.Skipped[0].Err.Error(), "broken.json") {
		t.Fatalf("skipped notes = %+v", loaded.Skipped)
	}
	if notes := loaded.For(sub.Changes[0], patch); len(notes) != 1 || notes[0].Comment != "Verify dependency" {
		t.Fatalf("valid notes with damaged sibling: %+v", notes)
	}
}

func TestReviewThroughSymlink(t *testing.T) {
	from, target := t.TempDir(), t.TempDir()
	for _, repo := range []string{from, target} {
		testrepo.Git(t, repo, "init", "-q")
		testrepo.Write(t, repo, "go.mod", "module example.org/app\n")
	}
	testrepo.Write(t, from, "vendor/from.go", "package from\n")
	testrepo.Write(t, target, "vendor/target.go", "package target\n")
	testrepo.Write(t, target, "child/main.go", "package main\n")
	if err := os.Symlink(filepath.Join(target, "child"), filepath.Join(from, "shortcut")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	check := func(dir string) {
		t.Helper()
		r, err := review.Open(t.Context(), dir, review.Options{Env: testReviewEnv()})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if len(r.Changes) != 1 || r.Changes[0].Path != "vendor/target.go" {
			t.Errorf("review for %q selected the wrong module: %+v", dir, r.Changes)
		}
	}
	t.Chdir(from)
	check("shortcut")
	check("shortcut/..")
	check(filepath.Join(from, "shortcut"))
	t.Chdir(filepath.Join(from, "shortcut"))
	check("")
}

func TestWorkspaceReview(t *testing.T) {
	t.Parallel()
	env := testReviewEnv()
	userDir := t.TempDir()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.work", "go 1.27.4\nuse ./svc\n")
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n")
	testrepo.Write(t, dir, "svc/cmd/main.go", "package main\n")
	const dep = "example.org/lib"
	testrepo.Write(t, dir, "vendor/modules.txt", "## workspace\n# "+dep+" v1.2.3\n## explicit\n"+dep+"\n")
	testrepo.Write(t, dir, "vendor/"+dep+"/lib.go", "package lib\n")
	r, err := review.Open(t.Context(), dir, review.Options{Env: env})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	book := review.Notebook{UserDir: userDir, Repo: r.RepoRoot(), Project: r.Dir}
	if err := book.Add(c, review.View{Patch: patch}, review.NoteInput{Start: 1, End: 1, Comment: "shared comment"}); err != nil {
		t.Fatal(err)
	}
	for _, start := range []string{".", "svc", "svc/cmd"} {
		opened, err := review.Open(t.Context(), filepath.Join(dir, start), review.Options{Env: env})
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, ch := range opened.Changes {
			if ch.Module != dep {
				continue
			}
			found = true
			p, err := opened.Patch(t.Context(), ch)
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := review.OpenNotebook(t.Context(), userDir, opened.RepoRoot(), opened.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if notes := loaded.For(ch, p); len(notes) != 1 || notes[0].Comment != "shared comment" || !strings.Contains(p, "+package lib") {
				t.Fatalf("review from %s: notes=%+v patch=%q", start, notes, p)
			}
		}
		if err := opened.Close(); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatalf("review from %s missed %s", start, dep)
		}
	}

	svc := filepath.Join(dir, "svc")
	const local = "vendor/local.go"
	testrepo.Write(t, svc, local, "package local\n")
	testrepo.Git(t, svc, "add", "-f", "--", local)
	base := testrepo.Git(t, svc, "write-tree")
	if err := os.RemoveAll(filepath.Join(svc, "vendor")); err != nil {
		t.Fatal(err)
	}
	r, err = review.Open(t.Context(), svc, review.Options{Base: base, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	want, err := filepath.EvalSymlinks(svc)
	if err != nil {
		t.Fatal(err)
	}
	if r.Dir != want || len(r.Changes) != 1 || r.Changes[0].Path != local || r.Changes[0].Status != "D" {
		t.Fatalf("deleted module vendor tree: %+v", r)
	}
}

func TestUnvendoredModuleOutsideWorkspace(t *testing.T) {
	t.Parallel()
	env := testReviewEnv()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse ./svc\n")
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n")
	testrepo.Write(t, dir, "tools/go.mod", "module example.org/tools\n\ngo 1.23\n")
	testrepo.Write(t, dir, "tools/cmd/tool.go", "package main\nfunc main() {}\n")
	testrepo.Git(t, dir, "add", ".")
	base := testrepo.Git(t, dir, "write-tree")
	start := filepath.Join(dir, "tools", "cmd")
	r, err := review.Open(t.Context(), start, review.Options{Base: base, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	want, err := filepath.EvalSymlinks(filepath.Join(dir, "tools"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Dir != want {
		t.Errorf("review root %q, want %q", r.Dir, want)
	}
	baseInput, workInput := r.SourceInputs()
	if baseInput != "go.mod" || workInput != "go.mod" || len(r.Changes) != 0 {
		t.Fatalf("unchanged generated review: sources=(%q, %q) changes=%+v", baseInput, workInput, r.Changes)
	}
}

func TestWorkspaceManifestOutsideRepository(t *testing.T) {
	t.Parallel()
	env := testReviewEnv()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\n\ngo 1.23\n")
	outside := t.TempDir()
	testrepo.Write(t, outside, "go.work", "go 1.23\nuse ./other\n")
	if err := os.Symlink(filepath.Join(outside, "go.work"), filepath.Join(dir, "go.work")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if _, err := review.Open(t.Context(), filepath.Join(dir, "app"), review.Options{Env: env}); err == nil || !strings.Contains(err.Error(), "go.work") {
		t.Fatalf("external workspace manifest: %v", err)
	}
}

func TestFlagDiagnostics(t *testing.T) {
	t.Parallel()
	var diagnostics strings.Builder
	err := run([]string{"-unknown"}, io.Discard, &diagnostics)
	if _, ok := errors.AsType[usageError](err); !ok || !strings.Contains(err.Error(), "-unknown") || diagnostics.Len() != 0 {
		t.Fatalf("unknown flag: error %v, stderr %q", err, &diagnostics)
	}
	if err := run([]string{"-help"}, io.Discard, &diagnostics); err != nil ||
		!strings.Contains(diagnostics.String(), "Usage: vendorseal") || !strings.Contains(diagnostics.String(), "vendorseal scan") ||
		!strings.Contains(diagnostics.String(), "-range") || !strings.Contains(diagnostics.String(), "-debug") {
		t.Fatalf("help: error %v, stderr %q", err, &diagnostics)
	}
	for _, args := range [][]string{
		{"-base", "main", "-range", "main..feature"},
		{"-base", "", "-range", "main..feature"},
		{"-base", "main", "-range", ""},
		{"-range", ""},
		{"-range", "main.."},
		{"-range", "..feature"},
		{"-range", "main"},
		{"-range", "a..b..c"},
		{"-target", ""},
		{"-target", "linux"},
		{"-target", "Linux/amd64"},
		{"scan", "-provider", "claude", "-model", "model", "-base", "main", "-range", "main..feature"},
		{"scan", "-provider", "claude", "-model", "model", "-range", ""},
		{"scan", "-provider", "claude", "-model", "model", "-range", "main..."},
	} {
		err := run(args, io.Discard, io.Discard)
		if _, ok := errors.AsType[usageError](err); !ok {
			t.Errorf("run(%q): got %v, want usageError", args, err)
		}
	}
	if err := run([]string{"-base", "main", "-range", "main..feature"}, io.Discard, io.Discard); !strings.Contains(err.Error(), "-base and -range") {
		t.Errorf("mutual exclusion error = %v, want mention of -base and -range", err)
	}
}

func TestVersionFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"-version"}, {"scan", "-version"}} {
		var out, diagnostics strings.Builder
		if err := run(args, &out, &diagnostics); err != nil {
			t.Fatalf("run(%q): %v", args, err)
		}
		version, ok := strings.CutPrefix(out.String(), "vendorseal ")
		if !ok || strings.TrimSpace(version) == "" || !strings.HasSuffix(version, "\n") || strings.Count(version, "\n") != 1 {
			t.Errorf("run(%q) wrote %q, want a single version line", args, out.String())
		}
		if diagnostics.Len() != 0 {
			t.Errorf("run(%q) wrote to stderr: %q", args, diagnostics.String())
		}
	}
}

func openFixture(t *testing.T, dir, base string, all bool) (*review.Session, error) {
	t.Helper()
	testrepo.EnsureModule(t, dir)
	return review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: all, Env: testReviewEnv()})
}

func TestDebugFlagScan(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\nconst X = 1\n")

	var outQuiet, errQuiet strings.Builder
	if err := run([]string{"scan", "-provider", "codex", "-model", "gpt-5", "-format", "json", "-dry-run", "-base", base, dir}, &outQuiet, &errQuiet); err != nil {
		t.Fatalf("quiet scan: %v", err)
	}
	if errQuiet.Len() != 0 {
		t.Fatalf("quiet dry-run wrote to stderr: %q", errQuiet.String())
	}

	var outDebug, errDebug strings.Builder
	if err := run([]string{"scan", "-debug", "-provider", "codex", "-model", "gpt-5", "-format", "json", "-dry-run", "-base", base, dir}, &outDebug, &errDebug); err != nil {
		t.Fatalf("debug scan: %v", err)
	}
	if outDebug.String() != outQuiet.String() {
		t.Fatalf("debug flag altered stdout report:\ngot:  %q\nwant: %q", outDebug.String(), outQuiet.String())
	}
	if !strings.Contains(errDebug.String(), "level=DEBUG") || !strings.Contains(errDebug.String(), "starting scan") || !strings.Contains(errDebug.String(), "planned scan batch") {
		t.Fatalf("debug stderr missing expected slog output: %q", errDebug.String())
	}
}
