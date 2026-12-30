package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCodexDirectAPI(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, body string
		status            int
		wantOut, wantErr  string
	}{
		{
			name:    "assistant text",
			model:   "gpt-test",
			body:    `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"findings\":[]}"}]}]}`,
			status:  200,
			wantOut: `{"findings":[]}`,
		},
		{
			name:    "ignores reasoning item",
			model:   "gpt-test",
			body:    `{"status":"completed","output":[{"type":"reasoning","content":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}]}`,
			status:  200,
			wantOut: "Hello",
		},
		{
			name:    "ignores invalid reported model",
			model:   "gpt-test",
			body:    `{"status":"completed","model":"--invalid","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}]}`,
			status:  200,
			wantOut: "Hello",
		},
		{
			name:    "rejects tool call",
			model:   "gpt-test",
			body:    `{"status":"completed","output":[{"type":"function_call","name":"shell","arguments":"malicious"}]}`,
			status:  200,
			wantErr: "unexpected OpenAI review output type",
		},
		{
			name:    "rejects incomplete response (generic)",
			model:   "gpt-test",
			body:    `{"status":"incomplete","output":[]}`,
			status:  200,
			wantErr: "incomplete OpenAI review response",
		},
		{
			name:    "rejects incomplete response (max output tokens)",
			model:   "gpt-test",
			body:    `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`,
			status:  200,
			wantErr: "incomplete OpenAI review response (output token limit reached)",
		},
		{
			name:    "rejects incomplete response (content filter)",
			model:   "gpt-test",
			body:    `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}`,
			status:  200,
			wantErr: "incomplete OpenAI review response (filtered by provider)",
		},
		{
			name:    "reports refusal cleanly",
			model:   "gpt-test",
			body:    `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","text":"cannot comply"}]}]}`,
			status:  200,
			wantErr: "OpenAI refused the review request",
		},
		{
			name:    "unauthorized uses auth diagnostic",
			model:   "gpt-test",
			body:    `{"error":{"message":"sensitive key info"}}`,
			status:  401,
			wantErr: authDiagnostic,
		},
		{
			name:    "maps safe error code while hiding message",
			model:   "gpt-test",
			body:    `{"error":{"code":"model_not_found","message":"sensitive account info"}}`,
			status:  404,
			wantErr: "OpenAI review request failed (HTTP 404 Not Found): model not found or unavailable for this account",
		},
		{
			name:    "rejects oversized text",
			model:   "gpt-test",
			body:    `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + strings.Repeat("x", outputLimit+1) + `"}]}]}`,
			status:  200,
			wantErr: "unexpected OpenAI review message",
		},
		{
			name:    "refuses redirect",
			model:   "gpt-test",
			status:  307,
			wantErr: "HTTP 307",
		},
		{
			name:    "rate limit hides upstream body",
			model:   "gpt-test",
			body:    `"sensitive diagnostic text"`,
			status:  429,
			wantErr: "OpenAI review request failed (HTTP 429 Too Many Requests)",
		},
		{
			name:    "requires explicit model",
			model:   "",
			body:    `{}`,
			status:  200,
			wantErr: "select a model for Codex API-key reviews",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if r.URL.String() != "https://api.openai.com/v1/responses" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Errorf("unexpected destination or authorization for %s %s", r.Method, r.URL)
				}
				var req struct {
					Model, Input, Instructions string
					ToolChoice                 string `json:"tool_choice"`
					MaxTokens                  *int   `json:"max_output_tokens"`
					Tools                      []json.RawMessage
					Store                      *bool
					Text                       struct {
						Format struct {
							Type   string `json:"type"`
							Name   string `json:"name"`
							Strict bool   `json:"strict"`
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
					} `json:"text"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if req.Input != "test supplied diff" || req.Instructions != reviewInstructions || req.Model != test.model {
					t.Errorf("unexpected review model or prompt: model=%q", req.Model)
				}
				if req.Tools == nil || len(req.Tools) != 0 || req.ToolChoice != "none" || req.Store == nil || *req.Store || req.MaxTokens != nil {
					t.Errorf("unexpected upstream review settings: %+v", req)
				}
				fmtSpec := req.Text.Format
				items := fmtSpec.Schema.Properties.Findings.Items
				if fmtSpec.Type != "json_schema" || fmtSpec.Name != "vendorseal_findings" || !fmtSpec.Strict ||
					items.AdditionalProperties == nil || *items.AdditionalProperties ||
					items.Properties["file"] != nil || !slices.Equal(items.Required, []string{"side", "start", "end", "comment", "redFlag"}) {
					t.Errorf("unexpected single-file schema: %+v", fmtSpec)
				}
				return &http.Response{StatusCode: test.status, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			selection := modelSelection{requested: test.model}
			out, err := runDirectCodex(t.Context(), "test-key", &selection, []byte("test supplied diff"), transport)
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

func TestCodexDirectAPICancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	})
	_, err := runDirectCodex(ctx, "test-key", &modelSelection{requested: "gpt-test"}, []byte("diff"), transport)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestCodexDirectAPIWithoutCLI(t *testing.T) {
	t.Parallel()
	var authHeader, gotModel string
	client := &Client{
		// Empty PATH guarantees the codex CLI is not installed or spawned.
		Env: Env{
			Path:         t.TempDir(),
			OpenAIAPIKey: "openai-key",
			CodexAPIKey:  "codex-key",
		},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			authHeader = r.Header.Get("Authorization")
			var req struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			gotModel = req.Model
			reply := `{"status":"completed","model":"gpt-resolved","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"findings\":[{\"side\":\"new\",\"start\":14,\"end\":14,\"comment\":\"Direct API observation.\"}]}"}]}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
		}),
	}

	c := review.Change{Path: "vendor/example.org/pkg/file.go", Status: "M"}
	v := review.View{Patch: testrepo.Patch, PatchID: review.PatchID(testrepo.Patch)}
	got, used, err := client.ReviewFile(t.Context(), t.TempDir(), Options{Provider: "codex", Model: "gpt-direct"}, c, v, nil)
	if err != nil {
		t.Fatalf("ReviewFile without codex binary: %v", err)
	}
	if authHeader != "Bearer codex-key" || gotModel != "gpt-direct" || used != "gpt-resolved" {
		t.Fatalf("unexpected key or model, requested=%q used=%q", gotModel, used)
	}
	if len(got) != 1 || got[0].Tool != "codex" || got[0].Model != "gpt-resolved" || got[0].ModelAlias != gotModel || got[0].Start != 14 {
		t.Fatalf("findings = %+v", got)
	}
}

func TestCodexDirectBatch(t *testing.T) {
	t.Parallel()
	client := &Client{
		Env: Env{
			Path:         t.TempDir(),
			OpenAIAPIKey: "fixture",
		},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct {
				Input string
				Text  struct {
					Format struct {
						Strict bool `json:"strict"`
						Schema struct {
							Properties struct {
								Findings struct {
									Items struct {
										Properties struct {
											File struct {
												Type string   `json:"type"`
												Enum []string `json:"enum"`
											} `json:"file"`
										} `json:"properties"`
										Required []string `json:"required"`
									} `json:"items"`
								} `json:"findings"`
							} `json:"properties"`
						} `json:"schema"`
					} `json:"format"`
				} `json:"text"`
			}
			if r.Header.Get("Authorization") != "Bearer fixture" || json.NewDecoder(r.Body).Decode(&req) != nil || !strings.Contains(req.Input, `"path":"example.org/pkg/file.go"`) {
				t.Fatal("missing OpenAI key or batch file path")
			}
			items := req.Text.Format.Schema.Properties.Findings.Items
			if !req.Text.Format.Strict || items.Properties.File.Type != "string" ||
				!slices.Equal(items.Properties.File.Enum, []string{"example.org/pkg/file.go"}) ||
				!slices.Contains(items.Required, "file") {
				t.Fatalf("unexpected batch schema: %+v", req.Text.Format)
			}
			reply := `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"findings\":[{\"file\":\"example.org/pkg/file.go\",\"side\":\"new\",\"start\":14,\"end\":14,\"comment\":\"Batch observation.\",\"redFlag\":false}]}"}]}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
		})}
	var batch Batch
	c := review.Change{Path: "vendor/example.org/pkg/file.go", Status: "M"}
	v := review.View{Patch: testrepo.Patch, PatchID: review.PatchID(testrepo.Patch)}
	if _, err := batch.Append(7, c, v, nil); err != nil {
		t.Fatal(err)
	}
	notes, used, err := client.ReviewBatch(t.Context(), t.TempDir(), Options{Provider: "codex", Model: "gpt-direct"}, batch)
	if err != nil || used != "gpt-direct" || len(notes[7]) != 1 || notes[7][0].Patch != v.PatchID {
		t.Fatalf("batch findings = %+v, model = %q, err = %v", notes, used, err)
	}

	// Oversized file lists omit the schema enum while keeping "file" required.
	many := make([]string, maxSchemaFileEnums+1)
	for i := range many {
		many[i] = fmt.Sprintf("example.org/pkg/f%d.go", i)
	}
	raw, err := json.Marshal(findingsResponseFormat(many))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"f0.go"`) || !strings.Contains(string(raw), `"file":{"type":"string"}`) {
		t.Fatalf("large batch schema should omit file enum: %s", raw)
	}
	// Paths with characters that strict schema enums reject fall back cleanly.
	for _, unsafe := range [][]string{
		{`example.org/pkg/"quoted".go`},
		{"example.org/pkg/line\nbreak.go"},
	} {
		raw, err := json.Marshal(findingsResponseFormat(unsafe))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"enum":["example.org`) || !strings.Contains(string(raw), `"file":{"type":"string"}`) {
			t.Fatalf("unsafe path %v should omit file enum: %s", unsafe, raw)
		}
	}
}
