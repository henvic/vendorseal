package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrintReviewFromSubdirectory(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.mod", "module example.org/app\n")
	fixtureFile(t, dir, "vendor/dep.go", "package dep\n")
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	c := r.Files[0]
	patch, err := r.Patch(c)
	if err != nil {
		t.Fatal(err)
	}
	book := &notebook{dir: dir}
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

	fixtureFile(t, dir, notesDir+"/broken.json", "{")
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
		if partial.String() != out.String() || !strings.Contains(diagnostics.String(), notesDir+"/broken.json") {
			t.Fatalf("partial report %q, diagnostics %q", partial.String(), diagnostics.String())
		}
	}
}

func TestWorkspaceReview(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.work", "go 1.27.4\nuse ./svc\n")
	fixtureFile(t, dir, "svc/go.mod", "module example.org/svc\n")
	fixtureFile(t, dir, "svc/cmd/main.go", "package main\n")
	const dep = "example.org/lib"
	fixtureFile(t, dir, "vendor/modules.txt", "## workspace\n# "+dep+" v1.2.3\n## explicit\n"+dep+"\n")
	fixtureFile(t, dir, "vendor/"+dep+"/lib.go", "package lib\n")
	r, err := openReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := r.Files[0]
	patch, err := r.Patch(c)
	if err != nil {
		t.Fatal(err)
	}
	book := notebook{dir: dir}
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
	fixtureFile(t, svc, local, "package local\n")
	fixtureGit(t, svc, "add", "-f", "--", local)
	base := fixtureGit(t, svc, "write-tree")
	if err := os.RemoveAll(filepath.Join(svc, "vendor")); err != nil {
		t.Fatal(err)
	}
	r, err = openReview(svc, base)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.dir != svc || len(r.Files) != 1 || r.Files[0].Path != local || r.Files[0].Status != "D" {
		t.Fatalf("deleted module vendor tree: %+v", r)
	}
}

func TestUnvendoredModuleOutsideWorkspace(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.work", "go 1.23\nuse ./svc\n")
	fixtureFile(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n")
	fixtureFile(t, dir, "tools/go.mod", "module example.org/tools\n\ngo 1.23\n")
	fixtureFile(t, dir, "tools/cmd/tool.go", "package main\nfunc main() {}\n")
	fixtureGit(t, dir, "add", ".")
	base := fixtureGit(t, dir, "write-tree")
	start := filepath.Join(dir, "tools", "cmd")
	r, err := openReview(start, base)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "tools"); r.dir != want {
		t.Errorf("review root %q, want %q", r.dir, want)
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
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "app/go.mod", "module example.org/app\n\ngo 1.23\n")
	outside := t.TempDir()
	fixtureFile(t, outside, "go.work", "go 1.23\nuse ./other\n")
	if err := os.Symlink(filepath.Join(outside, "go.work"), filepath.Join(dir, "go.work")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if _, err := openReview(filepath.Join(dir, "app"), ""); err == nil || !strings.Contains(err.Error(), "go.work") {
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
	notes := []note{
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
		notes []note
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

func TestReviewTextMarkers(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"\u202e", "⟦U+202E⟧"},
		{`\u202e`, `\u202e`},
		{"⟦U+202E⟧", "⟦U+27E6⟧U+202E⟧"},
		{"\xff", "⟦0xFF⟧"},
		{"\t", "⟦U+0009⟧"},
		{"⇥", "⇥"},
		{"\u034f\ufe0f\U000e0100", "⟦U+034F⟧⟦U+FE0F⟧⟦U+E0100⟧"},
		{"\u115f\u1160\u3164\uffa0\u2800", "⟦U+115F⟧⟦U+1160⟧⟦U+3164⟧⟦U+FFA0⟧⟦U+2800⟧"},
		{"e\u0301한글", "e\u0301한글"},
	} {
		if got := safeText(tc.input); got != tc.want {
			t.Errorf("safeText(%q) = %q, want %q", tc.input, got, tc.want)
		}
		want := tc.want
		if tc.input == "\t" {
			want = "\t"
		}
		if got := safeSource(tc.input); got != want {
			t.Errorf("safeSource(%q) = %q, want %q", tc.input, got, want)
		}
	}
}

func TestFlagDiagnostics(t *testing.T) {
	var diagnostics strings.Builder
	err := run([]string{"-unknown"}, false, io.Discard, &diagnostics)
	if _, ok := err.(usageError); !ok || !strings.Contains(err.Error(), "-unknown") || diagnostics.Len() != 0 {
		t.Fatalf("unknown flag: error %v, stderr %q", err, &diagnostics)
	}
	if err := run([]string{"-help"}, false, io.Discard, &diagnostics); err != nil ||
		!strings.Contains(diagnostics.String(), "Usage: vendorseal") || !strings.Contains(diagnostics.String(), "-print") {
		t.Fatalf("help: error %v, stderr %q", err, &diagnostics)
	}
}
