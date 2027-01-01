package main

import (
	"slices"
	"testing"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
)

func TestLookupProcessEnv(t *testing.T) {
	t.Parallel()
	vars := map[string]string{
		"PATH":                             "/custom/bin:/usr/bin",
		"GOWORK":                           "off",
		"GIT_EXEC_PATH":                    "/opt/git/libexec",
		"DEVELOPER_DIR":                    "/opt/dev",
		"DYLD_FALLBACK_LIBRARY_PATH":       "/opt/lib",
		"GOVULNDB":                         "file:///vulndb",
		"VENDORSEAL_LOCAL_URL":             "http://localhost:1234/v1",
		"VENDORSEAL_LOCAL_API_KEY":         "local-key",
		"OPENAI_API_KEY":                   "sk-openai",
		"CODEX_API_KEY":                    "sk-codex",
		"CODEX_HOME":                       "/home/user/.codex-alt",
		"ANTHROPIC_API_KEY":                "sk-ant",
		"CLAUDE_CODE_OAUTH_TOKEN":          "oat-tok",
		"CLAUDE_CONFIG_DIR":                "/home/user/.claude-alt",
		"GEMINI_API_KEY":                   "gm-key",
		"CURSOR_API_KEY":                   "cur-key",
		"AGENT_CLI_CREDENTIAL_STORE":       "file",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
		"DBUS_SESSION_BUS_ADDRESS":         "unix:path=/run/user/1000/bus",
		"XDG_RUNTIME_DIR":                  "/run/user/1000",
		"UNRELATED_SECRET":                 "ignored",
	}
	got := lookupProcessEnv(func(key string) (string, bool) {
		v, ok := vars[key]
		return v, ok
	}, "/cfg", "/cache", "/home/user", "/tmp")

	wantReview := review.Env{
		Path:             "/custom/bin:/usr/bin",
		DisableWorkspace: true,
		GitExecPath:      "/opt/git/libexec",
		ToolchainEnv:     []string{"DEVELOPER_DIR=/opt/dev", "DYLD_FALLBACK_LIBRARY_PATH=/opt/lib"},
	}
	if got.review.Path != wantReview.Path ||
		got.review.DisableWorkspace != wantReview.DisableWorkspace ||
		got.review.GitExecPath != wantReview.GitExecPath ||
		!slices.Equal(got.review.ToolchainEnv, wantReview.ToolchainEnv) {
		t.Errorf("review env = %+v, want %+v", got.review, wantReview)
	}

	wantAI := ai.Env{
		Path:                     "/custom/bin:/usr/bin",
		LocalURL:                 "http://localhost:1234/v1",
		LocalAPIKey:              "local-key",
		OpenAIAPIKey:             "sk-openai",
		CodexAPIKey:              "sk-codex",
		CodexHome:                "/home/user/.codex-alt",
		AnthropicAPIKey:          "sk-ant",
		ClaudeOAuthToken:         "oat-tok",
		ClaudeConfigDir:          "/home/user/.claude-alt",
		GeminiAPIKey:             "gm-key",
		CursorAPIKey:             "cur-key",
		AgentCredentialStore:     "file",
		AgyForceFileTokenStorage: "true",
		DBusSessionBusAddress:    "unix:path=/run/user/1000/bus",
		XDGRuntimeDir:            "/run/user/1000",
		HomeDir:                  "/home/user",
		ConfigDir:                "/cfg",
		TempDir:                  "/tmp",
	}
	if got.ai != wantAI {
		t.Errorf("ai env = %+v, want %+v", got.ai, wantAI)
	}
	if got.govulnDB != "file:///vulndb" || got.configDir != "/cfg" || got.cacheDir != "/cache" {
		t.Errorf("dirs/db = (%q, %q, %q)", got.govulnDB, got.configDir, got.cacheDir)
	}
}
