package review

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/tool"
)

func TestWholeFilePatchMatchesGit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, data, mode string
		binary           bool
	}{
		{"empty", "", "100644", false},
		{"one line", "line\n", "100644", false},
		{"blank lines", "\n\nlast\n\n", "100644", false},
		{"unterminated", "first\nsecond", "100755", false},
		{"link", "../target", "120000", false},
		{"odd bytes", "\t\xff\x1b\r\n@@ content\r", "100644", false},
		{"binary prefix", strings.Repeat("q", 7999) + "\x00", "100644", true},
		{"NUL after prefix", strings.Repeat("q", 8000) + "\x00\n", "100644", false},
	} {
		for _, direction := range []string{"add", "delete"} {
			t.Run(tc.name+"/"+direction, func(t *testing.T) {
				t.Parallel()
				c := Change{Path: "vendor/f"}
				f := blob{mode: tc.mode, id: "blob-id"}
				var old, current []byte
				var header, binary string
				if direction == "add" {
					c.after, current = f, []byte(tc.data)
					header = "new mode " + tc.mode + "\n--- /dev/null\n+++ b/vendor/f\n"
					binary = "Binary file added (blob-id)\n"
				} else {
					c.before, old = f, []byte(tc.data)
					header = "old mode " + tc.mode + "\n--- a/vendor/f\n+++ /dev/null\n"
					binary = "Binary file deleted (blob-id)\n"
				}
				want := header
				if tc.data != "" {
					hunks, err := fixtureGitTool().gitHunks(t.Context(), old, current)
					if err != nil || (hunks == "") != tc.binary {
						t.Fatalf("Git hunks: binary %t, error %v", hunks == "", err)
					}
					if tc.binary {
						want += binary
					} else {
						want += hunks
					}
				}
				git := fixtureGitTool()
				if !tc.binary {
					git = gitTool{binary: filepath.Join(t.TempDir(), "missing-git")}
				}
				got, err := git.filePatch(t.Context(), c, old, current)
				if err != nil || got != want {
					t.Fatalf("patch %q, error %v, want %q", got, err, want)
				}
			})
		}
	}
}

func TestDiffToolchainEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell wrapper for Git")
	}
	dir := t.TempDir()
	wrapper := `#!/bin/sh
[ "$DEVELOPER_DIR" = "toolchain" ] && [ "$LD_LIBRARY_PATH" = "libs" ] && [ -f "$GIT_EXEC_PATH/marker" ] || exit 3
[ -z "$GIT_DIR" ] && [ -z "$GIT_CONFIG_COUNT" ] || exit 4
unset DEVELOPER_DIR LD_LIBRARY_PATH GIT_EXEC_PATH
PATH=${PATH#*:}
exec git "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(wrapper), 0755); err != nil {
		t.Fatal(err)
	}
	helpers := t.TempDir()
	if err := os.WriteFile(filepath.Join(helpers, "marker"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", "unrelated")
	t.Setenv("GIT_CONFIG_COUNT", "17")
	pathEnv := dir + ":" + os.Getenv("PATH")
	env := Env{
		Path:         pathEnv,
		GitExecPath:  helpers,
		ToolchainEnv: []string{"DEVELOPER_DIR=toolchain", "LD_LIBRARY_PATH=libs"},
	}
	git := gitTool{
		binary:   filepath.Join(dir, "git"),
		path:     env.Path,
		execPath: gitExecPath(tool.SearchPath(t.TempDir(), env.Path), env.GitExecPath),
		cfg:      env,
	}
	got, err := git.gitHunks(t.Context(), []byte("before\n"), []byte("after\n"))
	if err != nil || got != "@@ -1 +1 @@\n-before\n+after\n" {
		t.Fatalf("Git hunks %q, error %v", got, err)
	}
}
