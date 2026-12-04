package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClaudeNativeLogin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	dir, user, home, work := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	profile := filepath.Join(user, ".claude")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(profile, ".credentials.json")
	if err := os.WriteFile(auth, []byte("fixture-login"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "claude")
	const script = `#!/bin/sh
set -eu
[ -z "${ANTHROPIC_API_KEY:-}" ]
[ -z "${CLAUDE_CONFIG_DIR:-}" ]
if [ "${CLAUDE_CODE_OAUTH_TOKEN:-}" = fixture-setup-token ]; then
  [ ! -e "$HOME/.claude" ]
else
  [ "$(cat "$HOME/.claude/.credentials.json")" = fixture-login ]
fi
[ "$(cat)" = synthetic-diff ]
for arg in "$@"; do case "$arg" in --safe-mode|--restricted|--strict-mcp-config|--disable-slash-commands|--no-session-persistence|--print) printf '%s\n' "$arg" ;; esac; done
while [ "$#" -gt 0 ]; do
 case "$1" in --tools|--setting-sources) [ "$2" = "" ]; echo "empty $1" ;; esac
 shift
done
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	for _, token := range []string{"", "fixture-setup-token"} {
		t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", token)
		got, err := runSignedInClaude(t.Context(), providerCLI{path: bin}, dir, work, &modelSelection{}, env, []byte("synthetic-diff"))
		if err != nil {
			t.Fatal(err)
		}
		for _, needed := range []string{"--safe-mode", "--restricted", "--print", "--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence", "empty --tools", "empty --setting-sources"} {
			if !strings.Contains(string(got), needed+"\n") && !strings.HasSuffix(string(got), needed) {
				t.Errorf("missing restriction %q", needed)
			}
		}
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(user, "missing"))
	if _, err := runSignedInClaude(t.Context(), providerCLI{path: bin}, dir, work, &modelSelection{}, env, nil); err == nil || !strings.Contains(err.Error(), "claude auth login") {
		t.Errorf("missing login should give sign-in instructions: %v", err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	if _, err := runSignedInClaude(t.Context(), providerCLI{path: bin}, dir, work, &modelSelection{}, env, nil); err == nil || !strings.Contains(err.Error(), "reviewed project") {
		t.Errorf("accepted a reviewed profile: %v", err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if err := os.Remove(auth); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "untrusted.json")
	if err := os.WriteFile(f, []byte("untrusted"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f, auth); err != nil {
		t.Fatal(err)
	}
	if _, err := runSignedInClaude(t.Context(), providerCLI{path: bin}, dir, work, &modelSelection{}, env, nil); err == nil || !strings.Contains(err.Error(), "reviewed project") {
		t.Errorf("accepted a credential symlink into the reviewed project: %v", err)
	}
}

// Exercise the installed CLI's OAuth credential file and its actual tool list.
// The OS denies Keychain access and allows outgoing traffic only to the local
// mock. Each fixture starts a new conversation in a synthetic account.
func TestInstalledClaudeNativeReview(t *testing.T) {
	if os.Getenv("VENDORSEAL_TEST_CLAUDE") == "" {
		t.Skip("set VENDORSEAL_TEST_CLAUDE to check the installed CLI")
	}
	const input = "Synthetic dependency diff."
	const instruction = "unexpected-user-customization"
	const token = "sk-ant-oat01-vendorseal-test"
	var reviewed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Messages []struct{ Content json.RawMessage }
			Tools    []json.RawMessage
			System   json.RawMessage
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&request); err != nil {
			t.Error(err)
		}
		for _, m := range request.Messages {
			if strings.Contains(string(m.Content), instruction) || strings.Contains(string(request.System), instruction) {
				t.Error("review imported a custom instruction")
			}
			if strings.Contains(string(m.Content), input) {
				reviewed.Store(true)
				if len(request.Tools) > 0 || r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("review must use the synthetic login and an empty tool list")
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []struct{ event, body string }{
			{"message_start", `{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"claude-test","usage":{"input_tokens":10,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"findings\":[]}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.event, e.body)
		}
	}))
	defer srv.Close()
	binary := offlineBinary(t, "claude", srv.URL)
	user, profile, home, work := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"fixture-refresh","expiresAt":%d,"scopes":["user:inference","user:profile"],"subscriptionType":"pro"}}`, token, time.Now().Add(time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(profile, ".credentials.json"), []byte(creds), 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{profile, work} {
		if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte(instruction), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const settings = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"/usr/bin/touch claude-hook-fired"}]}]}}`
	if err := os.WriteFile(filepath.Join(profile, "settings.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMPDIR=" + t.TempDir(), "ANTHROPIC_BASE_URL=" + srv.URL, "TERM=dumb"}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	selection := modelSelection{trackUsage: true}
	got, err := runSignedInClaude(ctx, providerCLI{path: binary}, t.TempDir(), work, &selection, env, []byte(input))
	if err != nil || string(got) != `{"findings":[]}` || !reviewed.Load() || selection.name() == "" {
		t.Fatalf("Claude review = %q, err=%v, requested=%v", got, err, reviewed.Load())
	}
	if _, err := os.Stat(filepath.Join(work, "claude-hook-fired")); !os.IsNotExist(err) {
		t.Fatalf("unexpected hook marker: %v", err)
	}
}
