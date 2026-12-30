package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func snapshotReport(t *testing.T, dir, base string) string {
	t.Helper()
	r, err := review.Open(t.Context(), dir, review.Options{Base: base, Env: testReviewEnv()})
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	defer func() {
		if err := r.Close(); err != nil {
			t.Fatalf("close review: %v", err)
		}
	}()
	var out strings.Builder
	found := false
	for _, c := range r.Changes {
		if c.Module != testrepo.Module {
			continue
		}
		found = true
		patch, err := r.Patch(t.Context(), c)
		if err != nil {
			t.Fatalf("patch %s: %v", c.Path, err)
		}
		out.WriteString("[" + c.Module + "] " + c.Status + "  " + c.Path + "\n" + patch)
	}
	if !found {
		return "No dependency changes for " + testrepo.Module + "\n"
	}
	return out.String()
}

func TestGeneratedPackageChanges(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	for _, name := range []string{"staged", "tests", "unused"} {
		testrepo.Write(t, dir, "dep/"+name+"/pkg.go", "package "+name+"\n")
	}
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "other.go", "package app\nimport _ \""+testrepo.Module+"/staged\"\n")
	testrepo.Git(t, dir, "add", "other.go")
	testrepo.Write(t, dir, "app_test.go", "package app\nimport _ \""+testrepo.Module+"/tests\"\n")
	testrepo.Write(t, dir, "dep/dep.go", "package dep\nconst Version = 2\n")
	status := testrepo.Git(t, dir, "status", "--porcelain", "-uall")
	index := testrepo.Git(t, dir, "write-tree")
	out := snapshotReport(t, dir, base)
	for _, want := range []string{
		"M  vendor/" + testrepo.Module + "/dep.go",
		"-const Version = 1\n+const Version = 2",
		"A  vendor/" + testrepo.Module + "/staged/pkg.go",
		"A  vendor/" + testrepo.Module + "/tests/pkg.go",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in report:\n%s", want, out)
		}
	}
	if strings.Contains(out, "/unused/") {
		t.Errorf("unused package in report:\n%s", out)
	}
	if after := testrepo.Git(t, dir, "status", "--porcelain", "-uall"); after != status {
		t.Errorf("checkout before review:\n%s\nafter review:\n%s", status, after)
	}
	if after := testrepo.Git(t, dir, "write-tree"); after != index {
		t.Fatalf("index changed from %s to %s", index, after)
	}
}

func TestGeneratedUpgradeNotes(t *testing.T) {
	t.Parallel()
	userDir := t.TempDir()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "dep2/go.mod", "module "+testrepo.Module+"\n\ngo 1.23\n")
	testrepo.Write(t, dir, "dep2/dep.go", "package dep\nconst Version = 2\n")
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.1.0", "./dep2"))
	r, err := review.Open(t.Context(), dir, review.Options{Base: base, Env: testReviewEnv()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, c := range r.Changes {
		if c.Path != "vendor/"+testrepo.Module+"/dep.go" {
			continue
		}
		if c.Module != testrepo.Module || !strings.HasPrefix(c.OldVersion, "v1.0.0 ") || !strings.HasPrefix(c.NewVersion, "v1.1.0 ") {
			t.Fatalf("module versions for %s: %s -> %s", c.Module, c.OldVersion, c.NewVersion)
		}
		f, err := r.CachedFile(t.Context(), c)
		if err != nil || f.Source != "package dep\nconst Version = 2\n" {
			t.Fatalf("generated file: %q, %v", f.Source, err)
		}
		book := review.Notebook{UserDir: userDir, Repo: r.RepoRoot(), Project: r.Dir}
		if err := book.Add(c, f, review.NoteInput{Start: 2, End: 2, Comment: "reviewed upgrade"}); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := review.Open(t.Context(), dir, review.Options{Base: base, Env: testReviewEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	book, err := review.OpenNotebook(t.Context(), userDir, reopened.RepoRoot(), reopened.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var matched bool
	for _, c := range reopened.Changes {
		if c.Path != "vendor/"+testrepo.Module+"/dep.go" {
			continue
		}
		f, err := reopened.CachedFile(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		notes := book.MatchingView(c, f)
		if len(notes) == 1 && notes[0].Start == 2 && notes[0].Comment == "reviewed upgrade" {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("missing note on regenerated snapshot: %+v", book.Notes)
	}
}

func TestFirstModuleSnapshot(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	for _, revision := range []string{"", base} {
		if out := snapshotReport(t, dir, revision); !strings.Contains(out, "A  vendor/"+testrepo.Module+"/dep.go") {
			t.Errorf("first dependency with base %q:\n%s", revision, out)
		}
	}
}

func TestMixedVendorSnapshots(t *testing.T) {
	t.Parallel()
	for _, vendoredBase := range []bool{true, false} {
		name := "vendored working tree"
		if vendoredBase {
			name = "vendored base"
		}
		t.Run(name, func(t *testing.T) {
			dir := testrepo.New(t)
			testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
			testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
			writeVendor := func() {
				testrepo.Write(t, dir, "vendor/modules.txt", "# "+testrepo.Module+" v1.0.0 => ./dep\n## explicit; go 1.23\n"+testrepo.Module+"\n# "+testrepo.Module+" => ./dep\n")
				testrepo.Write(t, dir, "vendor/"+testrepo.Module+"/dep.go", "package dep\nconst Version = 42\n")
				testrepo.Write(t, dir, "vendor/"+testrepo.Module+"/extra.txt", "locally added\n")
			}
			if vendoredBase {
				writeVendor()
			}
			base := testrepo.Tree(t, dir)
			if vendoredBase {
				if err := os.RemoveAll(filepath.Join(dir, "vendor")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeVendor()
			}
			out := snapshotReport(t, dir, base)
			change, extra := "-const Version = 1\n+const Version = 42", "A"
			if vendoredBase {
				change, extra = "-const Version = 42\n+const Version = 1", "D"
			}
			if !strings.Contains(out, change) || !strings.Contains(out, extra+"  vendor/"+testrepo.Module+"/extra.txt") {
				t.Errorf("unexpected mixed review:\n%s", out)
			}
			r, err := openFixture(t, dir, base, true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			for _, file := range r.Inventory {
				if file.GeneratedManifest {
					t.Errorf("file %q is present in a real vendor tree", file.Path)
				}
			}
		})
	}
}

func TestGeneratedWorkspace(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse (\n ./app\n ./tool\n)\n")
	testrepo.Write(t, dir, "app/go.mod", testrepo.GoMod("v1.0.0", "../dep"))
	testrepo.Write(t, dir, "app/app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	testrepo.Write(t, dir, "tool/go.mod", "module example.org/tool\n\ngo 1.23\n")
	testrepo.Write(t, dir, "tool/tool.go", "package tool\n")
	testrepo.Write(t, dir, "dep/extra/pkg.go", "package extra\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "tool/tool.go", "package tool\nimport _ \""+testrepo.Module+"/extra\"\n")
	fromMember := snapshotReport(t, filepath.Join(dir, "app"), base)
	if !strings.Contains(fromMember, "A  vendor/"+testrepo.Module+"/extra/pkg.go") {
		t.Fatalf("workspace review from sibling module:\n%s", fromMember)
	}
	if fromRoot := snapshotReport(t, dir, base); fromRoot != fromMember {
		t.Fatalf("workspace root and member produced different reports:\n%s\n%s", fromRoot, fromMember)
	}
}

func TestNestedSnapshotEmbeddedAsset(t *testing.T) {
	t.Parallel()
	repo := testrepo.New(t)
	project := filepath.Join(repo, "app")
	testrepo.Write(t, project, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, project, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	testrepo.Write(t, project, "dep/go.mod", "module "+testrepo.Module+"\n\ngo 1.23\n")
	testrepo.Write(t, project, "dep/pkg.go", "package dep\nimport \"embed\"\n//go:embed all:assets\nvar files embed.FS\n")
	testrepo.Write(t, project, "dep/assets/public.txt", "public\n")
	base := testrepo.Tree(t, repo)
	const asset = "assets/.vendorseal/data.txt"
	testrepo.Write(t, project, "dep/"+asset, "working asset\n")
	if out := snapshotReport(t, project, base); !strings.Contains(out, "A  vendor/"+testrepo.Module+"/"+asset) {
		t.Fatalf("embedded file missing from review:\n%s", out)
	}
}

func TestGeneratedReviewRequiresDeclaredDependency(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	// Tidy could resolve the newly imported module through the replacement.
	mod := "module example.org/app\n\ngo 1.23\n\nreplace " + testrepo.Module + " => ./dep\n"
	testrepo.Write(t, dir, "go.mod", mod)
	testrepo.Write(t, dir, "app.go", "package app\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	before := testrepo.Git(t, dir, "status", "--porcelain", "-uall")
	_, err := review.Open(t.Context(), dir, review.Options{Base: base, Env: testReviewEnv()})
	if err == nil || !strings.Contains(err.Error(), testrepo.Module) {
		t.Fatalf("missing dependency diagnostic: %v", err)
	}
	if after := testrepo.Git(t, dir, "status", "--porcelain", "-uall"); after != before {
		t.Fatalf("checkout changed on generation error:\n%s\n%s", before, after)
	}
}

func TestSnapshotCleanupInsideRepository(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "tmp/app.go", "package app\n")
	base := testrepo.Tree(t, dir)
	tmp := filepath.Join(dir, "tmp")
	for _, env := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(env, tmp)
	}
	checkCleanup := func() {
		t.Helper()
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 1 || entries[0].Name() != "app.go" {
			t.Errorf("temporary directory after review: %v, %v", entries, err)
		}
	}
	testrepo.Write(t, dir, "tmp/app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	if out := snapshotReport(t, dir, base); !strings.Contains(out, "A  vendor/"+testrepo.Module+"/dep.go") {
		t.Fatalf("working package under TMPDIR missing from review:\n%s", out)
	}
	checkCleanup()
	testrepo.Write(t, dir, "tmp/app.go", "package app\nimport _ \"example.org/missing\"\n")
	if _, err := review.Open(t.Context(), dir, review.Options{Base: base, Env: testReviewEnv()}); err == nil {
		t.Fatal("expected a missing dependency error")
	}
	checkCleanup()
}

func TestSnapshotCheckoutLineEndings(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Git(t, dir, "config", "core.autocrlf", "true")
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	base := testrepo.Tree(t, dir)
	// Force a checkout so the local replacement has CRLF on disk and LF in Git.
	const path = "dep/dep.go"
	if err := os.Remove(filepath.Join(dir, path)); err != nil {
		t.Fatal(err)
	}
	testrepo.Git(t, dir, "checkout-index", "--", path)
	if b, err := os.ReadFile(filepath.Join(dir, path)); err != nil || !strings.Contains(string(b), "\r\n") {
		t.Fatalf("expected checked-out CRLF: %q, %v", b, err)
	}
	if out := snapshotReport(t, dir, base); !strings.Contains(out, "No dependency changes for "+testrepo.Module) {
		t.Fatalf("unexpected line-ending changes:\n%s", out)
	}
}

func TestGeneratedReplacementOutsideRepository(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	outside := t.TempDir()
	testrepo.Write(t, outside, "go.mod", "module "+testrepo.Module+"\n\ngo 1.23\n")
	testrepo.Write(t, outside, "dep.go", "package dep\n")
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	relative, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{relative, outside} {
		path = filepath.ToSlash(path)
		testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", path))
		_, err := review.Open(t.Context(), dir, review.Options{Env: testReviewEnv()})
		if err == nil || !strings.Contains(err.Error(), "repository") || !strings.Contains(err.Error(), path) {
			t.Errorf("outside replacement %q: %v", path, err)
		}
	}
}

func TestSnapshotRequiresLocalToolchain(t *testing.T) {
	for _, kind := range []string{"mod", "work"} {
		t.Run(kind, func(t *testing.T) {
			dir := testrepo.New(t)
			t.Setenv("GOTOOLCHAIN", "auto")
			t.Setenv("GOMODCACHE", t.TempDir())
			if kind == "mod" {
				testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.999.0\n")
			} else {
				testrepo.Write(t, dir, "go.work", "go 1.999.0\nuse ./dep\n")
			}
			_, err := review.Open(t.Context(), dir, review.Options{Env: testReviewEnv()})
			if err == nil || !strings.Contains(err.Error(), "GOTOOLCHAIN=local") || strings.Contains(err.Error(), "downloading") {
				t.Fatalf("expected a local toolchain version error, got %v", err)
			}
		})
	}
}
