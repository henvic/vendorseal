package ai

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func testReviewEnv() review.Env {
	return review.Env{
		Path:         os.Getenv("PATH"),
		GitExecPath:  os.Getenv("GIT_EXEC_PATH"),
		ToolchainEnv: testrepo.ToolchainEnv(),
	}
}

func TestClientEnv(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// API keys from Client.Env drive CLIAuthWarning and Providers independently of process env.
	noKeys := &Client{}
	if w := noKeys.CLIAuthWarning("codex"); !strings.Contains(w, "Codex CLI") {
		t.Fatalf("codex warning without key = %q", w)
	}
	if w := noKeys.CLIAuthWarning("claude"); strings.Contains(w, "CLAUDE_CODE_OAUTH_TOKEN") || !strings.Contains(w, "Claude Code CLI") {
		t.Fatalf("claude warning without token = %q", w)
	}
	oauthOnly := &Client{Env: Env{ClaudeOAuthToken: "tok"}}
	if w := oauthOnly.CLIAuthWarning("claude"); !strings.Contains(w, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("claude warning with OAuth token = %q", w)
	}

	withKeys := &Client{Env: Env{
		OpenAIAPIKey:    "sk-test",
		AnthropicAPIKey: "sk-ant-test",
		GeminiAPIKey:    "gm-test",
	}}
	for _, id := range []string{"codex", "claude", "agy"} {
		if w := withKeys.CLIAuthWarning(id); w != "" {
			t.Errorf("%s CLIAuthWarning with API key = %q, want empty", id, w)
		}
	}
	providers := withKeys.Providers(dir)
	byID := make(map[string]Provider, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	for _, id := range []string{"codex", "claude", "agy"} {
		if byID[id].Auth != "API key" || !byID[id].RequiresModel {
			t.Errorf("provider %s = %+v, want API key + RequiresModel", id, byID[id])
		}
	}

	// APIOnly fails without a key in Client.Env and routes to direct API when a key is present.
	patch := "@@ -0,0 +1 @@\n+package dep\n"
	c := review.Change{Path: "vendor/example.org/dep/a.go", Module: "example.org/dep", Status: "A"}
	v := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	if _, _, err := noKeys.ReviewFile(t.Context(), dir, Options{Provider: "claude", Model: "claude-sonnet-4-5", APIOnly: true}, c, v, nil); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("APIOnly without key = %v, want ANTHROPIC_API_KEY error", err)
	}

	var gotKey string
	directClient := &Client{
		Env: Env{AnthropicAPIKey: "sk-ant-injected"},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotKey = req.Header.Get("x-api-key")
			body := `{"type":"message","role":"assistant","model":"claude-sonnet-4-5","stop_reason":"end_turn","content":[{"type":"text","text":"{\"findings\":[]}"}]}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}
	notes, model, err := directClient.ReviewFile(t.Context(), dir, Options{Provider: "claude", Model: "claude-sonnet-4-5", APIOnly: true}, c, v, nil)
	if err != nil || len(notes) != 0 || model != "claude-sonnet-4-5" || gotKey != "sk-ant-injected" {
		t.Fatalf("direct review with injected Env: notes=%v model=%q key=%q err=%v", notes, model, gotKey, err)
	}
}
