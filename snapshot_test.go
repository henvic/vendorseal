package main

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const testModule = "example.org/dep"

func snapshotRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "dep/go.mod", "module "+testModule+"\n\ngo 1.23\n")
	fixtureFile(t, dir, "dep/dep.go", "package dep\nconst Version = 1\n")
	return dir
}

func appModule(version, replacement string) string {
	return "module example.org/app\n\ngo 1.23\n\nrequire " + testModule + " " + version + "\n\nreplace " + testModule + " => " + strconv.Quote(replacement) + "\n"
}

func snapshotBase(t *testing.T, dir string) string {
	t.Helper()
	fixtureGit(t, dir, "add", ".")
	return fixtureGit(t, dir, "write-tree")
}

func snapshotReport(t *testing.T, dir, base string) string {
	t.Helper()
	var out, diagnostics strings.Builder
	if err := run([]string{"-print", "-base", base, "-module", testModule, dir}, false, &out, &diagnostics); err != nil {
		t.Fatalf("review: %v\n%s", err, &diagnostics)
	}
	return out.String()
}

func TestGeneratedPackageChanges(t *testing.T) {
	dir := snapshotRepo(t)
	fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	for _, name := range []string{"staged", "tests", "unused"} {
		fixtureFile(t, dir, "dep/"+name+"/pkg.go", "package "+name+"\n")
	}
	base := snapshotBase(t, dir)
	fixtureFile(t, dir, "other.go", "package app\nimport _ \""+testModule+"/staged\"\n")
	fixtureGit(t, dir, "add", "other.go")
	fixtureFile(t, dir, "app_test.go", "package app\nimport _ \""+testModule+"/tests\"\n")
	fixtureFile(t, dir, "dep/dep.go", "package dep\nconst Version = 2\n")
	status := fixtureGit(t, dir, "status", "--porcelain", "-uall")
	index := fixtureGit(t, dir, "write-tree")
	out := snapshotReport(t, dir, base)
	for _, want := range []string{
		"M  vendor/" + testModule + "/dep.go",
		"-const Version = 1\n+const Version = 2",
		"A  vendor/" + testModule + "/staged/pkg.go",
		"A  vendor/" + testModule + "/tests/pkg.go",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in report:\n%s", want, out)
		}
	}
	if strings.Contains(out, "/unused/") {
		t.Errorf("unused package in report:\n%s", out)
	}
	if after := fixtureGit(t, dir, "status", "--porcelain", "-uall"); after != status {
		t.Errorf("checkout before review:\n%s\nafter review:\n%s", status, after)
	}
	if after := fixtureGit(t, dir, "write-tree"); after != index {
		t.Fatalf("index changed from %s to %s", index, after)
	}
}

func TestBrowseUnchangedSnapshot(t *testing.T) {
	dir := snapshotRepo(t)
	fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	base := snapshotBase(t, dir)
	r, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.Files) != 0 || len(r.allFiles) != 2 {
		t.Fatalf("got %d changes, %d total files", len(r.Files), len(r.allFiles))
	}
	c := r.allFiles[0]
	if c.Module != testModule || c.Path != "vendor/"+testModule+"/dep.go" || c.Status != "=" {
		t.Fatalf("unexpected dependency: %+v", c)
	}
	fixtureFile(t, dir, "dep/dep.go", "package dep\nconst Version = 2\n")
	view, err := r.File(c)
	if err != nil || view != (fileView{Source: "package dep\nconst Version = 1\n"}) {
		t.Fatalf("opening generated source: %+v, %v", view, err)
	}
}

func TestGeneratedUpgradeNotes(t *testing.T) {
	dir := snapshotRepo(t)
	fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	base := snapshotBase(t, dir)
	fixtureFile(t, dir, "dep2/go.mod", "module "+testModule+"\n\ngo 1.23\n")
	fixtureFile(t, dir, "dep2/dep.go", "package dep\nconst Version = 2\n")
	fixtureFile(t, dir, "go.mod", appModule("v1.1.0", "./dep2"))
	r, err := openReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, c := range r.Files {
		if c.Path != "vendor/"+testModule+"/dep.go" {
			continue
		}
		if c.Module != testModule || !strings.HasPrefix(c.OldVersion, "v1.0.0 ") || !strings.HasPrefix(c.NewVersion, "v1.1.0 ") {
			t.Fatalf("module versions for %s: %s -> %s", c.Module, c.OldVersion, c.NewVersion)
		}
		f, err := r.File(c)
		if err != nil || f.Source != "package dep\nconst Version = 2\n" {
			t.Fatalf("generated file: %q, %v", f.Source, err)
		}
		book := notebook{dir: r.dir}
		if err := book.Add(c, f.Patch, "2: reviewed upgrade"); err != nil {
			t.Fatal(err)
		}
	}
	if out := snapshotReport(t, dir, base); !strings.Contains(out, "Note 2: reviewed upgrade") {
		t.Fatalf("missing note on regenerated snapshot:\n%s", out)
	}
}

func TestFirstModuleSnapshot(t *testing.T) {
	dir := snapshotRepo(t)
	base := snapshotBase(t, dir)
	fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	for _, revision := range []string{"", base} {
		if out := snapshotReport(t, dir, revision); !strings.Contains(out, "A  vendor/"+testModule+"/dep.go") {
			t.Errorf("first dependency with base %q:\n%s", revision, out)
		}
	}
}

func TestMixedVendorSnapshots(t *testing.T) {
	for _, vendoredBase := range []bool{true, false} {
		name := "vendored working tree"
		if vendoredBase {
			name = "vendored base"
		}
		t.Run(name, func(t *testing.T) {
			dir := snapshotRepo(t)
			fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
			fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
			writeVendor := func() {
				fixtureFile(t, dir, "vendor/modules.txt", "# "+testModule+" v1.0.0 => ./dep\n## explicit; go 1.23\n"+testModule+"\n# "+testModule+" => ./dep\n")
				fixtureFile(t, dir, "vendor/"+testModule+"/dep.go", "package dep\nconst Version = 42\n")
				fixtureFile(t, dir, "vendor/"+testModule+"/extra.txt", "locally added\n")
			}
			if vendoredBase {
				writeVendor()
			}
			base := snapshotBase(t, dir)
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
			if !strings.Contains(out, change) || !strings.Contains(out, extra+"  vendor/"+testModule+"/extra.txt") {
				t.Errorf("unexpected mixed review:\n%s", out)
			}
		})
	}
}

func TestGeneratedWorkspace(t *testing.T) {
	dir := snapshotRepo(t)
	fixtureFile(t, dir, "go.work", "go 1.23\nuse (\n ./app\n ./tool\n)\n")
	fixtureFile(t, dir, "app/go.mod", appModule("v1.0.0", "../dep"))
	fixtureFile(t, dir, "app/app.go", "package app\nimport _ \""+testModule+"\"\n")
	fixtureFile(t, dir, "tool/go.mod", "module example.org/tool\n\ngo 1.23\n")
	fixtureFile(t, dir, "tool/tool.go", "package tool\n")
	fixtureFile(t, dir, "dep/extra/pkg.go", "package extra\n")
	base := snapshotBase(t, dir)
	fixtureFile(t, dir, "tool/tool.go", "package tool\nimport _ \""+testModule+"/extra\"\n")
	fromMember := snapshotReport(t, filepath.Join(dir, "app"), base)
	if !strings.Contains(fromMember, "A  vendor/"+testModule+"/extra/pkg.go") {
		t.Fatalf("workspace review from sibling module:\n%s", fromMember)
	}
	if fromRoot := snapshotReport(t, dir, base); fromRoot != fromMember {
		t.Fatalf("workspace root and member produced different reports:\n%s\n%s", fromRoot, fromMember)
	}
}

func TestGeneratedReviewRequiresDeclaredDependency(t *testing.T) {
	dir := snapshotRepo(t)
	// Tidy could resolve the newly imported module through the replacement.
	mod := "module example.org/app\n\ngo 1.23\n\nreplace " + testModule + " => ./dep\n"
	fixtureFile(t, dir, "go.mod", mod)
	fixtureFile(t, dir, "app.go", "package app\n")
	base := snapshotBase(t, dir)
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	before := fixtureGit(t, dir, "status", "--porcelain", "-uall")
	err := run([]string{"-print", "-base", base, dir}, false, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), testModule) {
		t.Fatalf("missing dependency diagnostic: %v", err)
	}
	if after := fixtureGit(t, dir, "status", "--porcelain", "-uall"); after != before {
		t.Fatalf("checkout changed on generation error:\n%s\n%s", before, after)
	}
}

func TestSnapshotCleanupInsideRepository(t *testing.T) {
	dir := snapshotRepo(t)
	fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
	fixtureFile(t, dir, "tmp/app.go", "package app\n")
	base := snapshotBase(t, dir)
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
	fixtureFile(t, dir, "tmp/app.go", "package app\nimport _ \""+testModule+"\"\n")
	if out := snapshotReport(t, dir, base); !strings.Contains(out, "A  vendor/"+testModule+"/dep.go") {
		t.Fatalf("working package under TMPDIR missing from review:\n%s", out)
	}
	checkCleanup()
	fixtureFile(t, dir, "tmp/app.go", "package app\nimport _ \"example.org/missing\"\n")
	if err := run([]string{"-print", "-base", base, dir}, false, io.Discard, io.Discard); err == nil {
		t.Fatal("expected a missing dependency error")
	}
	checkCleanup()
}

func TestSnapshotCheckoutLineEndings(t *testing.T) {
	dir := snapshotRepo(t)
	fixtureGit(t, dir, "config", "core.autocrlf", "true")
	fixtureFile(t, dir, "go.mod", appModule("v1.0.0", "./dep"))
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	base := snapshotBase(t, dir)
	// Force a checkout so the local replacement has CRLF on disk and LF in Git.
	const path = "dep/dep.go"
	if err := os.Remove(filepath.Join(dir, path)); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "checkout-index", "--", path)
	if b, err := os.ReadFile(filepath.Join(dir, path)); err != nil || !strings.Contains(string(b), "\r\n") {
		t.Fatalf("expected checked-out CRLF: %q, %v", b, err)
	}
	if out := snapshotReport(t, dir, base); !strings.Contains(out, "No dependency changes for "+testModule) {
		t.Fatalf("unexpected line-ending changes:\n%s", out)
	}
}

func TestGeneratedReplacementOutsideRepository(t *testing.T) {
	dir := snapshotRepo(t)
	outside := t.TempDir()
	fixtureFile(t, outside, "go.mod", "module "+testModule+"\n\ngo 1.23\n")
	fixtureFile(t, outside, "dep.go", "package dep\n")
	fixtureFile(t, dir, "app.go", "package app\nimport _ \""+testModule+"\"\n")
	relative, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{relative, outside} {
		path = filepath.ToSlash(path)
		fixtureFile(t, dir, "go.mod", appModule("v1.0.0", path))
		err := run([]string{"-print", dir}, false, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "repository") || !strings.Contains(err.Error(), path) {
			t.Errorf("outside replacement %q: %v", path, err)
		}
	}
}
