package ai_test

import (
	"testing"

	"github.com/henvic/vendorseal/internal/ai"
)

func TestCanonicalProviderAndName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, canonical, name string
	}{
		{"openai", "codex", "Codex"},
		{"codex", "codex", "Codex"},
		{"anthropic", "claude", "Claude Code"},
		{"claude", "claude", "Claude Code"},
		{"gemini", "agy", "Google Antigravity"},
		{"agy", "agy", "Google Antigravity"},
		{"agent", "agent", "Cursor Agent"},
		{"local", "local", "Local"},
		{"ollama", "ollama", "Ollama"},
		{"lmstudio", "lmstudio", "LM Studio"},
		{"custom", "custom", "custom"},
	} {
		if got := ai.CanonicalProvider(tc.in); got != tc.canonical {
			t.Errorf("CanonicalProvider(%q) = %q, want %q", tc.in, got, tc.canonical)
		}
		if got := ai.ProviderName(tc.in); got != tc.name {
			t.Errorf("ProviderName(%q) = %q, want %q", tc.in, got, tc.name)
		}
	}
}

func TestOptionsValidate(t *testing.T) {
	t.Parallel()
	if err := (ai.Options{Provider: "codex", Model: "gpt-5"}).Validate(); err != nil {
		t.Errorf("valid options failed: %v", err)
	}
	if err := (ai.Options{Provider: "unknown", Model: "gpt-5"}).Validate(); err == nil {
		t.Error("expected error for unknown provider")
	}
	if err := (ai.Options{Provider: "codex", Model: "bad model"}).Validate(); err == nil {
		t.Error("expected error for invalid model ID")
	}
}
