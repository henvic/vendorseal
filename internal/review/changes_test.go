package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestComparisonID(t *testing.T) {
	t.Parallel()
	change := Change{Path: "vendor/dep/file", before: blob{"100644", "a"}, after: blob{"100755", "b"}}
	want := change.ComparisonID()
	for _, edit := range []func(*Change){
		func(c *Change) { c.Path += "2" },
		func(c *Change) { c.before.id = "b" },
		func(c *Change) { c.after.id = "a" },
		func(c *Change) { c.before.mode = "100755" },
		func(c *Change) { c.after.mode = "100644" },
		func(c *Change) { c.before = blob{} },
		func(c *Change) { c.after = blob{} },
	} {
		c := change
		edit(&c)
		if c.ComparisonID() == want {
			t.Errorf("same comparison ID after changing %+v to %+v", change, c)
		}
	}
	change.OldVersion = "v1.0.0"
	change.NewVersion = "v2.0.0"
	change.disk = blob{"100644", "raw-checkout-id"}
	if change.ComparisonID() != want {
		t.Fatal("metadata outside the compared content changed its ID")
	}
}

func TestModuleVersionsWithUnusedReplacement(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.2.0", "./dep")+
		"replace "+testrepo.Module+" v1.0.0 => ./old\n")
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	if _, err := snapshotGo(t.Context(), tool.SearchPath(dir, os.Getenv("PATH")), dir, "off", "mod", "vendor"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "vendor", "modules.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), testrepo.Module+" v1.0.0 => ./old") ||
		ModuleVersions(data)[testrepo.Module] != "v1.2.0 => ./dep" {
		t.Fatalf("selected version %q from manifest:\n%s", ModuleVersions(data)[testrepo.Module], data)
	}
}

func TestModuleVersionsInWorkspace(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse (\n ./a\n ./b\n)\nreplace example.org/dep => ./dep\n")
	testrepo.Write(t, dir, "a/go.mod", "module example.org/a\ngo 1.23\nrequire example.org/dep v1.0.0\n")
	testrepo.Write(t, dir, "b/go.mod", "module example.org/b\ngo 1.23\nrequire example.org/dep v1.2.0\n")
	testrepo.Write(t, dir, "a/app.go", "package a\nimport _ \"example.org/dep/sub\"\n")
	testrepo.Write(t, dir, "dep/sub/sub.go", "package sub\n")

	if _, err := snapshotGo(t.Context(), tool.SearchPath(dir, os.Getenv("PATH")), dir, filepath.Join(dir, "go.work"), "work", "vendor"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "vendor", "modules.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ModuleVersions(data)[testrepo.Module]; got != "v1.2.0 => ./dep" {
		t.Fatalf("selected version %q from manifest:\n%s", got, data)
	}
}

func fixtureGitTool() gitTool {
	env := testEnv()
	return gitTool{binary: "git", path: env.Path, cfg: env}
}

func TestGitReviewEnvironment(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/pkg/data", "content")
	testrepo.Git(t, dir, "add", "vendor")
	tree := testrepo.Git(t, dir, "write-tree")

	t.Setenv("GIT_DIR", filepath.Join(dir, "other"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, "other-index"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "review.fixture")
	t.Setenv("GIT_CONFIG_VALUE_0", "ignored")
	env := testEnv()
	env.GitExecPath = dir
	git, _, _, err := repoLocation(t.Context(), dir, env)
	if err != nil {
		t.Fatal(err)
	}
	cmd := git.command(t.Context(), dir, "ls-files", "--", "vendor")
	for _, entry := range []string{"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL="} {
		if !slices.Contains(cmd.Environ(), entry) {
			t.Errorf("missing environment setting %q", entry)
		}
	}
	for _, entry := range cmd.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_INDEX_FILE", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_EXEC_PATH":
			t.Errorf("inherited %s", key)
		}
	}
	if data, err := cmd.Output(); err != nil || string(data) != "vendor/pkg/data\n" {
		t.Fatalf("read working index = %q, %v", data, err)
	}
	for key, want := range map[string]string{"core.fsmonitor": "false", "core.hooksPath": os.DevNull, "protocol.allow": "never"} {
		got, err := git.output(t.Context(), dir, "config", "--get", key)
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%s = %q, %v, want %q", key, got, err, want)
		}
	}
	stage, db := t.TempDir(), filepath.Join(t.TempDir(), "git")
	if err := git.checkoutTree(t.Context(), dir, stage, db, tree, ".", false); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(stage, "vendor/pkg/data")); err != nil || string(data) != "content" {
		t.Fatalf("local checkout = %q, %v", data, err)
	}
}

func TestVendoredChanges(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	testrepo.Git(t, repo, "init", "-q")
	dir := filepath.Join(repo, "app")
	const dep = "vendor/example.org/dep/"
	const oldManifest = "# example.org/dep v1.0.0\nexample.org/dep\n# example.org/dep/sub v1.0.0\nexample.org/dep/sub\n"
	const newManifest = "# example.org/dep v1.1.0 => ../fork\nexample.org/dep\n# example.org/dep => ../fork\n"
	testrepo.Write(t, dir, "vendor/modules.txt", oldManifest)
	testrepo.Write(t, dir, dep+"keep.go", "package keep\n")
	testrepo.Write(t, dir, dep+"update.go", "old\n")
	testrepo.Write(t, dir, dep+"sub/remove.go", "deleted\n")
	testrepo.Git(t, dir, "add", "--", "vendor")
	base := testrepo.Git(t, dir, "write-tree")

	testrepo.Write(t, dir, ".gitignore", "vendor/\n")
	testrepo.Write(t, dir, dep+"new.bin", "binary\x00data")
	testrepo.Write(t, dir, dep+"update.go", "staged\n")
	testrepo.Git(t, dir, "add", "-u")
	testrepo.Write(t, dir, dep+"update.go", "working\n")
	if err := os.Remove(filepath.Join(dir, dep+"sub/remove.go")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, "vendor/modules.txt", newManifest)

	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range r.Changes {
		view, err := r.CachedFile(t.Context(), c)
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
	if !slices.Equal(got, want) {
		t.Errorf("changes %q, want %q", got, want)
	}
	counts, err := r.CountLines(t.Context(), r.Changes)
	wantCounts := []LineCounts{{}, {Added: 1, Deleted: 1}, {Deleted: 1}, {Added: 2, Deleted: 3}}
	if err != nil || !slices.Equal(counts, wantCounts) {
		t.Errorf("line counts %v, error %v, want %v", counts, err, wantCounts)
	}
}

func TestDependencyFileInventory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const mod = "example.org/dep"
	const prefix = "vendor/" + mod + "/"
	const version = "v1.0.0 => ./local"
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+mod+" "+version+"\n"+mod+"\n# "+mod+" => ./local\n")
	testrepo.Write(t, dir, prefix+"data.bin", "\x00byte")
	testrepo.Write(t, dir, prefix+"keep.go", "package keep\n")
	testrepo.Write(t, dir, prefix+"removed.go", "package removed\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	if err := os.Remove(filepath.Join(dir, prefix+"removed.go")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, prefix+"added.go", "package added\n")

	r, err := loadReviewFiles(t.Context(), dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cli.Changes, r.Changes) || cli.Inventory != nil {
		t.Fatalf("changed files differ or CLI retained the full inventory")
	}
	var got []string
	for _, c := range r.Inventory {
		got = append(got, c.Module+" "+c.Status+" "+c.Path)
	}
	want := []string{
		mod + " A " + prefix + "added.go",
		mod + " = " + prefix + "data.bin",
		mod + " = " + prefix + "keep.go",
		mod + " D " + prefix + "removed.go",
		"vendor = vendor/modules.txt",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("inventory %q, want %q", got, want)
	}

	r.git.binary = filepath.Join(t.TempDir(), "missing-git")
	binary, err := r.CachedFile(t.Context(), r.Inventory[1])
	if err != nil || binary != (View{Binary: true}) {
		t.Errorf("unchanged binary: %+v, %v", binary, err)
	}
	keep := r.Inventory[2]
	if keep.OldVersion != version || keep.NewVersion != version {
		t.Errorf("unchanged module versions %q, %q", keep.OldVersion, keep.NewVersion)
	}
	view, err := r.CachedFile(t.Context(), keep)
	if err != nil || view != (View{Source: "package keep\n", SourceID: PatchID("package keep\n")}) {
		t.Errorf("unchanged Go source: %+v, %v", view, err)
	}
	testrepo.Write(t, dir, keep.Path, "package changed\n")
	if _, err := r.CachedFile(t.Context(), keep); !errors.Is(err, ErrChanged) {
		t.Errorf("opening changed source: %v", err)
	}
}

func TestCaseOnlyRename(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const old = "vendor/example/License"
	const current = "vendor/EXAMPLE/LICENSE"
	testrepo.Write(t, dir, old, "license\x00contents")
	testrepo.Git(t, dir, "add", "--", old)
	base := testrepo.Git(t, dir, "write-tree")
	if err := os.Rename(filepath.Join(dir, "vendor/example"), filepath.Join(dir, "vendor/EXAMPLE")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "vendor/EXAMPLE/License"), filepath.Join(dir, current)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil || len(r.Changes) != 2 {
		t.Fatalf("case-only rename: review %+v, err %v", r, err)
	}
	for _, c := range r.Changes {
		patch, err := r.Patch(t.Context(), c)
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
	for _, c := range r.Changes {
		if c.Path == current {
			if _, err := r.CachedFile(t.Context(), c); !errors.Is(err, ErrChanged) {
				t.Fatalf("reopening renamed %q: %v", c.Path, err)
			}
		}
	}
}

func TestCheckoutLineEndings(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	dir := filepath.Join(repo, "app")
	testrepo.Git(t, repo, "init", "-q")
	testrepo.Git(t, repo, "config", "core.autocrlf", "true")
	testrepo.Write(t, repo, ".gitattributes", "*.txt text eol=crlf\n*.raw -text\n*.filtered filter=vendorseal-test\n")
	const prefix = "vendor/example/"
	for _, file := range []string{"auto.go", "forced.txt", "bytes.raw", "code.filtered", "opaque"} {
		testrepo.Write(t, dir, prefix+file, "one\ntwo\n")
	}
	testrepo.Git(t, dir, "add", "--", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Git(t, dir, "config", "filter.vendorseal-test.required", "true")
	testrepo.Git(t, dir, "config", "filter.vendorseal-test.clean", "false")
	if err := os.Remove(filepath.Join(dir, prefix+"auto.go")); err != nil {
		t.Fatal(err)
	}
	testrepo.Git(t, dir, "checkout-index", "--", prefix+"auto.go")
	testrepo.Write(t, dir, prefix+"forced.txt", "one\r\nedit\r\n")
	testrepo.Write(t, dir, prefix+"bytes.raw", "one\r\ntwo\r\n")
	testrepo.Write(t, dir, prefix+"opaque", "\x01\x02\x03\r\n")
	testrepo.Write(t, dir, prefix+"code.filtered", "changed filter output\r\n")
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Changes) != 4 {
		t.Fatalf("unexpected changes: %+v", r.Changes)
	}
	for _, c := range r.Changes {
		f, err := r.CachedFile(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		switch c.Path {
		case prefix + "forced.txt":
			if !strings.Contains(f.Patch, " one\n-two\n+edit\n") || f.Source != "one\nedit\n" {
				t.Fatal(f.Patch)
			}
			testrepo.Write(t, dir, c.Path, f.Source)
			if _, err := r.CachedFile(t.Context(), c); !errors.Is(err, ErrChanged) {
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
	testrepo.Git(t, dir, "config", "core.autocrlf", "false")
	testrepo.Write(t, dir, prefix+"forced.txt", "one\r\ntwo\r\n")
	r, err = loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Changes) != 4 || r.Changes[0].Path != prefix+"auto.go" {
		t.Fatalf("with autocrlf disabled, only explicit text attributes should normalize CRLF: %+v", r.Changes)
	}
	for _, c := range r.Changes {
		if c.Path == prefix+"forced.txt" {
			t.Fatal("text eol=crlf produced a change with autocrlf disabled")
		}
	}
}

func TestCheckoutTextBytes(t *testing.T) {
	t.Parallel()
	for _, autocrlf := range []string{"true", "input"} {
		t.Run(autocrlf, func(t *testing.T) {
			dir := t.TempDir()
			testrepo.Git(t, dir, "init", "-q")
			testrepo.Git(t, dir, "config", "core.autocrlf", autocrlf)
			files := map[string]string{
				"vendor/AUTHORS":  "Andr\xe9\n",
				"vendor/LICENSE":  "first page\f\nsecond page\n",
				"vendor/controls": "\x1b\b\t\n\x1a",
			}
			for name, lf := range files {
				testrepo.Write(t, dir, name, lf)
			}
			testrepo.Git(t, dir, "add", "vendor")
			base := testrepo.Git(t, dir, "write-tree")
			for name, lf := range files {
				testrepo.Write(t, dir, name, strings.ReplaceAll(lf, "\n", "\r\n"))
			}
			testrepo.Git(t, dir, "diff", "--quiet", "--", "vendor")
			r, err := loadReview(dir, base)
			if err != nil || len(r.Changes) != 0 {
				t.Fatalf("Git-clean CRLF checkout: %+v, %v", r, err)
			}
			testrepo.Write(t, dir, "vendor/AUTHORS", "caf\xe9\r\n")
			r, err = loadReview(dir, base)
			if err != nil || len(r.Changes) != 1 {
				t.Fatalf("edited Latin-1 file: %+v, %v", r, err)
			}
			f, err := r.CachedFile(t.Context(), r.Changes[0])
			if err != nil || f.Source != "caf\xe9\n" {
				t.Fatalf("edited source = %q, %v", f.Source, err)
			}
		})
	}
}

func TestCheckoutPreservesRawEndings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Git(t, dir, "config", "core.autocrlf", "false")
	testrepo.Write(t, dir, "vendor/stored", "original\r\n")
	testrepo.Write(t, dir, "vendor/mixed", "one\ntwo\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Git(t, dir, "config", "core.autocrlf", "true")
	working := map[string]string{
		"vendor/stored":    "edited\r\n",
		"vendor/mixed":     "one\r\ntwo\n",
		"vendor/untracked": "new\r\n",
	}
	for name, s := range working {
		testrepo.Write(t, dir, name, s)
	}
	r, err := loadReview(dir, base)
	if err != nil || len(r.Changes) != len(working) {
		t.Fatalf("review of raw endings: %+v, %v", r, err)
	}
	for _, c := range r.Changes {
		f, err := r.CachedFile(t.Context(), c)
		if err != nil || f.Source != working[c.Path] {
			t.Errorf("%s source %q, want %q, err %v", c.Path, f.Source, working[c.Path], err)
		}
	}
}

func TestCheckoutModes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creates an executable and a symbolic link")
	}
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/tool", "run")
	testrepo.Git(t, dir, "config", "core.filemode", "false")
	testrepo.Git(t, dir, "config", "core.symlinks", "true")
	link := filepath.Join(dir, "vendor/link")
	if err := os.Symlink("tool", link); err != nil {
		t.Fatal(err)
	}
	testrepo.Git(t, dir, "add", "--", "vendor")
	testrepo.Git(t, dir, "update-index", "--chmod=+x", "--", "vendor/tool")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Git(t, dir, "config", "core.symlinks", "false")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, "vendor/link", "tool")
	r, err := loadReview(dir, base)
	if err != nil || len(r.Changes) != 0 {
		t.Fatalf("plain checkout: review %+v, err %v", r, err)
	}
	testrepo.Git(t, dir, "update-index", "--chmod=-x", "--", "vendor/tool")
	testrepo.Write(t, dir, "vendor/link", "other")
	r, err = loadReview(dir, base)
	if err != nil || len(r.Changes) != 2 {
		t.Fatalf("updated checkout: review %+v, err %v", r, err)
	}
	for _, c := range r.Changes {
		f, err := r.CachedFile(t.Context(), c)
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
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix executable permissions")
	}
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const file = "vendor/example.org/tool/program"
	testrepo.Write(t, dir, file, "data\x00blob")
	testrepo.Git(t, dir, "add", "--", file)
	base := testrepo.Git(t, dir, "write-tree")
	if err := os.Chmod(filepath.Join(dir, file), 0755); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil || len(r.Changes) != 1 {
		t.Fatalf("review = %+v, err = %v", r, err)
	}
	view, err := r.CachedFile(t.Context(), r.Changes[0])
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
	c := Change{Path: "vendor/values", before: blob{"100644", "old"}, after: blob{"100644", "new"}}
	for _, config := range []string{
		"",
		"[diff]\ninterHunkContext = 20\nalgorithm = histogram\nindentHeuristic = false\n",
		"[core]\nbigFileThreshold = 1\n",
	} {
		dir := t.TempDir()
		testrepo.Write(t, dir, "gitconfig", config)
		t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
		got, err := fixtureGitTool().filePatch(t.Context(), c, []byte(old), []byte(current))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("diff with Git config %q:\n%s\nwant:\n%s", config, got, want)
		}
	}
}

func TestCachedFileViews(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const changed, deleted = "vendor/x.go", "vendor/sub/y.go"
	testrepo.Write(t, dir, changed, "original\n")
	testrepo.Write(t, dir, deleted, "removed\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, changed, "working\n")
	if err := os.Remove(filepath.Join(dir, deleted)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Changes) != 2 {
		t.Fatalf("got %d changed files, want 2", len(r.Changes))
	}
	for _, c := range r.Changes {
		if _, err := r.File(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.views.load(c); ok {
			t.Fatal("uncached read retained a file view")
		}
		view, err := r.CachedFile(t.Context(), c)
		if err != nil || view.PatchID != PatchID(view.Patch) {
			t.Fatalf("opening %s: %+v, %v", c.Path, view, err)
		}
	}

	r.git.binary = filepath.Join(t.TempDir(), "missing-git")
	for _, c := range r.Changes {
		view, err := r.CachedFile(t.Context(), c)
		cached, ok := r.views.load(c)
		if err != nil || !ok || view != cached {
			t.Fatalf("reopening %s without Git: %+v, %v", c.Path, view, err)
		}
	}
	testrepo.Write(t, dir, changed, "altered\n") // same length as the cached source
	testrepo.Write(t, dir, deleted, "removed\n")
	for _, c := range r.Changes {
		if _, err := r.Patch(t.Context(), c); !errors.Is(err, ErrChanged) {
			t.Errorf("opening stale file %s: %v", c.Path, err)
		}
	}
}

func TestUnbornAndAbsentVendor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	if _, err := loadReview(dir, ""); !errors.Is(err, errNoVendor) {
		t.Fatalf("missing vendor: %v", err)
	}
	testrepo.Write(t, dir, "vendor/unmapped/added.go", "package dep")
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Changes) != 1 || r.Changes[0].Status != "A" || r.Changes[0].Module != "vendor" {
		t.Fatalf("changes: %+v", r.Changes)
	}
	patch, err := r.Patch(t.Context(), r.Changes[0])
	if err != nil || !strings.Contains(patch, "--- /dev/null\n+++ b/vendor/unmapped/added.go\n@@ -0,0 +1 @@\n+package dep\n\\ No newline at end of file") {
		t.Errorf("patch %q, err %v", patch, err)
	}
	testrepo.Write(t, dir, "vendor/unmapped/added.go", "changed")
	if _, err := r.Patch(t.Context(), r.Changes[0]); err == nil {
		t.Error("expected change since discovery to invalidate the selection")
	}
	if _, err := loadReview(dir, "--all"); err == nil {
		t.Error("invalid explicit base accepted")
	}
}

func TestVendorSymlink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require extra privileges")
	}
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "outside", "unrelated contents")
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
	if len(r.Changes) != 1 {
		t.Fatalf("changes: %+v", r.Changes)
	}
	patch, err := r.Patch(t.Context(), r.Changes[0])
	if err != nil || !strings.Contains(patch, "+../outside\n") || strings.Contains(patch, "unrelated") {
		t.Errorf("symlink patch %q, err %v", patch, err)
	}
}

func loadReview(dir, base string) (*Session, error) {
	return loadReviewFiles(context.Background(), dir, base, false)
}

func loadReviewFiles(ctx context.Context, dir, base string, all bool) (*Session, error) {
	project, err := locateProject(ctx, dir, base, testEnv())
	if err != nil {
		return nil, err
	}
	return project.Open(ctx, all, nil)
}

func TestProjectStages(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	base := testrepo.Tree(t, dir)
	project, err := Locate(t.Context(), dir, Options{Base: base, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	var stages []Stage
	r, err := project.Open(t.Context(), true, func(stage Stage) { stages = append(stages, stage) })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !slices.Equal(stages, []Stage{PreparingBase, PreparingWorking, ComparingFiles}) {
		t.Fatalf("comparison stages: %v", stages)
	}
}
