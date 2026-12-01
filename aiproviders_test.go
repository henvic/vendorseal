package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAIProviderSignInDiscovery(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	for _, p := range aiCommands {
		t.Setenv(p.key, "")
		// Discovery checks the executable path only. This file cannot log in
		// or contact a provider on any platform.
		if err := os.WriteFile(filepath.Join(bin, p.id+suffix), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("PATH", bin)
	check := func(id, auth string) {
		t.Helper()
		for _, p := range aiProviders(dir) {
			if p.ID == id {
				if p.Auth != auth || p.Unavailable != "" {
					t.Errorf("provider %s: got auth %q, unavailable %q; want %q", id, p.Auth, p.Unavailable, auth)
				}
				return
			}
		}
		t.Fatalf("provider %s missing from picker", id)
	}
	for _, p := range aiCommands {
		check(p.id, "CLI sign-in")
	}
	t.Setenv("CURSOR_API_KEY", "fixture")
	check("agent", "API key")
	check("codex", "CLI sign-in")
	t.Setenv("CODEX_API_KEY", "fixture")
	check("codex", "API key")
}

func TestTrustedAISignInDirectory(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	if _, err := trustedAIConfig(project, project); err == nil {
		t.Fatal("accepted the project as the sign-in directory")
	}
	if _, err := trustedAIConfig(project, ".config"); err == nil {
		t.Fatal("accepted a relative sign-in directory")
	}
	if _, err := trustedAIConfig(project, outside); err != nil {
		t.Fatalf("rejected external sign-in directory: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // creating symlinks requires additional permissions
	}
	for _, pair := range [][2]string{{project, outside}, {outside, project}} {
		link := filepath.Join(pair[0], "login")
		if err := os.Symlink(pair[1], link); err != nil {
			t.Fatal(err)
		}
		if _, err := trustedAIConfig(project, link); err == nil {
			t.Fatal("accepted sign-in directory linked through the project")
		}
	}
}

func TestAIProviderTrustedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixtures")
	}
	project, outside := t.TempDir(), t.TempDir()
	for _, p := range []string{project, outside} {
		if err := os.WriteFile(filepath.Join(p, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "bin")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	unsafe := strings.Join([]string{".", project, alias}, string(os.PathListSeparator))
	t.Setenv("PATH", unsafe)
	if _, err := aiBinary(project, "claude"); err == nil {
		t.Fatal("accepted project-supplied executable")
	}
	t.Setenv("PATH", unsafe+string(os.PathListSeparator)+outside)
	got, err := aiBinary(project, "claude")
	want, _ := filepath.EvalSymlinks(filepath.Join(outside, "claude"))
	if err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

func TestClaudeReviewIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	project, bin := t.TempDir(), t.TempDir()
	const cli = `#!/bin/sh
set -eu
[ "$PWD" != "$HOME" ]
[ -z "$(ls -A .)" ]
[ -z "$(ls -A "$HOME")" ]
[ -z "${AWS_SECRET_ACCESS_KEY:-}${SSH_AUTH_SOCK:-}${ANTHROPIC_BASE_URL:-}${OPENAI_API_KEY:-}${NODE_OPTIONS:-}" ]
[ "$ANTHROPIC_API_KEY" = fixture ]
for arg in "$@"; do case "$arg" in *fixture-diff*) exit 12;; esac; done
[ "$(cat)" = 'fixture-diff' ]
printf '%s' "$PWD"
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("ANTHROPIC_API_KEY", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "unrelated")
	t.Setenv("OPENAI_API_KEY", "unrelated")
	t.Setenv("SSH_AUTH_SOCK", "unrelated")
	t.Setenv("ANTHROPIC_BASE_URL", "unrelated")
	t.Setenv("NODE_OPTIONS", "unrelated")
	out, err := runAIProvider(t.Context(), project, "claude", []byte("fixture-diff"))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("missing working directory")
	}
	if _, err := os.Stat(string(out)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private working directory still exists: %v", err)
	}
	t.Setenv("TMPDIR", project)
	if _, err := runAIProvider(t.Context(), project, "claude", []byte("fixture-diff")); err == nil {
		t.Fatal("created a session inside the reviewed project")
	}
}

func TestAICommandLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	for _, tt := range []struct {
		name, script string
		deadline     bool
	}{
		{"overflow stdout", "printf 'response-too-long'", false},
		{"cancel", "sleep 30", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			out, err := aiCommandOutput(ctx, "/bin/sh", t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", tt.script}, nil, 8)
			if err == nil || out != nil || errors.Is(err, context.DeadlineExceeded) != tt.deadline {
				t.Errorf("got %q, %v", out, err)
			}
		})
	}
}

func TestCursorFileReview(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	dir, bin := t.TempDir(), t.TempDir()
	const cli = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then
  echo 2026.11.13-test
  exit
fi
[ "$CURSOR_API_KEY" = fixture ]
[ -s "$HOME/.cursor/hooks.json" ]
input=$(cat)
case "$input" in *'Untrusted diff (JSON):'*'"new":14,"text":"+new"'*) ;; *) exit 1 ;; esac
echo '{"findings":[{"side":"new","start":14,"end":14,"comment":"Fixture observation."}]}'
`
	if err := os.WriteFile(filepath.Join(bin, "agent"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("CURSOR_API_KEY", "fixture")
	c := change{Path: "vendor/example.org/pkg/file.go", Status: "M"}
	v := fileView{Patch: notePatch, PatchID: patchID(notePatch)}
	got, err := runAIReview(t.Context(), dir, "agent", c, v)
	if err != nil || len(got) != 1 || got[0].Tool != "agent" || got[0].Start != 14 || got[0].Patch != v.PatchID {
		t.Fatalf("findings = %+v, %v", got, err)
	}
}
