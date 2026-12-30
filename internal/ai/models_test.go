package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func parseModels(providerID string, out []byte, apiKey bool) ([]Model, error) {
	adapter, ok := lookupProviderAdapter(providerID)
	if !ok {
		return nil, InputError("unknown AI review provider")
	}
	return adapter.parseModels(out, apiKey)
}

func TestModelCatalog(t *testing.T) {
	t.Parallel()
	const codex = `{"models":[{"slug":"fixture","display_name":"Fixture model","visibility":"list","supported_in_api":true},{"slug":"other","visibility":"hide"},{"slug":"signed-in","visibility":"list","supported_in_api":false}]}`
	for _, tc := range []struct {
		provider, catalog string
		key               bool
		want              []Model
	}{
		{"codex", codex, true, []Model{{"fixture", "Fixture model"}}},
		{"codex", codex, false, []Model{{"fixture", "Fixture model"}, {"signed-in", "signed-in"}}},
		{"claude", `{"type":"control_response","response":{"request_id":"models","subtype":"success","response":{"models":[{"value":"alias","displayName":"Account choice"},{"value":"--invalid","displayName":"Invalid"}]}}}`, false, []Model{{"alias", "Account choice"}}},
		{"agent", "Available models\n\nchoice[effort=high] - Account choice\nchoice[effort=high] - duplicate\n", false, []Model{{"choice[effort=high]", "Account choice"}}},
		{"agy", "fixture-v2    Account choice\nfixture-v1\tEarlier choice\n", false, []Model{{"fixture-v2", "Account choice"}, {"fixture-v1", "Earlier choice"}}},
	} {
		got, err := parseModels(tc.provider, []byte(tc.catalog), tc.key)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %+v, %v; want %+v", tc.provider, got, err, tc.want)
		}
		if _, err := parseModels(tc.provider, []byte("unauthenticated"), tc.key); err == nil {
			t.Errorf("%s accepted empty catalog", tc.provider)
		}
	}
}

func TestAccountModelIntersection(t *testing.T) {
	t.Parallel()
	client := openAIClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.openai.com/v1/models" || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("model discovery used the wrong route or authentication")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.4-pro"},{"id":"available"},{"id":"not-in-cli"}]}`))}, nil
	}))
	models, err := accountModels(t.Context(), client, "fixture", []Model{
		{"unavailable", "Unavailable"},
		{"gpt-5.4-pro", "GPT-5.4 Pro"},
		{"available", "From the CLI"},
	})
	if err != nil || !slices.Equal(models, []Model{{"available", "From the CLI"}}) {
		t.Fatalf("account model picker: %+v, %v", models, err)
	}
	for _, tc := range []struct {
		status  int
		wantErr string
	}{
		{http.StatusUnauthorized, authDiagnostic},
		{http.StatusForbidden, authDiagnostic},
		{http.StatusInternalServerError, "could not read the OpenAI account model catalog"},
	} {
		client := openAIClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("sensitive upstream error"))}, nil
		}))
		_, err := accountModels(t.Context(), client, "fixture", []Model{{"available", "From the CLI"}})
		if err == nil || err.Error() != tc.wantErr {
			t.Errorf("status %d: err = %v, want %q", tc.status, err, tc.wantErr)
		}
	}

	// Direct OpenAI model discovery works when codex CLI is absent, filters
	// incompatible families (including -pro models that lack structured outputs),
	// and prefers flagship review aliases over -mini/-nano and dated snapshots.
	directEnv := Env{Path: t.TempDir(), OpenAIAPIKey: "fixture"}
	directClient := &Client{
		Env: directEnv,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.4-nano"},{"id":"gpt-5.4-mini"},{"id":"gpt-5.4-pro"},{"id":"gpt-5.4-pro-2026-03-05"},{"id":"gpt-5.4-2026-03-05"},{"id":"gpt-5.4"},{"id":"gpt-4.1-mini"},{"id":"gpt-4.1"},{"id":"gpt-4o-2024-05-13"},{"id":"gpt-4"},{"id":"o1-mini"},{"id":"o4-mini-deep-research"},{"id":"gpt-4o-realtime-preview"},{"id":"text-embedding-3-large"},{"id":"o3"},{"id":"whisper-1"}]}`))}, nil
		}),
	}
	direct, err := directClient.Models(t.Context(), t.TempDir(), "codex")
	wantDirect := []Model{
		{"gpt-5.4", "gpt-5.4"},
		{"o3", "o3"},
		{"gpt-4.1", "gpt-4.1"},
		{"gpt-5.4-mini", "gpt-5.4-mini"},
		{"gpt-4.1-mini", "gpt-4.1-mini"},
		{"gpt-5.4-nano", "gpt-5.4-nano"},
		{"gpt-5.4-2026-03-05", "gpt-5.4-2026-03-05"},
	}
	if err != nil || !slices.Equal(direct, wantDirect) {
		t.Fatalf("direct Models without codex binary = %+v, %v; want %+v", direct, err, wantDirect)
	}
	// When only gpt-5.4-pro and a dated gpt-5.4 snapshot exist, gpt-5.4-pro must
	// not become the default.
	clientDated := &Client{
		Env: directEnv,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.4-pro"},{"id":"gpt-5.4-2026-03-05"}]}`))}, nil
		}),
	}
	datedOnly, err := clientDated.Models(t.Context(), t.TempDir(), "codex")
	if err != nil || !slices.Equal(datedOnly, []Model{{"gpt-5.4-2026-03-05", "gpt-5.4-2026-03-05"}}) {
		t.Fatalf("dated-only Models = %+v, %v", datedOnly, err)
	}
}

func TestOpenAIReviewCatalogWithoutCLI(t *testing.T) {
	t.Parallel()
	got, err := filterOpenAIModels([]string{
		"gpt-6.2-sol", "gpt-6.3-astra", "gpt-6.3-astra-pro", "gpt-6-audio", "gpt-4.1",
	})
	want := []Model{{"gpt-6.3-astra", "gpt-6.3-astra"}, {"gpt-6.2-sol", "gpt-6.2-sol"}, {"gpt-4.1", "gpt-4.1"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("direct models = %+v, %v; want %+v", got, err, want)
	}
}

func TestCodexAPIKeyModelsFallbackOnIncompatibleCLI(t *testing.T) {
	t.Parallel()
	// Empty CLI-vs-account intersection still falls back to compatible account models.
	client := openAIClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.4"},{"id":"whisper-1"}]}`))}, nil
	}))
	models, err := accountModels(t.Context(), client, "fixture", []Model{{"legacy-only", "Legacy"}})
	if err != nil || !slices.Equal(models, []Model{{"gpt-5.4", "gpt-5.4"}}) {
		t.Fatalf("accountModels empty intersection fallback = %+v, %v", models, err)
	}
	clientEmpty := openAIClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"whisper-1"}]}`))}, nil
	}))
	if _, err := accountModels(t.Context(), clientEmpty, "fixture", []Model{{"legacy-only", "Legacy"}}); err == nil {
		t.Fatal("accountModels accepted catalog with no compatible models")
	}

	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX CLI fixture")
	}
	for _, tc := range []struct {
		name, script string
	}{
		{
			name:   "cli rejects debug models --bundled",
			script: "#!/bin/sh\necho 'error: unrecognized subcommand debug' >&2\nexit 2\n",
		},
		{
			name:   "cli outputs unparseable catalog",
			script: "#!/bin/sh\necho 'codex 0.1.0 help text'\n",
		},
		{
			name:   "cli bundled catalog has no account overlap",
			script: "#!/bin/sh\nprintf '%s' '{\"models\":[{\"slug\":\"stale-model\",\"visibility\":\"list\",\"supported_in_api\":true}]}'\n",
		},
		{
			name:   "stalled cli times out early and falls back to direct api",
			script: "#!/bin/sh\nsleep 30\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(tc.script), 0700); err != nil {
				t.Fatal(err)
			}
			c := &Client{
				BundledModelsTimeout: 150 * time.Millisecond,
				Env: Env{
					Path:         bin,
					OpenAIAPIKey: "fixture",
					TempDir:      t.TempDir(),
				},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != "https://api.openai.com/v1/models" || r.Header.Get("Authorization") != "Bearer fixture" {
						t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.4"},{"id":"gpt-4.1"},{"id":"gpt-5.4-pro"}]}`))}, nil
				}),
			}
			got, err := c.Models(t.Context(), t.TempDir(), "codex")
			want := []Model{{"gpt-5.4", "gpt-5.4"}, {"gpt-4.1", "gpt-4.1"}}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("Models(codex) = %+v, %v; want %+v", got, err, want)
			}
		})
	}

	t.Run("caller cancellation skips direct fallback", func(t *testing.T) {
		t.Parallel()
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nsleep 30\n"), 0700); err != nil {
			t.Fatal(err)
		}
		c := &Client{
			Env: Env{
				Path:         bin,
				OpenAIAPIKey: "fixture",
				TempDir:      t.TempDir(),
			},
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				t.Fatal("canceled caller should not fall back to OpenAI")
				return nil, errors.New("unexpected network call")
			}),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := c.Models(ctx, t.TempDir(), "codex"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("canceled Models(codex) err = %v, want context.DeadlineExceeded", err)
		}
	})
}
