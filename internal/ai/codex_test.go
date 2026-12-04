package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockCodex(t *testing.T, selection *modelSelection, upstreamStatus int, modelResponse string) (*codexBridge, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	b, err := newCodexBridge(t.Context(), "test-key", selection, []byte("test supplied diff"), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != "https://api.openai.com/v1/responses" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("unexpected upstream destination or credentials")
		}
		var req struct {
			Model, Input, Instructions string
			ToolChoice                 string `json:"tool_choice"`
			MaxTokens                  int    `json:"max_output_tokens"`
			Tools                      []json.RawMessage
			Store                      bool
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Input != "test supplied diff" || req.Instructions != reviewInstructions || req.Model == "" || (selection.requested != "" && req.Model != selection.requested) {
			t.Error("unexpected review model or prompt")
		}
		if req.Tools == nil || len(req.Tools) != 0 || req.ToolChoice != "none" || req.Store || req.MaxTokens != 16384 {
			t.Error("unexpected upstream review settings")
		}
		t.Logf("Codex selected model %s", req.Model)
		return &http.Response{StatusCode: upstreamStatus, Body: io.NopCloser(strings.NewReader(modelResponse))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.close)
	return b, &calls
}

func TestCodexBridge(t *testing.T) {
	for _, test := range []struct {
		name, model, output string
		upstream, status    int
	}{
		{"text", "", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`, 200, 200},
		{"explicit model", "pinned-model", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`, 200, 200},
		{"tool call", "", `{"type":"function_call","name":"shell","arguments":"malicious"}`, 200, 502},
		{"rate limit", "", `"sensitive diagnostic text"`, 429, 502},
	} {
		t.Run(test.name, func(t *testing.T) {
			selection := modelSelection{requested: test.model}
			b, calls := mockCodex(t, &selection, test.upstream, `{"status":"completed","output":[`+test.output+`]}`)
			post := func(token string) (int, string) {
				req, _ := http.NewRequestWithContext(t.Context(), "POST", b.url+"/responses", strings.NewReader(`{"model":"example","tools":[{"type":"web_search"}],"input":"unexpected CLI context"}`))
				req.Header.Set("Authorization", "Bearer "+token)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				s, _ := io.ReadAll(res.Body)
				return res.StatusCode, string(s)
			}
			if n, _ := post("incorrect"); n != 404 {
				t.Errorf("unauthorized: %d", n)
			}
			status, out := post(b.token)
			if status != test.status || strings.Contains(out, "malicious") || (status == 200 && !strings.Contains(out, "Hello")) {
				t.Errorf("response: %d %s", status, out)
			}
			if status == 200 && test.model == "" && selection.name() != "example" {
				t.Fatal("missing CLI-selected model for default selection")
			}
			if test.upstream == 429 && b.diagnostic() != "OpenAI review request failed (HTTP 429 Too Many Requests)" {
				t.Fatalf("unexpected upstream diagnostic %q", b.diagnostic())
			}
			if n, _ := post(b.token); n != 409 || calls.Load() != 1 {
				t.Errorf("replay: %d, calls %d", n, calls.Load())
			}
		})
	}
}

// With the installed Codex CLI, verify its actual request reaches only our
// stub transport and its stdout contains exactly the synthetic assistant text.
func TestInstalledCodexReview(t *testing.T) {
	if os.Getenv("VENDORSEAL_TEST_CODEX") == "" {
		t.Skip("set VENDORSEAL_TEST_CODEX to check the installed CLI")
	}
	home, work := t.TempDir(), t.TempDir()
	profile := filepath.Join(home, ".codex")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	const marker = "workspace-instructions-fixture"
	if err := os.WriteFile(filepath.Join(work, "AGENTS.md"), []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	b, calls := mockCodex(t, &modelSelection{}, 200, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"findings\":[]}"}]}]}`)
	// Observe the installed CLI's request before the bridge replaces its input.
	const cliPrompt = "Return the security review as JSON."
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/responses" {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
			var request struct {
				Tools []json.RawMessage
				Input json.RawMessage
			}
			if err != nil || json.Unmarshal(body, &request) != nil {
				t.Error("invalid CLI request to the review bridge")
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if len(request.Tools) != 0 || !bytes.Contains(request.Input, []byte(cliPrompt)) ||
				bytes.Contains(body, []byte(marker)) || bytes.Contains(body, []byte("test supplied diff")) {
				t.Error("unexpected tools or input in the CLI request to the review bridge")
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		b.server.Handler.ServeHTTP(w, r)
	}))
	defer probe.Close()
	b.url = probe.URL + "/v1"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, offlineBinary(t, "codex", b.url), b.args()...)
	cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + profile, "PATH=/usr/bin:/bin", "VENDORSEAL_REVIEW_TOKEN=" + b.token}
	cmd.Dir = work
	cmd.Stdin = strings.NewReader(cliPrompt)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stderr.Bytes())
	}
	if strings.TrimSpace(string(out)) != `{"findings":[]}` || calls.Load() != 1 {
		t.Errorf("output %q, requests %d, stderr %s", out, calls.Load(), stderr.Bytes())
	}
}
