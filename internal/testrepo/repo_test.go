package testrepo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(Main(m))
}

func TestInitTargetDir(t *testing.T) {
	t.Parallel()
	const base = "/work"
	abs := filepath.Join(t.TempDir(), "abs")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"quiet", []string{"-q"}, base},
		{"branch short", []string{"-b", "main"}, base},
		{"branch short and target", []string{"-b", "main", "sub"}, filepath.Join(base, "sub")},
		{"combined short flags", []string{"-qb", "main"}, base},
		{"combined short flags and target", []string{"-qb", "main", "sub"}, filepath.Join(base, "sub")},
		{"attached branch value", []string{"-bb", "sub"}, filepath.Join(base, "sub")},
		{"branch long", []string{"--initial-branch", "main"}, base},
		{"branch long abbreviated", []string{"--initial", "main", "other"}, filepath.Join(base, "other")},
		{"branch long equals", []string{"--initial-branch=main", "sub"}, filepath.Join(base, "sub")},
		{"object format", []string{"--object-format", "sha256", "sub"}, filepath.Join(base, "sub")},
		{"object format abbreviated", []string{"--obj", "sha256", "sub"}, filepath.Join(base, "sub")},
		{"ref format abbreviated", []string{"--ref", "files", "sub"}, filepath.Join(base, "sub")},
		{"template and separate git dir", []string{"--template", "/tpl", "--separate-git-dir", "/git"}, base},
		{"separate git dir abbreviated", []string{"--sep", "/git", "other"}, filepath.Join(base, "other")},
		{"template abbreviated", []string{"--temp", "/tpl", "other"}, filepath.Join(base, "other")},
		{"shared abbreviated", []string{"--sh", "other"}, filepath.Join(base, "other")},
		{"dash target", []string{"-q", "-"}, filepath.Join(base, "-")},
		{"double dash target", []string{"-q", "--", "-weird"}, filepath.Join(base, "-weird")},
		{"absolute target", []string{"-q", abs}, abs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := initTargetDir(base, tc.args); got != tc.want {
				t.Errorf("initTargetDir(%q, %v) = %q, want %q", base, tc.args, got, tc.want)
			}
		})
	}
}

func TestGitInitWithBranchFlag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	Git(t, dir, "init", "-b", "main")
	if got := Git(t, dir, "config", "--local", "--get", "core.autocrlf"); got != "false" {
		t.Fatalf("core.autocrlf = %q, want false", got)
	}
	if got := Git(t, dir, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Fatalf("HEAD = %q, want main", got)
	}

	// An abbreviated --initial option must configure "other", not a sibling "main" repo.
	parent := t.TempDir()
	existing := filepath.Join(parent, "main")
	if err := os.Mkdir(existing, 0700); err != nil {
		t.Fatal(err)
	}
	Git(t, existing, "init", "-q")
	Git(t, existing, "config", "core.autocrlf", "true")
	Git(t, parent, "init", "--initial", "main", "other")
	if got := Git(t, existing, "config", "--local", "--get", "core.autocrlf"); got != "true" {
		t.Fatalf("existing main repo core.autocrlf modified to %q", got)
	}
	other := filepath.Join(parent, "other")
	if got := Git(t, other, "config", "--local", "--get", "core.autocrlf"); got != "false" {
		t.Fatalf("other repo core.autocrlf = %q, want false", got)
	}
	if got := Git(t, other, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Fatalf("other repo HEAD = %q, want main", got)
	}

	// A standalone "-" argument is a directory name, not an option.
	Git(t, parent, "init", "-q", "-")
	dashRepo := filepath.Join(parent, "-")
	if got := Git(t, dashRepo, "config", "--local", "--get", "core.autocrlf"); got != "false" {
		t.Fatalf("dash repo core.autocrlf = %q, want false", got)
	}
}
