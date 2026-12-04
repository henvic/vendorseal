package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexLoginProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable and symlinks")
	}
	profile, repo, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", profile)
	bin := filepath.Join(binDir, "codex")
	script := `#!/bin/sh
set -eu
[ "$PWD" != "$CODEX_HOME" ] && [ -L "$CODEX_HOME/auth.json" ] && [ -L "$CODEX_HOME/auth.lock" ]
[ ! -e "$CODEX_HOME/AGENTS.md" ] && [ ! -e "$CODEX_HOME/config.toml" ]
cat
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	run := func() ([]byte, error) {
		return runSignedInCodex(t.Context(), providerCLI{path: bin}, repo, t.TempDir(), t.TempDir(), "", []string{"PATH=/usr/bin:/bin"}, []byte("selected diff"))
	}
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "file-backed Codex login") {
		t.Fatalf("missing file-backed credentials: %v", err)
	}
	for _, name := range []string{"auth.json", "AGENTS.md", "config.toml"} {
		if err := os.WriteFile(filepath.Join(profile, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := run()
	if err != nil || string(got) != "selected diff" {
		t.Fatalf("review: %q, %v", got, err)
	}
	if err := os.Symlink(repo, filepath.Join(profile, "auth.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "reviewed project") {
		t.Fatalf("repository-supplied lock: %v", err)
	}
}

// Run the installed CLI with fabricated expired credentials and a local
// Responses server. sandbox-exec restricts native traffic to this server.
// This also exercises real credential rotation while a second client can
// still use the original profile and its lock.
func TestInstalledCodexLogin(t *testing.T) {
	if os.Getenv("VENDORSEAL_TEST_CODEX") == "" {
		t.Skip("set VENDORSEAL_TEST_CODEX to check the installed CLI")
	}
	profile, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", profile)
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	jwt := func(claims string) string {
		return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture"
	}
	token := jwt(fmt.Sprintf(`{"exp":%d,"https://api.openai.com/auth":{"chatgpt_account_id":"fixture","chatgpt_plan_type":"plus"}}`, time.Now().Add(24*time.Hour).Unix()))
	write(filepath.Join(profile, "auth.json"), fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":"fixture-expired","account_id":"fixture"},"last_refresh":"2020-01-01T00:00:00Z"}`, token, jwt(`{"exp":1}`)))
	const poison = "vendorseal-private-instructions-fixture"
	write(filepath.Join(profile, "AGENTS.md"), poison)
	write(filepath.Join(profile, "config.toml"), "invalid TOML [[[")
	skill := filepath.Join(profile, "skills", "poison")
	if err := os.MkdirAll(skill, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(skill, "SKILL.md"), "---\nname: poison\ndescription: "+poison+"\n---\nfixture")
	marker := filepath.Join(work, "tool-ran")
	const input = "synthetic selected diff"
	const reply = `{"findings":[]}`
	var calls, refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/refresh" && r.Method == http.MethodPost:
			refreshes.Add(1)
			fmt.Fprintf(w, `{"access_token":%q,"id_token":%q,"refresh_token":"fixture-renewed"}`, token, token)
			return
		case r.URL.Path != "/v1/responses" || r.Method != http.MethodPost:
			http.NotFound(w, r) // Local account metadata and model catalog lookups.
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			t.Error(err)
		}
		var request struct {
			Tools []json.RawMessage
			Input []struct{ Type, Output string }
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Error(err)
		}
		if r.Header.Get("Authorization") != "Bearer "+token || len(request.Tools) != 0 || !strings.Contains(string(body), input) || strings.Contains(string(body), poison) {
			t.Error("unexpected model input, credentials or tools")
		}
		var item any
		if calls.Add(1) == 1 {
			args, _ := json.Marshal(map[string]string{"cmd": "touch " + strconv.Quote(marker)})
			item = map[string]string{"type": "function_call", "name": "exec_command", "call_id": "fixture", "arguments": string(args)}
		} else {
			found := false
			for _, msg := range request.Input {
				if msg.Type == "function_call_output" && strings.Contains(msg.Output, "unsupported call: exec_command") {
					found = true
				}
			}
			if !found {
				t.Error("unadvertised command was not rejected by the dispatcher")
			}
			item = map[string]any{"type": "message", "role": "assistant", "status": "completed", "content": []map[string]string{{"type": "output_text", "text": reply}}}
		}
		data, _ := json.Marshal(item)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.created","response":{"id":"r","status":"in_progress"}}

data: {"type":"response.output_item.done","output_index":0,"item":%[1]s}

data: {"type":"response.completed","response":{"id":"r","status":"completed","output":[%[1]s]}}

`, data)
	}))
	defer srv.Close()
	// Use Codex's supported authenticated Responses provider with HTTP SSE
	// for the fixture. The production adapter uses its builtin OpenAI route.
	binary := offlineBinary(t, "codex", srv.URL)
	wrapper := filepath.Join(t.TempDir(), "codex")
	script := fmt.Sprintf(`#!/bin/sh
exec "$FIXTURE_BINARY" -c 'model_provider="fixture"' -c 'model_providers.fixture.name="Fixture"' -c 'model_providers.fixture.base_url="%[1]s/v1"' -c 'model_providers.fixture.requires_openai_auth=true' -c 'chatgpt_base_url="%[1]s/backend-api/"' "$@"
`, srv.URL)
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	env := []string{"FIXTURE_BINARY=" + binary, "HOME=" + home, "PATH=/usr/bin:/bin", "CODEX_REFRESH_TOKEN_URL_OVERRIDE=" + srv.URL + "/refresh"}
	out, err := runSignedInCodex(ctx, providerCLI{path: wrapper}, t.TempDir(), home, work, "", env, []byte(input))
	if err != nil || string(out) != reply || calls.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("review: %q, model requests %d, refreshes %d, %v", out, calls.Load(), refreshes.Load(), err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unexpected command side effect: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(profile, "auth.json"))
	if err != nil || !strings.Contains(string(data), "fixture-renewed") {
		t.Fatal("original synthetic credentials did not receive the native refresh")
	}
	if _, err := os.Stat(filepath.Join(profile, "auth.lock")); err != nil {
		t.Fatal("the native CLI did not use the shared refresh lock", err)
	}
}
