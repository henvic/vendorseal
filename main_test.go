package main

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestPrintReviewFromSubdirectory(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	r, err := openFixture(t, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: dir}
	if err := book.Add(c, patch, "1: Verify dependency"); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"-print", filepath.Join(dir, "vendor")}, true, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "│   Note 1: Verify dependency\n│ +package dep\n") {
		t.Fatalf("missing annotated addition in %q", out.String())
	}

	testrepo.Write(t, dir, review.NotesDir+"/broken.json", "{")
	for _, interactive := range []bool{false, true} {
		args := []string{dir}
		if interactive {
			args = []string{"-print", dir}
		}
		var partial, diagnostics strings.Builder
		err := run(args, interactive, &partial, &diagnostics)
		if err == nil || !strings.Contains(err.Error(), "incomplete report") {
			t.Fatalf("print with damaged note: %v", err)
		}
		if partial.String() != out.String() || !strings.Contains(diagnostics.String(), review.NotesDir+"/broken.json") {
			t.Fatalf("partial report %q, diagnostics %q", partial.String(), diagnostics.String())
		}
	}
}

func TestPrintReviewThroughSymlink(t *testing.T) {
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
	check := func(args ...string) {
		t.Helper()
		var out strings.Builder
		if err := run(args, false, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "vendor/target.go") || strings.Contains(out.String(), "vendor/from.go") {
			t.Errorf("review for %q selected the wrong module:\n%s", args, out.String())
		}
	}
	t.Chdir(from)
	check("-print", "shortcut")
	check("-print", "shortcut/..")
	check("-print", filepath.Join(from, "shortcut"))
	t.Chdir(filepath.Join(from, "shortcut"))
	check("-print")
}

func TestWorkspaceReview(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.work", "go 1.27.4\nuse ./svc\n")
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n")
	testrepo.Write(t, dir, "svc/cmd/main.go", "package main\n")
	const dep = "example.org/lib"
	testrepo.Write(t, dir, "vendor/modules.txt", "## workspace\n# "+dep+" v1.2.3\n## explicit\n"+dep+"\n")
	testrepo.Write(t, dir, "vendor/"+dep+"/lib.go", "package lib\n")
	r, err := review.Open(t.Context(), dir, review.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	book := review.Notebook{Dir: dir}
	if err := book.Add(c, patch, "1: shared comment"); err != nil {
		t.Fatal(err)
	}
	for _, start := range []string{".", "svc", "svc/cmd"} {
		var out strings.Builder
		if err := run([]string{"-print", "-module", dep, filepath.Join(dir, start)}, false, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Note 1: shared comment") || !strings.Contains(out.String(), "+package lib") {
			t.Fatalf("review from %s: %s", start, &out)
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
	r, err = review.Open(t.Context(), svc, review.Options{Base: base})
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
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse ./svc\n")
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n")
	testrepo.Write(t, dir, "tools/go.mod", "module example.org/tools\n\ngo 1.23\n")
	testrepo.Write(t, dir, "tools/cmd/tool.go", "package main\nfunc main() {}\n")
	testrepo.Git(t, dir, "add", ".")
	base := testrepo.Git(t, dir, "write-tree")
	start := filepath.Join(dir, "tools", "cmd")
	r, err := review.Open(t.Context(), start, review.Options{Base: base})
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(dir, "tools"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Dir != want {
		t.Errorf("review root %q, want %q", r.Dir, want)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"-base", base, start}, false, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "generated") || !strings.Contains(out.String(), "No dependency changes") {
		t.Fatalf("unchanged generated review: %q", out.String())
	}
}

func TestWorkspaceManifestOutsideRepository(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\n\ngo 1.23\n")
	outside := t.TempDir()
	testrepo.Write(t, outside, "go.work", "go 1.23\nuse ./other\n")
	if err := os.Symlink(filepath.Join(outside, "go.work"), filepath.Join(dir, "go.work")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if _, err := review.Open(t.Context(), filepath.Join(dir, "app"), review.Options{}); err == nil || !strings.Contains(err.Error(), "go.work") {
		t.Fatalf("external workspace manifest: %v", err)
	}
}

func TestPrintInlineNotes(t *testing.T) {
	const patch = `--- a/source.go
+++ b/source.go
@@ -1,4 +1,4 @@
 keep
-old
-	removed
+	key	value
+
 keep
@@ -42 +42 @@
-old
+new
`
	notes := []review.Note{
		{Old: true, Start: 2, End: 3, Comment: "old range\n\nfollow-up"},
		{Start: 2, End: 2, Comment: "new line"},
		{Start: 2, End: 3, Comment: "new range"},
		{Start: 4, End: 4, Comment: "context"},
		{Start: 42, End: 42, Comment: "second hunk\x1b"},
	}
	const annotated = `--- a/source.go
+++ b/source.go
@@ -1,4 +1,4 @@
   keep
│   Note old 2-3: old range
│
│   follow-up
│ -old
│ -	removed
│   Note 2: new line
│   Note 2-3: new range
│ +	key	value
│ +
│   Note 4: context
│  keep
@@ -42 +42 @@
  -old
│   Note 42: second hunk⟦U+001B⟧
│ +new
`
	for _, tc := range []struct {
		name  string
		notes []review.Note
		want  string
	}{
		{"annotated", notes, annotated},
		{"plain", nil, patch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			w := bufio.NewWriter(&out)
			printPatch(w, patch, tc.notes)
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); got != tc.want {
				t.Errorf("printed diff:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestPrintMixedDiffNote(t *testing.T) {
	const patch = "@@ -37,4 +43,4 @@\n before\n-switch fileType {\n-case oldKey:\n+switch keyType {\n+case newKey:\n after\n"
	n, err := review.ParseNote(review.Change{Path: "vendor/key.go"}, patch, "old 38-39 → new 44-45: Check this replacement.")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	w := bufio.NewWriter(&out)
	printPatch(w, patch, []review.Note{n})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	const want = `@@ -37,4 +43,4 @@
   before
│   Note old 38-39 → new 44-45: Check this replacement.
│ -switch fileType {
│ -case oldKey:
│ +switch keyType {
│ +case newKey:
   after
`
	if out.String() != want {
		t.Errorf("printed mixed note:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestPrintNotesOutsideDiff(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.EnsureModule(t, dir)
	const path = "vendor/dep.go"
	const body = "package dep\n"
	padding := strings.Repeat("// unchanged\n", 20)
	testrepo.Write(t, dir, path, body+padding+"var Value = 1\n")
	testrepo.Git(t, dir, "add", ".")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, path, body+padding+"var Value = 2\n")
	r, err := openFixture(t, dir, base, false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := r.Changes[0]
	view, err := r.File(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: dir}
	for _, input := range []string{"1: package note", "2-21: overlaps the hunk"} {
		if err := book.AddSource(c, view, input); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := run([]string{"-print", "-base", base, dir}, false, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := view.Patch + "\nNotes outside this diff\n│   Note 1: package note\n│   Note 2-21: overlaps the hunk\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("printed review:\n%s\nwant suffix:\n%s", out.String(), want)
	}
}

func TestPrintNotesOnModeChange(t *testing.T) {
	const patch = "old mode 100644\nnew mode 100755\n"
	var out strings.Builder
	w := bufio.NewWriter(&out)
	printPatch(w, patch, []review.Note{{Source: "src", Start: 6, End: 8, Comment: "check\x1b\nagain"}})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	const want = patch + "\nNotes outside this diff\n│   Note 6-8: check⟦U+001B⟧\n│   again\n"
	if got := out.String(); got != want {
		t.Errorf("printed mode change:\n%s\nwant:\n%s", got, want)
	}
}

func TestFlagDiagnostics(t *testing.T) {
	var diagnostics strings.Builder
	err := run([]string{"-unknown"}, false, io.Discard, &diagnostics)
	if _, ok := errors.AsType[usageError](err); !ok || !strings.Contains(err.Error(), "-unknown") || diagnostics.Len() != 0 {
		t.Fatalf("unknown flag: error %v, stderr %q", err, &diagnostics)
	}
	if err := run([]string{"-help"}, false, io.Discard, &diagnostics); err != nil ||
		!strings.Contains(diagnostics.String(), "Usage: vendorseal") || !strings.Contains(diagnostics.String(), "-print") {
		t.Fatalf("help: error %v, stderr %q", err, &diagnostics)
	}
}

func TestVersionFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"-version"}, {"web", "-version"}} {
		var out, diagnostics strings.Builder
		if err := run(args, true, &out, &diagnostics); err != nil {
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
	return review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: all})
}
