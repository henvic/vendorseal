package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// init.tools in agy 1.5.20 enumerates the CLI's entire tool catalog. The
// Gemini request is where the custom main agent's effective allowlist is
// observable. Exercise that boundary using synthetic input and a local model.
func TestInstalledAgyReview(t *testing.T) {
	if os.Getenv("VENDORSEAL_TEST_AGY") == "" {
		t.Skip("set VENDORSEAL_TEST_AGY to check the installed CLI")
	}
	const fixture = "Fixture diff. Return JSON."
	const reply = `{"findings":[]}`
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasPrefix(r.URL.Path, "/v1beta/models/") || !strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			t.Errorf("unexpected Gemini request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", 400)
			return
		}
		turn := calls.Add(1)
		var request struct {
			Contents []struct {
				Parts []struct {
					Text             string
					FunctionResponse *struct {
						Name     string
						Response struct {
							Output string
							Error  json.RawMessage
						}
					}
				}
			}
			Tools []map[string]json.RawMessage
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", 400)
			return
		}
		var foundPrompt, foundTaskResult bool
		for _, message := range request.Contents {
			for _, part := range message.Parts {
				if strings.Contains(part.Text, fixture) {
					foundPrompt = true
				}
				if r := part.FunctionResponse; r != nil && r.Name == "manage_task" {
					foundTaskResult = r.Response.Output != "" && r.Response.Error == nil
				}
			}
		}
		if turn == 1 && !foundPrompt {
			t.Error("selected input missing from model request")
		}
		for _, tool := range request.Tools {
			var declarations []struct{ Name string }
			if len(tool) != 1 || json.Unmarshal(tool["functionDeclarations"], &declarations) != nil {
				t.Errorf("unexpected Gemini tool type")
				continue
			}
			for _, d := range declarations {
				if d.Name != "send_message" && d.Name != "manage_task" {
					t.Errorf("unexpected Gemini tool %q", d.Name)
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		part := `{"text":"{\"findings\":[]}"}`
		switch turn {
		case 1:
			// Exercise the CLI's session-local bookkeeping before its final reply.
			part = `{"functionCall":{"name":"manage_task","args":{"Action":"list"}}}`
		case 2:
			if !foundTaskResult {
				t.Error("expected a successful manage_task result in follow-up request")
			}
		default:
			t.Errorf("unexpected model request %d", turn)
		}
		fmt.Fprintf(w, "data: "+`{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"responseId":"fixture-%d"}`+"\n\n", part, turn)
	}))
	defer srv.Close()
	binary := offlineBinary(t, "agy", srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	home, work := t.TempDir(), t.TempDir()
	env := []string{"HOME=" + home, "TMPDIR=" + t.TempDir(), "PATH=/usr/bin:/bin", "NO_COLOR=1", "TERM=dumb", "GEMINI_API_KEY=fixture-key", "GOOGLE_GEMINI_BASE_URL=" + srv.URL}
	args, err := agentReviewArgs(ctx, "agy", home, work, providerCLI{path: binary}, env)
	if err != nil {
		t.Fatal(err)
	}
	out, err := runAgyReview(ctx, providerCLI{path: binary}, work, env, args, []byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(out)) != reply || calls.Load() != 2 {
		t.Errorf("output %q, model requests %d", out, calls.Load())
	}
}

// Native CLIs can perform their own update or telemetry checks. Refuse to
// exercise one unless the OS limits all of its connections to this test's
// exact loopback endpoint and blocks the user's Keychain.
func offlineBinary(t *testing.T, id, endpoint string) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("installed CLI fixture needs macOS network sandbox")
	}
	const sandbox = "/usr/bin/sandbox-exec"
	if _, err := os.Stat(sandbox); err != nil {
		t.Skip("installed CLI fixture needs sandbox-exec")
	}
	binary, err := exec.LookPath(id)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatal("expected an IPv4 loopback fixture")
	}
	profile := fmt.Sprintf(`(version 1)(allow default)(deny network*)(allow network-bind network-inbound (local ip "localhost:*"))(allow network-outbound (remote tcp "localhost:%s"))`, u.Port())
	profile += `(deny process-exec (literal "/usr/bin/security"))(deny mach-lookup (global-name-regex #"^com[.]apple[.](security|secd)"))`
	dir := t.TempDir()
	f := filepath.Join(dir, "policy.sb")
	if err := os.WriteFile(f, []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	wrapper := filepath.Join(dir, id)
	script := "#!/bin/sh\nexec /usr/bin/sandbox-exec -f " + quote(f) + " " + quote(binary) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}
