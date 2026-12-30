//go:build !windows

package ai

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNpmReviewLauncher(t *testing.T) {
	t.Parallel()
	dir, npm, runtimeDir := t.TempDir(), t.TempDir(), t.TempDir()
	put := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(dir, "node", "#!/bin/sh\nexit 33\n")
	put(runtimeDir, "other-runtime-helper", "#!/bin/sh\nexit 33\n")
	// A fake Node checks its script and arguments, reads the diff on stdin,
	// and verifies that tools next to the interpreter are still inaccessible.
	put(runtimeDir, "node", `#!/bin/sh
set -eu
flag=
if [ "$1" = --no-warnings ]; then flag=" $1"; shift; fi
[ "$(basename "$1")" = claude ]
[ "$2" = --safe-mode ]
[ "$(cat)" = synthetic-diff ]
if command -v other-runtime-helper > /dev/null; then exit 33; fi
printf 'node reviewed%s' "$flag"
`)
	client := &Client{
		Env: Env{
			Path:             dir + ":" + npm + ":" + runtimeDir,
			ClaudeOAuthToken: "synthetic-key",
			TempDir:          t.TempDir(),
		},
	}
	for _, launcher := range []struct{ shebang, want string }{
		{"#!/usr/bin/env node", "node reviewed"},
		{"#!/usr/bin/env -S node --no-warnings", "node reviewed --no-warnings"},
	} {
		t.Run(launcher.shebang, func(t *testing.T) {
			if launcher.shebang == "#!/usr/bin/env -S node --no-warnings" {
				if err := exec.Command("/usr/bin/env", "-S", "/bin/sh -c 'exit 0'").Run(); err != nil {
					t.Skip("system env does not support -S")
				}
			}
			put(npm, "claude", launcher.shebang+"\n// synthetic launcher\n")
			got, err := client.runProviderModel(t.Context(), dir, "claude", &modelSelection{}, []byte("synthetic-diff"))
			if err != nil || string(got) != launcher.want {
				t.Fatalf("npm review = %q, %v", got, err)
			}
		})
	}
	put(npm, "claude", "#!/bin/sh\nprintf '%s' \"$PATH\"\n")
	got, err := client.runProviderModel(t.Context(), dir, "claude", &modelSelection{}, []byte("synthetic-diff"))
	if err != nil || string(got) != "/usr/bin:/bin" {
		t.Fatalf("ordinary launcher PATH = %q, %v", got, err)
	}
}

func TestNodeEnvShebang(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"#! /usr/bin/env node\r\n", true},
		{"#!/usr/bin/env\t-S node --no-warnings\n", true},
		{"#!/usr/bin/env -S nodejs\n", false},
		{"#!/usr/bin/env -S sh\nnode\n", false},
		{"#!/usr/bin/env node", false},
	} {
		if got := isNodeEnvShebang(tc.header); got != tc.want {
			t.Errorf("isNodeEnvShebang(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}
