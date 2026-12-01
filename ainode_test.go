package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNpmReviewLauncher(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npm Unix launcher")
	}
	dir, npm, runtimeDir := t.TempDir(), t.TempDir(), t.TempDir()
	put := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(npm, "claude", "#!/usr/bin/env node\n// synthetic launcher\n")
	put(dir, "node", "#!/bin/sh\nexit 33\n")
	put(runtimeDir, "other-runtime-helper", "#!/bin/sh\nexit 33\n")
	// A fake Node checks its script and arguments, reads the diff on stdin,
	// and verifies that tools next to the interpreter are still inaccessible.
	put(runtimeDir, "node", `#!/bin/sh
set -eu
[ "$(basename "$1")" = claude ]
[ "$2" = --bare ]
[ "$(cat)" = synthetic-diff ]
if command -v other-runtime-helper > /dev/null; then exit 33; fi
printf 'node reviewed'
`)
	t.Setenv("PATH", dir+":"+npm+":"+runtimeDir)
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-key")
	got, err := runAIProvider(t.Context(), dir, "claude", []byte("synthetic-diff"))
	if err != nil || string(got) != "node reviewed" {
		t.Fatalf("npm review = %q, %v", got, err)
	}
	put(npm, "claude", "#!/bin/sh\nprintf '%s' \"$PATH\"\n")
	got, err = runAIProvider(t.Context(), dir, "claude", []byte("synthetic-diff"))
	if err != nil || string(got) != "/usr/bin:/bin" {
		t.Fatalf("ordinary launcher PATH = %q, %v", got, err)
	}
}
