package ai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/henvic/vendorseal/internal/review"
)

// codexProvider adapts the Codex CLI and direct OpenAI Responses API reviews.
type codexProvider struct{}

// Compile-time checks that codexProvider implements cliProvider and directReviewer.
var (
	_ cliProvider    = codexProvider{}
	_ directReviewer = codexProvider{}
)

// id returns the canonical provider ID and CLI binary name for Codex.
func (codexProvider) id() string { return "codex" }

// name returns the display name of the Codex provider.
func (codexProvider) name() string { return "Codex" }

// apiKey returns CodexAPIKey or OpenAIAPIKey from env, preferring CodexAPIKey.
func (codexProvider) apiKey(env Env) string {
	return cmp.Or(env.CodexAPIKey, env.OpenAIAPIKey)
}

// cliAuthWarning returns the warning shown when Codex runs via CLI login without an API key.
func (codexProvider) cliAuthWarning(Env) string {
	return "running via Codex CLI; your plan's usage limits and terms apply—use OPENAI_API_KEY or CODEX_API_KEY for CI and automated reviews"
}

// apiOnlyError reports that API-only mode requires OPENAI_API_KEY or CODEX_API_KEY.
func (codexProvider) apiOnlyError() error {
	return errors.New("codex requires OPENAI_API_KEY or CODEX_API_KEY in API-only mode (pass --allow-cli to run via CLI)")
}

// listModels returns selectable Codex models from the CLI catalog, intersected with or falling back to the OpenAI API when an API key is set.
func (p codexProvider) listModels(ctx context.Context, client *Client, dir string) ([]Model, error) {
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		if key := p.apiKey(client.env()); key != "" {
			return directOpenAIModels(ctx, client.httpClient(), key)
		}
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	if ws.key == "" {
		if err := linkCodexLogin(client.env(), dir, ws.home); err != nil {
			return nil, err
		}
	}
	env := append(ws.env, "CODEX_HOME="+filepath.Join(ws.home, ".codex"))
	args := []string{"debug", "models"}
	cmdCtx := ctx
	var cmdCancel context.CancelFunc
	if ws.key != "" {
		args = append(args, "--bundled")
		cmdCtx, cmdCancel = context.WithTimeout(ctx, client.bundledModelsTimeout())
	}
	out, err := commandOutput(cmdCtx, ws.cli, ws.work, env, args, nil, 8<<20)
	if cmdCancel != nil {
		cmdCancel()
	}
	if err != nil {
		if ws.key != "" && ctx.Err() == nil {
			return directOpenAIModels(ctx, client.httpClient(), ws.key)
		}
		return nil, err
	}
	models, err := p.parseModels(out, ws.key != "")
	if ws.key != "" {
		if err != nil {
			return directOpenAIModels(ctx, client.httpClient(), ws.key)
		}
		return accountModels(ctx, client.httpClient(), ws.key, models)
	}
	return models, err
}

// parseModels parses the JSON catalog emitted by "codex debug models", filtering by visibility and API support.
func (codexProvider) parseModels(out []byte, apiKey bool) ([]Model, error) {
	var catalog struct {
		Models []struct {
			Slug, Visibility string
			SupportedInAPI   *bool  `json:"supported_in_api"`
			Name             string `json:"display_name"`
		}
	}
	if err := json.Unmarshal(out, &catalog); err != nil {
		return nil, errors.New("invalid Codex model catalog")
	}
	var mc modelCollector
	for _, m := range catalog.Models {
		if m.Visibility == "list" && (!apiKey || m.SupportedInAPI == nil || *m.SupportedInAPI) {
			mc.add(m.Slug, m.Name)
		}
	}
	return mc.result()
}

// runDirectReview sends an API-key review directly to the OpenAI Responses API.
func (codexProvider) runDirectReview(ctx context.Context, client *Client, key string, selection *modelSelection, prompt []byte) ([]byte, error) {
	return runDirectCodex(ctx, key, selection, prompt, client.transport())
}

// runCLIReview executes a signed-in Codex CLI review in an isolated workspace.
func (p codexProvider) runCLIReview(ctx context.Context, client *Client, dir string, selection *modelSelection, prompt []byte) ([]byte, error) {
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	return runSignedInCodex(ctx, client.env(), ws.cli, dir, ws.home, ws.work, selection.requested, ws.env, prompt)
}

// directHTTPClient returns an HTTP client for direct provider API calls with redirects disabled and keep-alives off by default.
func directHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DisableKeepAlives = true
		transport = t
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// openAIClient returns an HTTP client configured for direct OpenAI API requests.
func openAIClient(transport http.RoundTripper) *http.Client {
	return directHTTPClient(transport)
}

// Limits for embedding batch file paths as a JSON Schema enum constraint.
const (
	maxSchemaFileEnums = 100
	maxSchemaEnumBytes = 8192
)

// schemaEnumPaths returns batchPaths when it fits within schema enum limits and contains no quotes, backslashes, or control characters.
func schemaEnumPaths(batchPaths []string) []string {
	if len(batchPaths) == 0 || len(batchPaths) > maxSchemaFileEnums {
		return nil
	}
	total := 0
	for _, p := range batchPaths {
		total += len(p)
		if total > maxSchemaEnumBytes || strings.ContainsAny(p, "\"\\") || strings.ContainsFunc(p, unicode.IsControl) {
			return nil
		}
	}
	return batchPaths
}

// findingsJSONSchema builds the JSON Schema for structured review findings output, including a "file" property for multi-file batches.
func findingsJSONSchema(batchPaths []string) map[string]any {
	properties := map[string]any{
		"side":    map[string]any{"type": "string", "enum": []string{"old", "new"}},
		"start":   map[string]any{"type": "integer"},
		"end":     map[string]any{"type": "integer"},
		"comment": map[string]any{"type": "string"},
		"redFlag": map[string]any{"type": "boolean"},
	}
	required := []string{"side", "start", "end", "comment", "redFlag"}
	if len(batchPaths) > 0 {
		fileSchema := map[string]any{"type": "string"}
		if enum := schemaEnumPaths(batchPaths); len(enum) > 0 {
			fileSchema["enum"] = enum
		}
		properties["file"] = fileSchema
		required = append([]string{"file"}, required...)
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"findings": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"properties":           properties,
					"required":             required,
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"findings"},
		"additionalProperties": false,
	}
}

// findingsResponseFormat wraps findingsJSONSchema in the OpenAI Responses API text format envelope.
func findingsResponseFormat(batchPaths []string) map[string]any {
	return map[string]any{
		"format": map[string]any{
			"type":   "json_schema",
			"name":   "vendorseal_findings",
			"strict": true,
			"schema": findingsJSONSchema(batchPaths),
		},
	}
}

// runDirectCodex sends API-key Codex reviews directly to the OpenAI Responses
// API with tools and storage disabled, without spawning the Codex CLI.
// https://developers.openai.com/api/reference/resources/responses/methods/create/
func runDirectCodex(ctx context.Context, key string, selection *modelSelection, prompt []byte, transport http.RoundTripper) ([]byte, error) {
	model := selection.requested
	if model == "" {
		return nil, InputError("select a model for Codex API-key reviews")
	}
	client := openAIClient(transport)
	body, err := json.Marshal(map[string]any{
		"model": model, "instructions": reviewInstructions, "input": string(prompt),
		"store": false, "tools": []any{}, "tool_choice": "none",
		"text": findingsResponseFormat(selection.batchPaths),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	reportRequest(ctx, len(prompt))
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not connect to the OpenAI review endpoint")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			return nil, errors.New(authDiagnostic)
		}
		var apiErr struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&apiErr)
		var detail string
		switch apiErr.Error.Code {
		case "model_not_found":
			detail = ": model not found or unavailable for this account"
		case "context_length_exceeded":
			detail = ": review input exceeds the model context limit"
		case "rate_limit_exceeded":
			detail = ": rate limit exceeded"
		case "insufficient_quota":
			detail = ": insufficient API quota"
		}
		status := http.StatusText(res.StatusCode)
		if status != "" {
			return nil, fmt.Errorf("OpenAI review request failed (HTTP %d %s)%s", res.StatusCode, status, detail)
		}
		return nil, fmt.Errorf("OpenAI review request failed (HTTP %d)%s", res.StatusCode, detail)
	}
	// The response may also contain reasoning. Extract only assistant text.
	var response struct {
		Status            string `json:"status"`
		Model             string `json:"model"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output []struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		} `json:"output"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4*outputLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not read the OpenAI review response")
	}
	if len(data) > 4*outputLimit || json.Unmarshal(data, &response) != nil {
		return nil, errors.New("invalid OpenAI review response")
	}
	if response.Status == "incomplete" {
		if response.IncompleteDetails != nil {
			switch response.IncompleteDetails.Reason {
			case "max_output_tokens":
				return nil, errors.New("incomplete OpenAI review response (output token limit reached)")
			case "content_filter":
				return nil, errors.New("incomplete OpenAI review response (filtered by provider)")
			}
		}
		return nil, errors.New("incomplete OpenAI review response")
	}
	if response.Status != "completed" {
		return nil, errors.New("invalid OpenAI review response")
	}
	var out bytes.Buffer
	for _, item := range response.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" {
			return nil, errors.New("unexpected OpenAI review output type")
		}
		for _, part := range item.Content {
			if part.Type == "refusal" {
				return nil, errors.New("OpenAI refused the review request")
			}
			if part.Type != "output_text" || out.Len()+len(part.Text) > outputLimit {
				return nil, errors.New("unexpected OpenAI review message")
			}
			out.WriteString(part.Text)
		}
	}
	if out.Len() == 0 {
		return nil, errors.New("OpenAI returned an empty review")
	}
	if review.ValidModel(response.Model) {
		selection.reported = response.Model
	}
	return out.Bytes(), nil
}
