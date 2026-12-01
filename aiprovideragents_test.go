package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRestrictedReviewProfiles(t *testing.T) {
	home := t.TempDir()
	settings := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, tt := range []struct{ id, version string }{{"agent", "2026.11.12-aed9300"}, {"agent", "unknown"}, {"agy", "1.5.19"}, {"agy", "1.5.20-beta"}} {
		if _, err := configureReviewAgent(tt.id, home, tt.version, true); err == nil {
			t.Errorf("%s unexpectedly accepted unsupported version %s", tt.id, tt.version)
		}
	}
	opts, err := configureReviewAgent("agent", home, "2026.11.13-eacade1", false)
	if err != nil {
		t.Fatal(err)
	}
	allow := slices.Index(opts, "--allowed-tools")
	if allow < 0 || allow+1 == len(opts) || opts[allow+1] != "read_todos_tool_call" {
		t.Fatalf("unexpected Cursor tool policy: %v", opts)
	}
	var hook struct {
		Hooks map[string][]struct {
			Command    string
			FailClosed bool
		}
	}
	if json.Unmarshal([]byte(settings(".cursor/hooks.json")), &hook) != nil || len(hook.Hooks["preToolUse"]) != 1 || !hook.Hooks["preToolUse"][0].FailClosed || hook.Hooks["preToolUse"][0].Command != "exit 2" {
		t.Fatal("Cursor must deny every preToolUse call on success and failure")
	}
	opts, err = configureReviewAgent("agy", home, "1.5.20", true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(opts, "vendorseal-review") || !slices.Contains(opts, "--disable-slash-commands") {
		t.Fatalf("unexpected Antigravity options: %v", opts)
	}
	profile := settings(".gemini/config/agents/vendorseal-review.md")
	for _, field := range []string{"tools: [send_message]", "inheritMcp: false", "inheritCustomizations: false", "subagent: false", aiReviewInstructions} {
		if !strings.Contains(profile, field) {
			t.Fatalf("Antigravity profile missing %q", field)
		}
	}
	var policy struct {
		ModelProvider string
		Permissions   struct{ Deny []string }
	}
	if err := json.Unmarshal([]byte(settings(".gemini/antigravity-cli/settings.json")), &policy); err != nil || policy.ModelProvider != "gemini" {
		t.Fatal("missing isolated Gemini API-key profile")
	}
	for _, rule := range []string{"command(*)", "unsandboxed(*)", "read_file(*)", "write_file(*)", "read_url(*)", "execute_url(*)", "mcp(*)"} {
		if !slices.Contains(policy.Permissions.Deny, rule) {
			t.Errorf("missing deny rule %s", rule)
		}
	}
}

func TestAgentSignedInReview(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX CLI fixtures")
	}
	for _, id := range []string{"agent", "agy"} {
		t.Run(id, func(t *testing.T) {
			original, bin, project := t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("HOME", original)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(original, ".config"))
			t.Setenv("PATH", bin)
			t.Setenv("GEMINI_API_KEY", "")
			t.Setenv("CURSOR_API_KEY", "")
			t.Setenv("AGENT_CLI_CREDENTIAL_STORE", "file")
			t.Setenv("AGY_CLI_FORCE_FILE_TOKEN_STORAGE", "1")

			rel := ".gemini/antigravity-cli/antigravity-oauth-token"
			version := "1.5.20"
			script := `grep -q 'inheritMcp: false' "$HOME/.gemini/config/agents/vendorseal-review.md"
! grep -q modelProvider "$HOME/.gemini/antigravity-cli/settings.json" || exit 1
grep -q 'command(\*)' "$HOME/.gemini/antigravity-cli/settings.json"
[ "$AGY_CLI_FORCE_FILE_TOKEN_STORAGE" = true ]
printf '%s\n' '{"event":"init","init":{"agent":"vendorseal-review"}}'
grep -q fixture-diff
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"fixture review"}}'
`
			if id == "agent" {
				rel = ".config/cursor/auth.json"
				if runtime.GOOS == "darwin" {
					rel = ".cursor/auth.json"
				}
				version = "2026.11.13-eacade1"
				script = `grep -q preToolUse "$HOME/.cursor/hooks.json"
[ "$AGENT_CLI_CREDENTIAL_STORE" = file ]
grep -q fixture-diff
printf 'fixture review'
`
			}
			if err := writeReviewConfig(original, rel, "fixture-login"); err != nil {
				t.Fatal(err)
			}
			sibling := filepath.Join(filepath.Dir(rel), "unrelated-setting")
			if err := writeReviewConfig(original, sibling, "do not import"); err != nil {
				t.Fatal(err)
			}
			script = "#!/bin/sh\nset -eu\n" +
				"if [ \"$1\" = --version ]; then echo " + version + "; exit 0; fi\n" +
				"[ ! -e \"$HOME/" + sibling + "\" ]\n" +
				"[ \"$(cat \"$HOME/" + rel + "\")\" = fixture-login ]\n" +
				"printf refreshed > \"$HOME/" + rel + "\"\n" + script
			if err := os.WriteFile(filepath.Join(bin, id), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			out, err := runAIProvider(t.Context(), project, id, []byte("fixture-diff"))
			if err != nil || string(out) != "fixture review" {
				t.Fatalf("review = %q, err = %v", out, err)
			}
			updated, err := os.ReadFile(filepath.Join(original, rel))
			if err != nil || string(updated) != "refreshed" {
				t.Fatalf("expected CLI refresh to reach the original fixture file: %v", err)
			}
		})
	}
}

func TestAgentLoginRejectsProjectFiles(t *testing.T) {
	project, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(project, "auth.json")
	if err := os.WriteFile(target, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "auth.json")
	if err := linkAgentLogin(project, target, dest); err == nil {
		t.Fatal("accepted credentials in reviewed project")
	}
	link := filepath.Join(outside, "auth.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks are unavailable")
	}
	if err := linkAgentLogin(project, link, dest); err == nil {
		t.Fatal("accepted credentials redirected into reviewed project")
	}
}

func TestAgentNativeKeyringEnv(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("both CLIs use the system Keychain on macOS")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGY_CLI_FORCE_FILE_TOKEN_STORAGE", "")
	t.Setenv("AGENT_CLI_CREDENTIAL_STORE", "")
	for _, id := range []string{"agent", "agy"} {
		home := t.TempDir()
		base := []string{"HOME=" + home}
		got, err := agentLoginEnv(t.TempDir(), home, id, base)
		if err != nil || !slices.Equal(got, base) {
			t.Errorf("%s system keychain preparation = %v, %v", id, got, err)
		}
	}
}

type agyTestInput struct {
	bytes.Buffer
	closed bool
}

func (w *agyTestInput) Close() error {
	w.closed = true
	return nil
}

func TestAgyInitGate(t *testing.T) {
	const ready = `{"event":"init","init":{"agent":"vendorseal-review","tools":["run_command","send_message"]}}` + "\n"
	const success = `{"event":"result","result":{"status":"SUCCESS","response":"{\"findings\":[]}"}}`
	payload := []byte("Review these lines\n\"event\":\"user\"")
	for _, stream := range []string{"", success + "\n", `{"event":"init","init":{"agent":"default"}}` + "\n" + success, ready[:len(ready)-1]} {
		var input agyTestInput
		if _, err := readAgyReview(bufio.NewReader(strings.NewReader(stream)), &input, payload); err == nil || input.Len() != 0 {
			t.Fatal("Antigravity received a diff before confirming the restricted profile")
		}
	}
	var input agyTestInput
	result, err := readAgyReview(bufio.NewReader(strings.NewReader(ready+success)), &input, payload)
	if err != nil || !input.closed || string(result) != `{"findings":[]}` {
		t.Fatalf("review = %q, err=%v, closed=%v", result, err, input.closed)
	}
	var sent struct {
		Event   string
		Message struct{ Content string }
	}
	if bytes.Count(input.Bytes(), []byte{'\n'}) != 1 || json.Unmarshal(input.Bytes(), &sent) != nil || sent.Event != "user" || sent.Message.Content != string(payload) {
		t.Fatal("expected precisely one stdin prompt")
	}
	for _, invalid := range []string{"", ready + success, success + "\n" + success, `{"event":"result","result":{"status":"ERROR","response":"partial"}}`} {
		if _, err := agyReviewOutput([]byte(invalid)); err == nil {
			t.Errorf("accepted unexpected result stream %q", invalid)
		}
	}
}

func TestAgyCancellationBeforeInit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix shell fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err := runAgyReview(ctx, "/bin/sh", t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", "exec sleep 30"}, []byte("private"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("uninitialized provider failed to honor cancellation: %v", err)
	}
}
