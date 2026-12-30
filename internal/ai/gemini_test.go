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

func TestGeminiDirectAPI(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, body string
		status            int
		wantOut, wantErr  string
	}{
		{
			name:    "model text",
			model:   "gemini-2.5-pro",
			body:    `{"modelVersion":"gemini-2.5-pro-001","candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"{\"findings\":[]}"}]}}]}`,
			status:  200,
			wantOut: `{"findings":[]}`,
		},
		{
			name:    "skips thought parts",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"thought":true,"text":"internal reasoning"},{"text":"{\"findings\":[]}"}]}}]}`,
			status:  200,
			wantOut: `{"findings":[]}`,
		},
		{
			name:    "rejects function call",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"functionCall":{"name":"shell","args":{"cmd":"malicious"}}}]}}]}`,
			status:  200,
			wantErr: "unexpected Gemini review output type",
		},
		{
			name:    "rejects prompt block",
			model:   "gemini-2.5-pro",
			body:    `{"promptFeedback":{"blockReason":"SAFETY"}}`,
			status:  200,
			wantErr: "the Gemini API blocked the review request",
		},
		{
			name:    "rejects missing finish reason",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"findings\":[]}"}]}}]}`,
			status:  200,
			wantErr: "incomplete Gemini review response",
		},
		{
			name:    "rejects empty finish reason",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"","content":{"role":"model","parts":[{"text":"{\"findings\":[]}"}]}}]}`,
			status:  200,
			wantErr: "incomplete Gemini review response",
		},
		{
			name:    "rejects unspecified finish reason",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED","content":{"role":"model","parts":[{"text":"{\"findings\":[]}"}]}}]}`,
			status:  200,
			wantErr: "incomplete Gemini review response",
		},
		{
			name:    "rejects max tokens",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"MAX_TOKENS","content":{"role":"model","parts":[{"text":"{\"findings\":["}]}}]}`,
			status:  200,
			wantErr: "incomplete Gemini review response (output token limit reached)",
		},
		{
			name:    "rejects safety filter",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"SAFETY","content":{"role":"model","parts":[]}}]}`,
			status:  200,
			wantErr: "incomplete Gemini review response (filtered by provider)",
		},
		{
			name:    "unauthorized uses auth diagnostic",
			model:   "gemini-2.5-pro",
			body:    `{"error":{"status":"UNAUTHENTICATED","message":"sensitive key info"}}`,
			status:  401,
			wantErr: authDiagnostic,
		},
		{
			name:    "maps safe error status while hiding message",
			model:   "gemini-2.5-pro",
			body:    `{"error":{"status":"NOT_FOUND","message":"sensitive account info"}}`,
			status:  404,
			wantErr: "the Gemini review request failed (HTTP 404 Not Found): model not found or unavailable for this account",
		},
		{
			name:    "rejects oversized text",
			model:   "gemini-2.5-pro",
			body:    `{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"` + strings.Repeat("x", outputLimit+1) + `"}]}}]}`,
			status:  200,
			wantErr: "unexpected Gemini review message",
		},
		{
			name:    "refuses redirect",
			model:   "gemini-2.5-pro",
			status:  307,
			wantErr: "HTTP 307",
		},
		{
			name:    "requires explicit model",
			model:   "",
			body:    `{}`,
			status:  200,
			wantErr: "select a model for Gemini API-key reviews",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				wantURL := "https://generativelanguage.googleapis.com/v1beta/models/" + test.model + ":generateContent"
				if r.URL.String() != wantURL || r.Method != http.MethodPost || r.Header.Get("x-goog-api-key") != "test-key" || r.URL.RawQuery != "" {
					t.Errorf("unexpected destination or headers for %s %s", r.Method, r.URL)
				}
				var req struct {
					SystemInstruction struct {
						Parts []struct{ Text string } `json:"parts"`
					} `json:"systemInstruction"`
					Contents []struct {
						Role  string                  `json:"role"`
						Parts []struct{ Text string } `json:"parts"`
					} `json:"contents"`
					Tools            []any `json:"tools"`
					GenerationConfig struct {
						MaxOutputTokens  *int   `json:"maxOutputTokens"`
						ResponseMimeType string `json:"responseMimeType"`
						ResponseSchema   struct {
							Type       string `json:"type"`
							Properties struct {
								Findings struct {
									Type  string `json:"type"`
									Items struct {
										Type       string                     `json:"type"`
										Properties map[string]json.RawMessage `json:"properties"`
										Required   []string                   `json:"required"`
									} `json:"items"`
								} `json:"findings"`
							} `json:"properties"`
						} `json:"responseSchema"`
					} `json:"generationConfig"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if len(req.SystemInstruction.Parts) != 1 || req.SystemInstruction.Parts[0].Text != reviewInstructions {
					t.Errorf("unexpected systemInstruction: %+v", req.SystemInstruction)
				}
				if len(req.Contents) != 1 || req.Contents[0].Role != "user" || len(req.Contents[0].Parts) != 1 || req.Contents[0].Parts[0].Text != "test supplied diff" {
					t.Errorf("unexpected contents: %+v", req.Contents)
				}
				if len(req.Tools) != 0 || req.GenerationConfig.ResponseMimeType != "application/json" || req.GenerationConfig.MaxOutputTokens != nil {
					t.Errorf("unexpected generationConfig: %+v", req.GenerationConfig)
				}
				schema := req.GenerationConfig.ResponseSchema
				items := schema.Properties.Findings.Items
				if schema.Type != "OBJECT" || schema.Properties.Findings.Type != "ARRAY" || items.Type != "OBJECT" ||
					items.Properties["file"] != nil || !slices.Equal(items.Required, []string{"side", "start", "end", "comment", "redFlag"}) {
					t.Errorf("unexpected Gemini schema: %+v", schema)
				}
				return &http.Response{StatusCode: test.status, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			selection := modelSelection{requested: test.model}
			out, err := runDirectGemini(t.Context(), "test-key", &selection, []byte("test supplied diff"), transport)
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
			if string(out) != test.wantOut || calls.Load() != 1 {
				t.Fatalf("out=%q model=%q calls=%d", out, selection.name(), calls.Load())
			}
		})
	}
}

func TestGeminiDirectAPICancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	})
	_, err := runDirectGemini(ctx, "test-key", &modelSelection{requested: "gemini-2.5-pro"}, []byte("diff"), transport)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestGeminiDirectAPIWithoutCLI(t *testing.T) {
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
			Path:         t.TempDir(),
			GeminiAPIKey: "gemini-fixture-key",
		},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("x-goog-api-key") != "gemini-fixture-key" {
				t.Errorf("wrong x-goog-api-key: %q", req.Header.Get("x-goog-api-key"))
			}
			if req.Method == http.MethodGet && req.URL.String() == "https://generativelanguage.googleapis.com/v1beta/models?pageSize=200" {
				const catalog = `{"models":[
				{"name":"models/gemini-2.5-flash-lite","displayName":"Gemini 2.5 Flash-Lite","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-flash","displayName":"Gemini 2.5 Flash","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-pro-preview-05-06","displayName":"Gemini 2.5 Pro Preview","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-flash-image","displayName":"Gemini 2.5 Flash Image","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-flash-tts","displayName":"Gemini 2.5 Flash TTS","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemma-3-27b-it","displayName":"Gemma 3","supportedGenerationMethods":["generateContent"]},
				{"name":"models/text-embedding-004","displayName":"Embedding","supportedGenerationMethods":["embedContent"]},
				{"name":"models/gemini-2.0-flash","displayName":"Gemini 2.0 Flash","supportedGenerationMethods":["generateContent"]}
			]}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(catalog))}, nil
			}
			if req.Method == http.MethodPost && req.URL.String() == "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent" {
				var payload map[string]any
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				userText := payload["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
				msgText := `{"findings":[{"side":"new","start":2,"end":2,"comment":"Constant changed.","redFlag":false}]}`
				if strings.Contains(userText, `"files"`) {
					msgText = `{"findings":[{"file":"example.org/dep/dep.go","side":"new","start":2,"end":2,"comment":"Constant changed.","redFlag":false}]}`
				}
				body, _ := json.Marshal(map[string]any{
					"modelVersion": "gemini-2.5-pro-001",
					"candidates": []map[string]any{{
						"finishReason": "STOP",
						"content": map[string]any{
							"role":  "model",
							"parts": []map[string]any{{"text": msgText}},
						},
					}},
				})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			return nil, errors.New("unexpected request: " + req.Method + " " + req.URL.String())
		})}

	models, err := client.Models(t.Context(), dir, "gemini")
	wantModels := []Model{
		{ID: "gemini-2.5-pro", Name: "Gemini 2.5 Pro"},
		{ID: "gemini-2.5-flash", Name: "Gemini 2.5 Flash"},
		{ID: "gemini-2.5-flash-lite", Name: "Gemini 2.5 Flash-Lite"},
		{ID: "gemini-2.5-pro-preview-05-06", Name: "Gemini 2.5 Pro Preview"},
		{ID: "gemini-2.0-flash", Name: "Gemini 2.0 Flash"},
	}
	if err != nil || !slices.Equal(models, wantModels) {
		t.Fatalf("Models(gemini) = %+v, %v; want %+v", models, err, wantModels)
	}

	notes, used, err := client.ReviewFile(t.Context(), dir, Options{Provider: "gemini", Model: "gemini-2.5-pro"}, c, v, nil)
	if err != nil || used != "gemini-2.5-pro-001" || len(notes) != 1 || notes[0].Tool != "agy" || notes[0].Comment != "Constant changed." {
		t.Fatalf("ReviewFile(gemini) = %+v, used=%q, err=%v", notes, used, err)
	}

	var b Batch
	if _, err := b.Append(0, c, v, nil); err != nil {
		t.Fatal(err)
	}
	batchNotes, used, err := client.ReviewBatch(t.Context(), dir, Options{Provider: "gemini", Model: "gemini-2.5-pro"}, b)
	if err != nil || used != "gemini-2.5-pro-001" || len(batchNotes[0]) != 1 || batchNotes[0][0].Tool != "agy" {
		t.Fatalf("ReviewBatch(gemini) = %+v, used=%q, err=%v", batchNotes, used, err)
	}
}
