package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func agyReviewOutput(data []byte) ([]byte, error) {
	return agyStreamOutput(bufio.NewReader(bytes.NewReader(data)), nil, nil)
}

func TestRestrictedReviewProfiles(t *testing.T) {
	t.Parallel()
	home, work := t.TempDir(), t.TempDir()
	settings := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, tt := range []struct{ id, version string }{{"agent", "2026.11.12-aed9300"}, {"agent", "unknown"}, {"agy", "1.5.19"}, {"agy", "1.5.20-beta"}} {
		if _, err := configureReviewAgent(tt.id, home, work, tt.version, true); err == nil {
			t.Errorf("%s unexpectedly accepted unsupported version %s", tt.id, tt.version)
		}
	}
	opts, err := configureReviewAgent("agent", home, work, "2026.11.13-eacade1", false)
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
	opts, err = configureReviewAgent("agy", home, work, "1.5.20", true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(opts, "vendorseal-review") || !slices.Contains(opts, "--disable-slash-commands") {
		t.Fatalf("unexpected Antigravity options: %v", opts)
	}
	profile := settings(".gemini/config/agents/vendorseal-review.md")
	for _, field := range []string{"tools: [send_message]", "inheritMcp: false", "inheritCustomizations: false", "subagent: false", reviewInstructions} {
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
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX CLI fixtures")
	}
	for _, id := range []string{"agent", "agy"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			original, bin, project := t.TempDir(), t.TempDir(), t.TempDir()
			cfg := Env{
				Path:                     bin,
				AgentCredentialStore:     "file",
				AgyForceFileTokenStorage: "1",
				HomeDir:                  original,
				ConfigDir:                filepath.Join(original, ".config"),
				TempDir:                  t.TempDir(),
			}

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
			source := rel
			if id == "agent" && runtime.GOOS == "linux" {
				cfg.AgentCredentialStore = ""
				cfg.ConfigDir = filepath.Join(original, "settings")
				source = "settings/cursor/auth.json"
			}
			client := &Client{Env: cfg}
			if err := writeReviewConfig(original, source, "fixture-login"); err != nil {
				t.Fatal(err)
			}
			sibling := filepath.Join(filepath.Dir(rel), "unrelated-setting")
			if err := writeReviewConfig(original, filepath.Join(filepath.Dir(source), "unrelated-setting"), "do not import"); err != nil {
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
			prompt := []byte("fixture-diff")
			var requests []int
			ctx := WithRequest(t.Context(), func(n int) { requests = append(requests, n) })
			out, err := client.runProviderModel(ctx, project, id, &modelSelection{}, prompt)
			if err != nil || string(out) != "fixture review" {
				t.Fatalf("review = %q, err = %v", out, err)
			}
			if !slices.Equal(requests, []int{len(prompt)}) {
				t.Fatalf("request sizes = %v, want one %d-byte prompt", requests, len(prompt))
			}
			updated, err := os.ReadFile(filepath.Join(original, source))
			if err != nil || string(updated) != "refreshed" {
				t.Fatalf("expected CLI refresh to reach the original fixture file: %v", err)
			}
			if id == "agy" {
				script = strings.Replace(script, "= fixture-login ]", "= refreshed ]", 1)
				wrongAgent := strings.Replace(script, `"agent":"vendorseal-review"`, `"agent":"default"`, 1)
				if err := os.WriteFile(filepath.Join(bin, id), []byte(wrongAgent), 0700); err != nil {
					t.Fatal(err)
				}
				requests = nil
				_, err = client.runProviderModel(ctx, project, id, &modelSelection{}, prompt)
				if err == nil || !strings.Contains(err.Error(), "did not select the restricted review agent") || len(requests) != 0 {
					t.Fatalf("unexpected agent: err = %v, request sizes = %v", err, requests)
				}

				for _, tt := range []struct {
					stderr, want string
					hint         bool
				}{
					{"", "status ERROR", false},
					{"HTTP 429", "rate limited", false},
					{"HTTP 401", "authentication failed", true},
				} {
					failed := strings.Replace(script, `"status":"SUCCESS"`, `"status":"ERROR"`, 1)
					failed += "echo '" + tt.stderr + "' >&2\n"
					if err := os.WriteFile(filepath.Join(bin, id), []byte(failed), 0700); err != nil {
						t.Fatal(err)
					}
					_, err := client.runProviderModel(t.Context(), project, id, &modelSelection{}, prompt)
					if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "To sign in") != tt.hint {
						t.Fatalf("stderr %q: %v", tt.stderr, err)
					}
				}
			}
		})
	}
}

func TestAgentLoginRejectsProjectFiles(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("both CLIs use the system Keychain on macOS")
	}
	userHome := t.TempDir()
	const db = "Library/Keychains/login.keychain-db"
	if err := writeReviewConfig(userHome, db, "fixture"); err != nil {
		t.Fatal(err)
	}
	cfg := Env{HomeDir: userHome}
	for _, id := range []string{"agent", "agy"} {
		home := t.TempDir()
		base := []string{"HOME=" + home}
		got, err := agentLoginEnv(cfg, t.TempDir(), home, id, base)
		if err != nil || !slices.Equal(got, base) {
			t.Errorf("%s system keychain preparation = %v, %v", id, got, err)
		}
		gotDB, err := os.ReadFile(filepath.Join(home, db))
		if err != nil || string(gotDB) != "fixture" {
			t.Fatalf("isolated %s home cannot locate login keychain: %v", id, err)
		}
	}
}

type agyTestInput struct {
	bytes.Buffer
	closed atomic.Bool
}

func (w *agyTestInput) Close() error {
	w.closed.Store(true)
	return nil
}

func TestAgyInitGate(t *testing.T) {
	t.Parallel()
	const ready = `{"event":"init","init":{"agent":"vendorseal-review","tools":["run_command","send_message"]}}` + "\n"
	const success = `{"event":"result","result":{"status":"SUCCESS","response":"{\"findings\":[]}"}}`
	payload := []byte("Review these lines\n\"event\":\"user\"")
	for _, stream := range []string{"", success + "\n", `{"event":"init","init":{"agent":"default"}}` + "\n" + success, ready[:len(ready)-1]} {
		var input agyTestInput
		if _, err := readAgyReview(t.Context(), io.NopCloser(strings.NewReader(stream)), &input, payload); err == nil || input.Len() != 0 {
			t.Fatal("Antigravity received a diff before confirming the restricted profile")
		}
	}
	var input agyTestInput
	result, err := readAgyReview(t.Context(), io.NopCloser(strings.NewReader(ready+success)), &input, payload)
	if err != nil || !input.closed.Load() || string(result) != `{"findings":[]}` {
		t.Fatalf("review = %q, err=%v, closed=%v", result, err, input.closed.Load())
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

func TestAgyResultDiagnostics(t *testing.T) {
	t.Parallel()
	const success = `{"event":"result","result":{"status":"SUCCESS","response":"ok"}}`
	for _, tt := range []struct{ stream, want string }{
		{"", "no review result"},
		{success + "\n" + success, "multiple review results"},
		{`{"event":"result","result":{"status":"ERROR","response":"private details"}}`, "status ERROR"},
		{`{"event":"result","result":{"status":"SUCCESS","response":"  "}}`, "empty review"},
		{`{"event":"result","result":{}}`, "without a status"},
		{`{"event":"result","result":{"status":"private details"}}`, "unrecognized review status"},
		{`{"event":"result","result":{"status":"UNAUTHENTICATED"}}`, "authentication failed"},
	} {
		_, err := agyReviewOutput([]byte(tt.stream))
		if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "private details") || errors.Is(err, errAgyAuth) != (tt.want == "authentication failed") {
			t.Errorf("want %q, got %v", tt.want, err)
		}
	}
}

func TestAgyReviewToolEvents(t *testing.T) {
	t.Parallel()
	const ready = `{"event":"init","init":{"agent":"vendorseal-review"}}`
	const success = `{"event":"result","result":{"status":"SUCCESS","response":"{\"findings\":[]}"}}`
	for _, tt := range []struct {
		name, event string
		allowed     bool
	}{
		{"text mentions a tool", `{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"use read_file"}}`, true},
		{"status", `{"event":"status"}`, true},
		{"bookkeeping", `{"event":"step_update","step_update":{"step_type":"tool","tool_name":"manage_task","tool_info":{"name":"manage_task"}}}`, true},
		{"reply", `{"event":"step_update","step_update":{"step_type":"tool","tool_name":"send_message"}}`, true},
		{"unidentified tool", `{"event":"step_update","step_update":{"step_type":"tool"}}`, false},
		{"unexpected tool", `{"event":"step_update","step_update":{"step_type":"tool","tool_name":"read_file","state":"ACTIVE"}}`, false},
		{"failed unexpected tool", `{"event":"step_update","step_update":{"step_type":"tool","tool_info":{"name":"read_file"},"state":"ERROR"}}`, false},
		{"inconsistent tool names", `{"event":"step_update","step_update":{"step_type":"tool","tool_name":"manage_task","tool_info":{"name":"read_file"}}}`, false},
		{"standalone tool use", `{"event":"tool_use"}`, false},
		{"standalone tool result", `{"event":"tool_result"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A later successful result must not override a disallowed tool.
			stream := strings.Join([]string{ready, tt.event, success}, "\n")
			var input agyTestInput
			got, err := readAgyReview(t.Context(), io.NopCloser(strings.NewReader(stream)), &input, []byte("fixture"))
			if tt.allowed {
				if err != nil || string(got) != `{"findings":[]}` {
					t.Fatalf("got %q, %v", got, err)
				}
			} else if !errors.Is(err, errAgyTool) || got != nil {
				t.Fatalf("got %q, %v; want discarded result", got, err)
			}
		})
	}
}

func TestAgyLargePrompt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix shell fixture")
	}
	prompt := bytes.Repeat([]byte("x"), maxInputBytes)
	const init = "echo '{\"event\":\"init\",\"init\":{\"agent\":\"vendorseal-review\"}}'\n"
	for _, tt := range []struct {
		name, script, wantErr string
	}{
		{"events before input", `awk 'BEGIN { for (i = 0; i < 16000; i++) print "{\"event\":\"status\"}" }'
[ "$(wc -c)" -eq "$1" ] || exit 1
echo '{"event":"result","result":{"status":"SUCCESS","response":"ok"}}'`, ""},
		{"output limit while input blocked", `dd if=/dev/zero bs=65536 count=33 2>/dev/null
exec sleep 30`, errAgyOutputLimit.Error()},
		{"early auth error while input blocked", `echo '{"event":"result","result":{"status":"UNAUTHENTICATED"}}'
echo 'HTTP 401' >&2
exit 1`, errAgyAuth.Error()},
		{"trailing stderr after error result", `echo '{"event":"result","result":{"status":"ERROR"}}'
/bin/sh -c 'echo HTTP 401 >&2'
exit 1`, "agy reported review status ERROR: " + errAgyAuth.Error()},
		{"buffered stdout before trailing stderr", `echo '{"event":"result","result":{"status":"ERROR"}}'
awk 'BEGIN { s = "x"; for (i = 0; i < 12; i++) s = s s; for (i = 0; i < 64; i++) print "{\"event\":\"status\",\"pad\":\"" s "\"}" }'
echo 'HTTP 401' >&2
exit 1`, "agy reported review status ERROR: " + errAgyAuth.Error()},
		{"stdout limit during error drain", `echo '{"event":"result","result":{"status":"ERROR"}}'
awk 'BEGIN { s = "x"; for (i = 0; i < 12; i++) s = s s; for (i = 0; i < 520; i++) print "{\"event\":\"status\",\"pad\":\"" s "\"}" }'
exec sleep 30`, errAgyOutputLimit.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			args := []string{"-c", init + tt.script, "agy", strconv.Itoa(len(agyReviewInput(prompt)))}
			got, err := runAgyReview(ctx, providerCLI{path: "/bin/sh"}, t.TempDir(), []string{"PATH=/usr/bin:/bin"}, args, prompt)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("got %q, %v; want %q", got, err, tt.wantErr)
				}
			} else if err != nil || string(got) != "ok" {
				t.Fatalf("got %q, %v; want ok", got, err)
			}
		})
	}
}

func TestAgyCancellation(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix shell fixture")
	}
	for _, tt := range []struct{ name, script string }{
		{"before init", "exec sleep 30"},
		{"while sending prompt", "echo '{\"event\":\"init\",\"init\":{\"agent\":\"vendorseal-review\"}}'\nexec sleep 30"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			_, err := runAgyReview(ctx, providerCLI{path: "/bin/sh"}, t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", tt.script}, bytes.Repeat([]byte("x"), maxInputBytes))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("canceled provider returned %v", err)
			}
		})
	}
}

func TestAgyProtocolViolationTerminatesImmediately(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix shell fixture")
	}
	const init = "echo '{\"event\":\"init\",\"init\":{\"agent\":\"vendorseal-review\"}}'\n"
	for _, tt := range []struct {
		name, script, want string
	}{
		{"second session", init + "echo '{\"event\":\"init\",\"init\":{\"agent\":\"vendorseal-review\"}}'\nexec sleep 30", "another session"},
		{"malformed json", init + "echo 'not-json'\nexec sleep 30", "invalid stream output"},
		{"unexpected tool", init + "echo '{\"event\":\"tool_use\"}'\nexec sleep 30", errAgyTool.Error()},
		{"tool after error result", init + "echo '{\"event\":\"result\",\"result\":{\"status\":\"ERROR\"}}'\necho '{\"event\":\"tool_use\"}'\nexec sleep 30", errAgyTool.Error()},
		{"second session after error result", init + "echo '{\"event\":\"result\",\"result\":{\"status\":\"ERROR\"}}'\necho '{\"event\":\"init\",\"init\":{\"agent\":\"vendorseal-review\"}}'\nexec sleep 30", "another session"},
		{"second result after error result", init + "echo '{\"event\":\"result\",\"result\":{\"status\":\"ERROR\"}}'\necho '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"ok\"}}'\nexec sleep 30", "multiple review results"},
		{"malformed json after error result", init + "echo '{\"event\":\"result\",\"result\":{\"status\":\"ERROR\"}}'\necho 'not-json'\nexec sleep 30", "invalid stream output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Shorter than agyExitGrace so waiting for a grace period fails with DeadlineExceeded.
			ctx, cancel := context.WithTimeout(t.Context(), agyExitGrace/2)
			defer cancel()
			_, err := runAgyReview(ctx, providerCLI{path: "/bin/sh"}, t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", tt.script}, []byte("fixture"))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v; want error containing %q", err, tt.want)
			}
		})
	}
}
