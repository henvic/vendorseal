// Package testrepo builds local Git and Go module fixtures for vendorseal tests.
package testrepo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/henvic/vendorseal/internal/tool"
)

// Module is the Go module path of the sample dependency fixture created by New.
const Module = "example.org/dep"

// mainInitialized reports whether Main has configured process-wide Git and Go isolation.
var mainInitialized atomic.Bool

// Main configures process-wide Git and Go test environment isolation once
// before running tests, allowing tests that use New and Git to call t.Parallel.
func Main(m *testing.M) int {
	if os.Getenv("VENDORSEAL_TESTREPO_MAIN") != "" {
		mainInitialized.Store(true)
		defer mainInitialized.Store(false)
		return m.Run()
	}
	home, err := os.MkdirTemp("", "vendorseal-test-home-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)
	_ = os.Setenv("VENDORSEAL_TESTREPO_MAIN", home)

	var configDir string
	switch runtime.GOOS {
	case "darwin":
		_ = os.Setenv("HOME", home)
		_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		_ = os.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
		configDir = filepath.Join(home, "Library", "Application Support")
		_ = os.MkdirAll(configDir, 0700)
		_ = os.MkdirAll(filepath.Join(home, "Library", "Caches"), 0700)
	case "windows":
		_ = os.Setenv("AppData", home)
		localAppData := filepath.Join(home, "LocalAppData")
		_ = os.MkdirAll(localAppData, 0700)
		_ = os.Setenv("LocalAppData", localAppData)
		_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		configDir = home
	default:
		_ = os.Setenv("HOME", home)
		_ = os.Setenv("XDG_CONFIG_HOME", home)
		_ = os.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
		configDir = home
	}
	writeTelemetryOff(configDir)

	_ = os.Setenv("GOENV", "off")
	_ = os.Setenv("GOFLAGS", "")
	_ = os.Setenv("GOWORK", "")
	_ = os.Setenv("GOPROXY", "off")
	_ = os.Setenv("GOTOOLCHAIN", "local")
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	_ = os.Setenv("GIT_ATTR_NOSYSTEM", "1")

	mainInitialized.Store(true)
	defer mainInitialized.Store(false)
	return m.Run()
}

// writeTelemetryOff disables Go telemetry under configDir so test subprocesses
// do not write telemetry files into temporary directories.
func writeTelemetryOff(configDir string) {
	telemetryDir := filepath.Join(configDir, "go", "telemetry")
	if err := os.MkdirAll(telemetryDir, 0700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(telemetryDir, "mode"), []byte("off\n"), 0600)
}

// New initializes a temporary Git repository with a sample local dependency module.
func New(tb testing.TB) string {
	tb.Helper()
	if !mainInitialized.Load() {
		tb.Setenv("GOENV", "off")
		tb.Setenv("GOFLAGS", "")
		tb.Setenv("GOWORK", "")
		tb.Setenv("GOPROXY", "off")
		tb.Setenv("GOTOOLCHAIN", "local")
	}
	dir := tb.TempDir()
	Git(tb, dir, "init", "-q")
	Write(tb, dir, "dep/go.mod", "module "+Module+"\n\ngo 1.23\n")
	Write(tb, dir, "dep/dep.go", "package dep\nconst Version = 1\n")
	return dir
}

// GoMod returns a go.mod requiring Module with a local replace directive.
func GoMod(version, replacement string) string {
	return "module example.org/app\n\ngo 1.23\n\nrequire " + Module + " " + version + "\n\nreplace " + Module + " => " + strconv.Quote(replacement) + "\n"
}

// EnsureModule gives a vendor-only fixture a Go project marker.
func EnsureModule(tb testing.TB, dir string) {
	tb.Helper()
	for _, name := range []string{"go.mod", "go.work"} {
		_, err := os.Stat(filepath.Join(dir, name))
		if err == nil {
			return
		}
		if !errors.Is(err, fs.ErrNotExist) {
			tb.Fatal(err)
		}
	}
	Write(tb, dir, "go.mod", "module example.org/app\n")
}

// Tree stages all files in dir and returns the resulting Git tree hash.
func Tree(tb testing.TB, dir string) string {
	tb.Helper()
	Git(tb, dir, "add", ".")
	return Git(tb, dir, "write-tree")
}

// Git runs a git subcommand inside dir and returns its trimmed output.
func Git(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	if args[0] == "init" && !mainInitialized.Load() {
		tb.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		tb.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		tb.Setenv("GIT_ATTR_NOSYSTEM", "1")
		ConfigDir(tb)
	}
	cmd := tool.Command(tb.Context(), "git", args...)
	cmd.Dir = dir
	out, err := tool.Output(cmd)
	if err != nil {
		tb.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// configDirs maps each testing.TB to its isolated configuration directory.
var configDirs sync.Map // testing.TB -> string

// ConfigDir directs os.UserConfigDir (and XDG_CONFIG_HOME) to an isolated
// directory for tb, reusing the same directory if called again for tb.
func ConfigDir(tb testing.TB) string {
	tb.Helper()
	if dir, ok := configDirs.Load(tb); ok {
		return dir.(string)
	}
	home := tb.TempDir()
	var dir string
	switch runtime.GOOS {
	case "darwin":
		tb.Setenv("HOME", home)
		tb.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		dir = filepath.Join(home, "Library", "Application Support")
		if err := os.MkdirAll(dir, 0700); err != nil {
			tb.Fatal(err)
		}
	case "windows":
		tb.Setenv("AppData", home)
		tb.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		dir = home
	default:
		tb.Setenv("XDG_CONFIG_HOME", home)
		dir = home
	}
	// Prevent Go subprocesses in tests from writing telemetry into the temp dir.
	writeTelemetryOff(dir)
	configDirs.Store(tb, dir)
	tb.Cleanup(func() { configDirs.Delete(tb) })
	return dir
}

// ToolchainEnv returns the host toolchain and dynamic-loader environment
// entries needed by isolated git diff --no-index subprocesses.
func ToolchainEnv() []string {
	var env []string
	for _, key := range []string{"DEVELOPER_DIR", "LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH", "DYLD_FALLBACK_LIBRARY_PATH"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// Write creates or overwrites a slash-separated relative file inside dir.
func Write(tb testing.TB, dir, name, text string) {
	tb.Helper()
	name = filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0644); err != nil {
		tb.Fatal(err)
	}
}

// Patch is a sample two-hunk unified diff for source.go shared by diff, note, and AI review tests.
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
