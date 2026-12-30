// Package testrepo builds local Git and Go module fixtures for vendorseal tests.
package testrepo

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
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
	isInit := len(args) > 0 && args[0] == "init"
	if isInit && !mainInitialized.Load() {
		tb.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		tb.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		tb.Setenv("GIT_ATTR_NOSYSTEM", "1")
		ConfigDir(tb)
	}
	gitArgs := args
	if isInit {
		// GIT_CONFIG_NOSYSTEM=1 hides Git for Windows's etc/gitconfig, which
		// causes Windows git init to default core.symlinks to false and skip
		// probing real filesystem symlink support. Enable it during init so
		// Git probes whether symlinks actually work on this host.
		gitArgs = append([]string{"-c", "core.symlinks=true"}, args...)
	}
	cmd := tool.Command(tb.Context(), "git", gitArgs...)
	cmd.Dir = dir
	out, err := tool.Output(cmd)
	if err != nil {
		tb.Fatalf("git %v: %v", args, err)
	}
	if isInit {
		initTestRepoConfig(tb, initTargetDir(dir, args[1:]))
	}
	return strings.TrimSpace(string(out))
}

// initTargetDir returns the repository directory created by a git init call in dir.
func initTargetDir(dir string, args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return resolveInitDir(dir, args[i+1])
			}
			return dir
		}
		if initValueOption(arg) {
			i++ // skip the option's separate argument
			continue
		}
		if len(arg) > 1 && strings.HasPrefix(arg, "-") {
			continue
		}
		return resolveInitDir(dir, arg)
	}
	return dir
}

// initValueOption reports whether arg is a git init option (including unique
// long-option abbreviations) that consumes the next argument.
func initValueOption(arg string) bool {
	if arg == "-b" {
		return true
	}
	if !strings.HasPrefix(arg, "--") {
		// Combined short flags ending in 'b' (e.g. "-qb main") consume the next argument.
		return strings.HasPrefix(arg, "-") && len(arg) > 2 && arg[len(arg)-1] == 'b' &&
			strings.TrimLeft(arg[1:len(arg)-1], "q") == ""
	}
	if len(arg) <= 2 || strings.ContainsRune(arg, '=') {
		return false
	}
	var match string
	for _, opt := range []struct {
		name     string
		hasValue bool
	}{
		{"--bare", false},
		{"--initial-branch", true},
		{"--object-format", true},
		{"--quiet", false},
		{"--ref-format", true},
		{"--separate-git-dir", true},
		{"--shared", false},
		{"--template", true},
	} {
		if !strings.HasPrefix(opt.name, arg) {
			continue
		}
		if match != "" || !opt.hasValue {
			return false
		}
		match = opt.name
	}
	return match != ""
}

// resolveInitDir resolves a git init target directory relative to dir.
func resolveInitDir(dir, target string) string {
	if filepath.IsAbs(target) {
		return target
	}
	return filepath.Join(dir, target)
}

// initTestRepoConfig pins local repository settings so review subprocesses
// (which strip GIT_* env vars) do not inherit host core.autocrlf or disabled
// core.symlinks defaults from system/global Git config.
func initTestRepoConfig(tb testing.TB, repoDir string) {
	tb.Helper()
	set := func(key, value string) {
		tb.Helper()
		cmd := tool.Command(tb.Context(), "git", "config", key, value)
		cmd.Dir = repoDir
		if _, err := tool.Output(cmd); err != nil {
			tb.Fatalf("git config %s %s: %v", key, value, err)
		}
	}
	set("core.autocrlf", "false")
	check := tool.Command(tb.Context(), "git", "config", "--local", "--get", "core.symlinks")
	check.Dir = repoDir
	out, err := check.Output()
	if err != nil {
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exit.ExitCode() != 1 {
			tb.Fatalf("git config --local --get core.symlinks: %v", err)
		}
		set("core.symlinks", "true")
	} else if strings.TrimSpace(string(out)) == "" {
		set("core.symlinks", "true")
	}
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
