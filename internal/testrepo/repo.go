// Package testrepo builds local Git and Go module fixtures for vendorseal tests.
package testrepo

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/tool"
)

const Module = "example.org/dep"

func New(t *testing.T) string {
	t.Helper()
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	dir := t.TempDir()
	Git(t, dir, "init", "-q")
	Write(t, dir, "dep/go.mod", "module "+Module+"\n\ngo 1.23\n")
	Write(t, dir, "dep/dep.go", "package dep\nconst Version = 1\n")
	return dir
}

func GoMod(version, replacement string) string {
	return "module example.org/app\n\ngo 1.23\n\nrequire " + Module + " " + version + "\n\nreplace " + Module + " => " + strconv.Quote(replacement) + "\n"
}

// EnsureModule gives a vendor-only fixture a Go project marker.
func EnsureModule(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"go.mod", "go.work"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	Write(t, dir, "go.mod", "module example.org/app\n")
}

func Tree(t *testing.T, dir string) string {
	t.Helper()
	Git(t, dir, "add", ".")
	return Git(t, dir, "write-tree")
}

func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if args[0] == "init" {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("GIT_ATTR_NOSYSTEM", "1")
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	}
	cmd := tool.Command(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := tool.Output(cmd)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func Write(t *testing.T, dir, name, text string) {
	t.Helper()
	name = filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
}

const Patch = `--- a/source.go
+++ b/source.go
@@ -4,2 +14,5 @@
-old
+new
+more
+prelude
 context
+end
@@ -42 +60 @@
-old again
+new again
`
