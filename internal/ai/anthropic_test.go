package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestAnthropicDirectAPI(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, body string
		status            int
		wantOut, wantErr  string
		wantMaxTokens     int
	}{
		{
			name:          "assistant text",
			model:         "claude-sonnet-4-6",
			body:          `{"type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"{\"findings\":[]}"}]}`,
			status:        200,
			wantOut:       `{"findings":[]}`,
			wantMaxTokens: 64000,
		},
		{
			name:          "ignores thinking blocks",
			model:         "claude-sonnet-4-6",
			body:          `{"type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"thinking","text":"hidden"},{"type":"redacted_thinking","text":"hidden"},{"type":"text","text":"{\"findings\":[]}"}]}`,
			status:        200,
			wantOut:       `{"findings":[]}`,
			wantMaxTokens: 64000,
		},
		{
			name:    "rejects tool use",
			model:   "claude-sonnet-4-6",
			body:    `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"tool_use","text":"malicious"}]}`,
			status:  200,
			wantErr: "unexpected Anthropic review output type",
		},
		{
			name:    "rejects max tokens truncation",
			model:   "claude-sonnet-4-6",
			body:    `{"type":"message","role":"assistant","stop_reason":"max_tokens","content":[{"type":"text","text":"{\"findings\":["}]}`,
			status:  200,
			wantErr: "incomplete Anthropic review response (output token limit reached)",
		},
		{
			name:    "reports refusal cleanly",
			model:   "claude-sonnet-4-6",
			body:    `{"type":"message","role":"assistant","stop_reason":"refusal","content":[]}`,
			status:  200,
			wantErr: "the Anthropic API refused the review request",
		},
		{
			name:    "unauthorized uses auth diagnostic",
			model:   "claude-sonnet-4-6",
			body:    `{"error":{"type":"authentication_error","message":"sensitive key info"}}`,
			status:  401,
			wantErr: authDiagnostic,
		},
		{
			name:    "maps safe error type while hiding message",
			model:   "claude-sonnet-4-6",
			body:    `{"error":{"type":"not_found_error","message":"sensitive account info"}}`,
			status:  404,
			wantErr: "the Anthropic review request failed (HTTP 404 Not Found): model not found or unavailable for this account",
		},
		{
			name:    "rejects oversized text",
			model:   "claude-sonnet-4-6",
			body:    `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"` + strings.Repeat("x", outputLimit+1) + `"}]}`,
			status:  200,
			wantErr: "unexpected Anthropic review message",
		},
		{
			name:    "refuses redirect",
			model:   "claude-sonnet-4-6",
			status:  307,
			wantErr: "HTTP 307",
		},
		{
			name:    "requires explicit model",
			model:   "",
			body:    `{}`,
			status:  200,
			wantErr: "select a model for Anthropic API-key reviews",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if r.URL.String() != "https://api.anthropic.com/v1/messages" || r.Method != http.MethodPost ||
					r.Header.Get("x-api-key") != "test-key" || r.Header.Get("anthropic-version") != anthropicAPIVersion {
					t.Errorf("unexpected destination or headers for %s %s", r.Method, r.URL)
				}
				var req struct {
					Model     string `json:"model"`
					MaxTokens int    `json:"max_tokens"`
					System    string `json:"system"`
					Tools     []any  `json:"tools"`
					Messages  []struct {
						Role, Content string
					} `json:"messages"`
					OutputConfig struct {
						Format struct {
							Type   string `json:"type"`
							Schema struct {
								Properties struct {
									Findings struct {
										Items struct {
											Properties           map[string]json.RawMessage `json:"properties"`
											Required             []string                   `json:"required"`
											AdditionalProperties *bool                      `json:"additionalProperties"`
										} `json:"items"`
									} `json:"findings"`
								} `json:"properties"`
							} `json:"schema"`
						} `json:"format"`
					} `json:"output_config"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if req.Model != test.model || req.System != reviewInstructions || len(req.Messages) != 1 || req.Messages[0].Role != "user" || req.Messages[0].Content != "test supplied diff" {
					t.Errorf("unexpected prompt payload: %+v", req)
				}
				if len(req.Tools) != 0 {
					t.Errorf("expected no tools, got %v", req.Tools)
				}
				if test.wantMaxTokens != 0 && req.MaxTokens != test.wantMaxTokens {
					t.Errorf("max_tokens = %d, want %d", req.MaxTokens, test.wantMaxTokens)
				}
				fmtSpec := req.OutputConfig.Format
				items := fmtSpec.Schema.Properties.Findings.Items
				if fmtSpec.Type != "json_schema" || items.AdditionalProperties == nil || *items.AdditionalProperties ||
					items.Properties["file"] != nil || !slices.Equal(items.Required, []string{"side", "start", "end", "comment", "redFlag"}) {
					t.Errorf("unexpected output_config schema: %+v", fmtSpec)
				}
				return &http.Response{StatusCode: test.status, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			selection := modelSelection{requested: test.model}
			out, err := runDirectAnthropic(t.Context(), "test-key", &selection, []byte("test supplied diff"), transport)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) || strings.Contains(err.Error(), "sensitive") || strings.Contains(err.Error(), "malicious") {
					t.Fatalf("err = %v, want substring %q", err, test.wantErr)
				}
				if test.model == "" {
					var inputErr InputError
					if !errors.As(err, &inputErr) || calls.Load() != 0 {
						t.Fatalf("empty model should return InputError without network calls: err=%v calls=%d", err, calls.Load())
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(out) != test.wantOut || selection.name() != test.model || calls.Load() != 1 {
				t.Fatalf("out=%q model=%q calls=%d", out, selection.name(), calls.Load())
			}
		})
	}
}

func TestAnthropicDirectAPICancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	})
	_, err := runDirectAnthropic(ctx, "test-key", &modelSelection{requested: "claude-sonnet-4-6"}, []byte("diff"), transport)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestAnthropicDirectAPIWithoutCLI(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst V = 1\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst V = 2\n")
	r, err := review.Open(t.Context(), dir, review.Options{Base: base, Env: testReviewEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := r.Changes[0]
	v, err := r.File(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}

	client := &Client{
		Env: Env{
			Path:            t.TempDir(),
			AnthropicAPIKey: "sk-ant-fixture",
		},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("x-api-key") != "sk-ant-fixture" {
				t.Errorf("wrong x-api-key: %q", req.Header.Get("x-api-key"))
			}
			if req.Method == http.MethodGet && req.URL.String() == "https://api.anthropic.com/v1/models?limit=100" {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-sonnet-4-6","display_name":"Claude Sonnet 4.6"},{"id":"--invalid","display_name":"Bad"},{"id":"claude-haiku-4-5","display_name":""}]}`))}, nil
			}
			if req.Method == http.MethodPost && req.URL.String() == "https://api.anthropic.com/v1/messages" {
				var payload map[string]any
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				// Return batch or single-file findings based on schema properties.
				msgText := `{"findings":[{"side":"new","start":2,"end":2,"comment":"Constant changed.","redFlag":false}]}`
				if strings.Contains(payload["messages"].([]any)[0].(map[string]any)["content"].(string), `"files"`) {
					msgText = `{"findings":[{"file":"example.org/dep/dep.go","side":"new","start":2,"end":2,"comment":"Constant changed.","redFlag":false}]}`
				}
				body, _ := json.Marshal(map[string]any{
					"type": "message", "role": "assistant", "model": "claude-sonnet-4-6-20260301", "stop_reason": "end_turn",
					"content": []map[string]string{{"type": "text", "text": msgText}},
				})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			return nil, errors.New("unexpected request: " + req.Method + " " + req.URL.String())
		})}

	models, err := client.Models(t.Context(), dir, "anthropic")
	wantModels := []Model{
		{ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"},
		{ID: "claude-haiku-4-5", Name: "claude-haiku-4-5"},
	}
	if err != nil || !slices.Equal(models, wantModels) {
		t.Fatalf("Models(anthropic) = %+v, %v; want %+v", models, err, wantModels)
	}

	notes, used, err := client.ReviewFile(t.Context(), dir, Options{Provider: "anthropic", Model: "claude-sonnet-4-6"}, c, v, nil)
	if err != nil || used != "claude-sonnet-4-6-20260301" || len(notes) != 1 || notes[0].Tool != "claude" || notes[0].Comment != "Constant changed." {
		t.Fatalf("ReviewFile(anthropic) = %+v, used=%q, err=%v", notes, used, err)
	}

	var b Batch
	if _, err := b.Append(0, c, v, nil); err != nil {
		t.Fatal(err)
	}
	batchNotes, used, err := client.ReviewBatch(t.Context(), dir, Options{Provider: "anthropic", Model: "claude-sonnet-4-6"}, b)
	if err != nil || used != "claude-sonnet-4-6-20260301" || len(batchNotes[0]) != 1 || batchNotes[0][0].Tool != "claude" {
		t.Fatalf("ReviewBatch(anthropic) = %+v, used=%q, err=%v", batchNotes, used, err)
	}
}
