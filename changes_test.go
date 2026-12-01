package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if args[0] == "init" {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("GIT_ATTR_NOSYSTEM", "1")
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	}
	out, err := gitOutput(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func fixtureFile(t *testing.T, dir, name, text string) {
	t.Helper()
	name = filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestVendoredChanges(t *testing.T) {
	repo := t.TempDir()
	fixtureGit(t, repo, "init", "-q")
	dir := filepath.Join(repo, "app")
	const dep = "vendor/example.org/dep/"
	const oldManifest = "# example.org/dep v1.0.0\nexample.org/dep\n# example.org/dep/sub v1.0.0\nexample.org/dep/sub\n"
	const newManifest = "# example.org/dep v1.1.0 => ../fork\nexample.org/dep\n# example.org/dep => ../fork\n"
	fixtureFile(t, dir, "vendor/modules.txt", oldManifest)
	fixtureFile(t, dir, dep+"keep.go", "package keep\n")
	fixtureFile(t, dir, dep+"update.go", "old\n")
	fixtureFile(t, dir, dep+"sub/remove.go", "deleted\n")
	fixtureGit(t, dir, "add", "--", "vendor")
	base := fixtureGit(t, dir, "write-tree")

	fixtureFile(t, dir, ".gitignore", "vendor/\n")
	fixtureFile(t, dir, dep+"new.bin", "binary\x00data")
	fixtureFile(t, dir, dep+"update.go", "staged\n")
	fixtureGit(t, dir, "add", "-u")
	fixtureFile(t, dir, dep+"update.go", "working\n")
	if err := os.Remove(filepath.Join(dir, dep+"sub/remove.go")); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, "vendor/modules.txt", newManifest)

	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range r.Files {
		view, err := r.File(c)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, c.Module+" "+c.Status+" "+c.Path)
		var want, source string
		switch c.Path {
		case dep + "new.bin":
			want = "Binary file added (" + c.after.id + ")"
			if !view.Binary {
				t.Error("expected binary file view")
			}
		case dep + "update.go":
			want = "@@ -1 +1 @@\n-old\n+working\n"
			source = "working\n"
			if c.OldVersion != "v1.0.0" || c.NewVersion != "v1.1.0 => ../fork" {
				t.Errorf("versions %q → %q", c.OldVersion, c.NewVersion)
			}
		case dep + "sub/remove.go":
			want = "@@ -1 +0,0 @@\n-deleted\n"
			source = "deleted\n"
		case "vendor/modules.txt":
			want = "+# example.org/dep => ../fork"
			source = newManifest
		}
		if !strings.Contains(view.Patch, want) || view.Source != source {
			t.Errorf("view for %s: %+v", c.Path, view)
		}
	}
	want := []string{
		"example.org/dep A " + dep + "new.bin",
		"example.org/dep M " + dep + "update.go",
		"example.org/dep/sub D " + dep + "sub/remove.go",
		"vendor M vendor/modules.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes %q, want %q", got, want)
	}
}

func TestDependencyFileInventory(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const mod = "example.org/dep"
	const prefix = "vendor/" + mod + "/"
	const version = "v1.0.0 => ./local"
	fixtureFile(t, dir, "vendor/modules.txt", "# "+mod+" "+version+"\n"+mod+"\n# "+mod+" => ./local\n")
	fixtureFile(t, dir, prefix+"data.bin", "\x00byte")
	fixtureFile(t, dir, prefix+"keep.go", "package keep\n")
	fixtureFile(t, dir, prefix+"removed.go", "package removed\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	if err := os.Remove(filepath.Join(dir, prefix+"removed.go")); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, prefix+"added.go", "package added\n")

	r, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cli.Files, r.Files) || cli.allFiles != nil {
		t.Fatalf("changed files differ or CLI retained the full inventory")
	}
	var got []string
	for _, c := range r.allFiles {
		got = append(got, c.Module+" "+c.Status+" "+c.Path)
	}
	want := []string{
		mod + " A " + prefix + "added.go",
		mod + " = " + prefix + "data.bin",
		mod + " = " + prefix + "keep.go",
		mod + " D " + prefix + "removed.go",
		"vendor = vendor/modules.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inventory %q, want %q", got, want)
	}

	t.Setenv("PATH", t.TempDir())
	binary, err := r.File(r.allFiles[1])
	if err != nil || binary != (fileView{Binary: true}) {
		t.Errorf("unchanged binary: %+v, %v", binary, err)
	}
	keep := r.allFiles[2]
	if keep.OldVersion != version || keep.NewVersion != version {
		t.Errorf("unchanged module versions %q, %q", keep.OldVersion, keep.NewVersion)
	}
	view, err := r.File(keep)
	if err != nil || view != (fileView{Source: "package keep\n"}) {
		t.Errorf("unchanged Go source: %+v, %v", view, err)
	}
	fixtureFile(t, dir, keep.Path, "package changed\n")
	if _, err := r.File(keep); !errors.Is(err, errReviewChanged) {
		t.Errorf("opening changed source: %v", err)
	}
}

func TestCaseOnlyRename(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const old = "vendor/example/License"
	const current = "vendor/EXAMPLE/LICENSE"
	fixtureFile(t, dir, old, "license\x00contents")
	fixtureGit(t, dir, "add", "--", old)
	base := fixtureGit(t, dir, "write-tree")
	if err := os.Rename(filepath.Join(dir, "vendor/example"), filepath.Join(dir, "vendor/EXAMPLE")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "vendor/EXAMPLE/License"), filepath.Join(dir, current)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil || len(r.Files) != 2 {
		t.Fatalf("case-only rename: review %+v, err %v", r, err)
	}
	for _, c := range r.Files {
		patch, err := r.Patch(c)
		if err != nil {
			t.Fatal(err)
		}
		switch c.Path {
		case old:
			if !strings.Contains(patch, "Binary file deleted ("+c.before.id+")") {
				t.Fatal(patch)
			}
		case current:
			if !strings.Contains(patch, "Binary file added ("+c.after.id+")") {
				t.Fatal(patch)
			}
		default:
			t.Fatalf("unexpected path %q", c.Path)
		}
	}
	if err := os.Rename(filepath.Join(dir, current), filepath.Join(dir, "vendor/EXAMPLE/license")); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Files {
		if c.Path == current {
			if _, err := r.File(c); !errors.Is(err, errReviewChanged) {
				t.Fatalf("reopening renamed %q: %v", c.Path, err)
			}
		}
	}
}

func TestCheckoutLineEndings(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, "app")
	fixtureGit(t, repo, "init", "-q")
	fixtureGit(t, repo, "config", "core.autocrlf", "true")
	fixtureFile(t, repo, ".gitattributes", "*.txt text eol=crlf\n*.raw -text\n*.filtered filter=vendorseal-test\n")
	const prefix = "vendor/example/"
	for _, file := range []string{"auto.go", "forced.txt", "bytes.raw", "code.filtered", "opaque"} {
		fixtureFile(t, dir, prefix+file, "one\ntwo\n")
	}
	fixtureGit(t, dir, "add", "--", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureGit(t, dir, "config", "filter.vendorseal-test.required", "true")
	fixtureGit(t, dir, "config", "filter.vendorseal-test.clean", "false")
	if err := os.Remove(filepath.Join(dir, prefix+"auto.go")); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "checkout-index", "--", prefix+"auto.go")
	fixtureFile(t, dir, prefix+"forced.txt", "one\r\nedit\r\n")
	fixtureFile(t, dir, prefix+"bytes.raw", "one\r\ntwo\r\n")
	fixtureFile(t, dir, prefix+"opaque", "\x01\x02\x03\r\n")
	fixtureFile(t, dir, prefix+"code.filtered", "changed filter output\r\n")
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Files) != 4 {
		t.Fatalf("unexpected changes: %+v", r.Files)
	}
	for _, c := range r.Files {
		f, err := r.File(c)
		if err != nil {
			t.Fatal(err)
		}
		switch c.Path {
		case prefix + "forced.txt":
			if !strings.Contains(f.Patch, " one\n-two\n+edit\n") || f.Source != "one\nedit\n" {
				t.Fatal(f.Patch)
			}
			fixtureFile(t, dir, c.Path, f.Source)
			if _, err := r.File(c); !errors.Is(err, errReviewChanged) {
				t.Fatalf("working byte change: got %v", err)
			}
		case prefix + "bytes.raw":
			if !strings.Contains(f.Source, "\r\n") {
				t.Fatalf("-text file lost its CRLF: %q", f.Source)
			}
		case prefix + "opaque":
			if f.Source != "\x01\x02\x03\r\n" {
				t.Fatalf("opaque working bytes: %q", f.Source)
			}
		case prefix + "code.filtered":
			if f.Source != "changed filter output\n" {
				t.Fatalf("filtered working bytes: %q", f.Source)
			}
		default:
			t.Fatalf("unexpected change %s", c.Path)
		}
	}
	fixtureGit(t, dir, "config", "core.autocrlf", "false")
	fixtureFile(t, dir, prefix+"forced.txt", "one\r\ntwo\r\n")
	r, err = loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Files) != 4 || r.Files[0].Path != prefix+"auto.go" {
		t.Fatalf("with autocrlf disabled, only explicit text attributes should normalize CRLF: %+v", r.Files)
	}
	for _, c := range r.Files {
		if c.Path == prefix+"forced.txt" {
			t.Fatal("text eol=crlf produced a change with autocrlf disabled")
		}
	}
}

func TestCheckoutTextBytes(t *testing.T) {
	for _, autocrlf := range []string{"true", "input"} {
		t.Run(autocrlf, func(t *testing.T) {
			dir := t.TempDir()
			fixtureGit(t, dir, "init", "-q")
			fixtureGit(t, dir, "config", "core.autocrlf", autocrlf)
			files := map[string]string{
				"vendor/AUTHORS":  "Andr\xe9\n",
				"vendor/LICENSE":  "first page\f\nsecond page\n",
				"vendor/controls": "\x1b\b\t\n\x1a",
			}
			for name, lf := range files {
				fixtureFile(t, dir, name, lf)
			}
			fixtureGit(t, dir, "add", "vendor")
			base := fixtureGit(t, dir, "write-tree")
			for name, lf := range files {
				fixtureFile(t, dir, name, strings.ReplaceAll(lf, "\n", "\r\n"))
			}
			fixtureGit(t, dir, "diff", "--quiet", "--", "vendor")
			r, err := loadReview(dir, base)
			if err != nil || len(r.Files) != 0 {
				t.Fatalf("Git-clean CRLF checkout: %+v, %v", r, err)
			}
			fixtureFile(t, dir, "vendor/AUTHORS", "caf\xe9\r\n")
			r, err = loadReview(dir, base)
			if err != nil || len(r.Files) != 1 {
				t.Fatalf("edited Latin-1 file: %+v, %v", r, err)
			}
			f, err := r.File(r.Files[0])
			if err != nil || f.Source != "caf\xe9\n" {
				t.Fatalf("edited source = %q, %v", f.Source, err)
			}
		})
	}
}

func TestCheckoutPreservesRawEndings(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureGit(t, dir, "config", "core.autocrlf", "false")
	fixtureFile(t, dir, "vendor/stored", "original\r\n")
	fixtureFile(t, dir, "vendor/mixed", "one\ntwo\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureGit(t, dir, "config", "core.autocrlf", "true")
	working := map[string]string{
		"vendor/stored":    "edited\r\n",
		"vendor/mixed":     "one\r\ntwo\n",
		"vendor/untracked": "new\r\n",
	}
	for name, s := range working {
		fixtureFile(t, dir, name, s)
	}
	r, err := loadReview(dir, base)
	if err != nil || len(r.Files) != len(working) {
		t.Fatalf("review of raw endings: %+v, %v", r, err)
	}
	for _, c := range r.Files {
		f, err := r.File(c)
		if err != nil || f.Source != working[c.Path] {
			t.Errorf("%s source %q, want %q, err %v", c.Path, f.Source, working[c.Path], err)
		}
	}
}

func TestCheckoutModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creates an executable and a symbolic link")
	}
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/tool", "run")
	fixtureGit(t, dir, "config", "core.filemode", "false")
	fixtureGit(t, dir, "config", "core.symlinks", "true")
	link := filepath.Join(dir, "vendor/link")
	if err := os.Symlink("tool", link); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", "--", "vendor")
	fixtureGit(t, dir, "update-index", "--chmod=+x", "--", "vendor/tool")
	base := fixtureGit(t, dir, "write-tree")
	fixtureGit(t, dir, "config", "core.symlinks", "false")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, "vendor/link", "tool")
	r, err := loadReview(dir, base)
	if err != nil || len(r.Files) != 0 {
		t.Fatalf("plain checkout: review %+v, err %v", r, err)
	}
	fixtureGit(t, dir, "update-index", "--chmod=-x", "--", "vendor/tool")
	fixtureFile(t, dir, "vendor/link", "other")
	r, err = loadReview(dir, base)
	if err != nil || len(r.Files) != 2 {
		t.Fatalf("updated checkout: review %+v, err %v", r, err)
	}
	for _, c := range r.Files {
		f, err := r.File(c)
		if err != nil {
			t.Fatal(err)
		}
		if c.Path == "vendor/link" && (c.after.mode != "120000" || f.Source != "other") {
			t.Fatalf("changed link: %+v", f)
		}
		if c.Path == "vendor/tool" && !strings.Contains(f.Patch, "old mode 100755\nnew mode 100644") {
			t.Fatal(f.Patch)
		}
	}
}

func TestFileViewForBinaryModeChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix executable permissions")
	}
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const file = "vendor/example.org/tool/program"
	fixtureFile(t, dir, file, "data\x00blob")
	fixtureGit(t, dir, "add", "--", file)
	base := fixtureGit(t, dir, "write-tree")
	if err := os.Chmod(filepath.Join(dir, file), 0755); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil || len(r.Files) != 1 {
		t.Fatalf("review = %+v, err = %v", r, err)
	}
	view, err := r.File(r.Files[0])
	if err != nil || !view.Binary || view.Source != "" || !strings.Contains(view.Patch, "new mode 100755") {
		t.Errorf("mode-only file view = %+v, err = %v", view, err)
	}
}

func TestFilePatchIgnoresGitPreferences(t *testing.T) {
	const old = "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n"
	const current = "1\ntwo\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\nthirteen\n14\n"
	const want = "--- a/vendor/values\n+++ b/vendor/values\n" +
		"@@ -1,5 +1,5 @@\n 1\n-2\n+two\n 3\n 4\n 5\n" +
		"@@ -10,5 +10,5 @@\n 10\n 11\n 12\n-13\n+thirteen\n 14\n"
	c := change{Path: "vendor/values", before: blob{"100644", "old"}, after: blob{"100644", "new"}}
	for _, config := range []string{
		"",
		"[diff]\ninterHunkContext = 20\nalgorithm = histogram\nindentHeuristic = false\n",
		"[core]\nbigFileThreshold = 1\n",
	} {
		dir := t.TempDir()
		fixtureFile(t, dir, "gitconfig", config)
		t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
		got, err := filePatch(c, []byte(old), []byte(current))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("diff with Git config %q:\n%s\nwant:\n%s", config, got, want)
		}
	}
}

func TestCachedFileViews(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const changed, deleted = "vendor/x.go", "vendor/sub/y.go"
	fixtureFile(t, dir, changed, "original\n")
	fixtureFile(t, dir, deleted, "removed\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, changed, "working\n")
	if err := os.Remove(filepath.Join(dir, deleted)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Files) != 2 {
		t.Fatalf("got %d changed files, want 2", len(r.Files))
	}
	r.views = make(map[change]fileView)
	for _, c := range r.Files {
		view, err := r.File(c)
		if err != nil || view.PatchID != patchID(view.Patch) {
			t.Fatalf("opening %s: %+v, %v", c.Path, view, err)
		}
	}

	t.Setenv("PATH", t.TempDir())
	for _, c := range r.Files {
		view, err := r.File(c)
		if err != nil || view != r.views[c] {
			t.Fatalf("reopening %s without Git: %+v, %v", c.Path, view, err)
		}
	}
	fixtureFile(t, dir, changed, "altered\n") // same length as the cached source
	fixtureFile(t, dir, deleted, "removed\n")
	for _, c := range r.Files {
		if _, err := r.Patch(c); !errors.Is(err, errReviewChanged) {
			t.Errorf("opening stale file %s: %v", c.Path, err)
		}
	}
}

func TestUnbornAndAbsentVendor(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	if _, err := loadReview(dir, ""); !errors.Is(err, errNoVendor) {
		t.Fatalf("missing vendor: %v", err)
	}
	fixtureFile(t, dir, "vendor/unmapped/added.go", "package dep")
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Files) != 1 || r.Files[0].Status != "A" || r.Files[0].Module != "vendor" {
		t.Fatalf("changes: %+v", r.Files)
	}
	patch, err := r.Patch(r.Files[0])
	if err != nil || !strings.Contains(patch, "--- /dev/null\n+++ b/vendor/unmapped/added.go\n@@ -0,0 +1 @@\n+package dep\n\\ No newline at end of file") {
		t.Errorf("patch %q, err %v", patch, err)
	}
	fixtureFile(t, dir, "vendor/unmapped/added.go", "changed")
	if _, err := r.Patch(r.Files[0]); err == nil {
		t.Error("expected change since discovery to invalidate the selection")
	}
	if _, err := loadReview(dir, "--all"); err == nil {
		t.Error("invalid explicit base accepted")
	}
}

func TestVendorSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra privileges")
	}
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "outside", "unrelated contents")
	if err := os.Mkdir(filepath.Join(dir, "vendor"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(dir, "vendor", "link")); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Files) != 1 {
		t.Fatalf("changes: %+v", r.Files)
	}
	patch, err := r.Patch(r.Files[0])
	if err != nil || !strings.Contains(patch, "+../outside\n") || strings.Contains(patch, "unrelated") {
		t.Errorf("symlink patch %q, err %v", patch, err)
	}
}
