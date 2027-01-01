package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// Anthropic Messages API version header and per-review output token limit.
const (
	anthropicAPIVersion = "2023-06-01"
	anthropicMaxTokens  = 64000
)

// directAnthropicModels fetches selectable models from the Anthropic account catalog.
func directAnthropicModels(ctx context.Context, client *http.Client, key string) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/v1/models?limit=100", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", anthropicAPIVersion)
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not connect to the Anthropic model catalog")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, errors.New(authDiagnostic)
	}
	var list struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list) != nil {
		return nil, errors.New("could not read the Anthropic account model catalog")
	}
	seen := make(map[string]bool, len(list.Data))
	var models []Model
	for _, item := range list.Data {
		if !review.ValidModel(item.ID) || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		name := strings.TrimSpace(display.Text(item.DisplayName))
		if name == "" {
			name = item.ID
		}
		models = append(models, Model{ID: item.ID, Name: name})
	}
	if len(models) == 0 {
		return nil, errors.New("no compatible models found in the Anthropic account catalog")
	}
	return models, nil
}

// runDirectAnthropic sends API-key Claude reviews directly to the Anthropic
// Messages API with no tools enabled and structured JSON schema output.
func runDirectAnthropic(ctx context.Context, key string, selection *modelSelection, prompt []byte, transport http.RoundTripper) ([]byte, error) {
	model := selection.requested
	if model == "" {
		return nil, InputError("select a model for Anthropic API-key reviews")
	}
	client := directHTTPClient(transport)
	body, err := json.Marshal(map[string]any{
		"model":      model,
		"max_tokens": anthropicMaxTokens,
		"system":     reviewInstructions,
		"messages": []map[string]string{
			{"role": "user", "content": string(prompt)},
		},
		"output_config": map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"schema": findingsJSONSchema(selection.batchPaths),
			},
		},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", anthropicAPIVersion)
	reportRequest(ctx, len(prompt))
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not connect to the Anthropic review endpoint")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			return nil, errors.New(authDiagnostic)
		}
		var apiErr struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&apiErr)
		var detail string
		switch apiErr.Error.Type {
		case "authentication_error", "permission_error":
			return nil, errors.New(authDiagnostic)
		case "not_found_error":
			detail = ": model not found or unavailable for this account"
		case "request_too_large":
			detail = ": review input exceeds the model context limit"
		case "rate_limit_error":
			detail = ": rate limit exceeded"
		case "overloaded_error":
			detail = ": provider temporarily overloaded"
		}
		status := http.StatusText(res.StatusCode)
		if status != "" {
			return nil, fmt.Errorf("the Anthropic review request failed (HTTP %d %s)%s", res.StatusCode, status, detail)
		}
		return nil, fmt.Errorf("the Anthropic review request failed (HTTP %d)%s", res.StatusCode, detail)
	}
	var response struct {
		Type       string `json:"type"`
		Role       string `json:"role"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4*outputLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not read the Anthropic review response")
	}
	if len(data) > 4*outputLimit || json.Unmarshal(data, &response) != nil {
		return nil, errors.New("invalid Anthropic review response")
	}
	if response.Type != "message" || response.Role != "assistant" {
		return nil, errors.New("invalid Anthropic review response")
	}
	switch response.StopReason {
	case "end_turn", "stop_sequence":
	case "max_tokens":
		return nil, errors.New("incomplete Anthropic review response (output token limit reached)")
	case "refusal":
		return nil, errors.New("the Anthropic API refused the review request")
	default:
		return nil, errors.New("incomplete Anthropic review response")
	}
	var out bytes.Buffer
	for _, block := range response.Content {
		if block.Type == "thinking" || block.Type == "redacted_thinking" {
			continue
		}
		if block.Type != "text" {
			return nil, errors.New("unexpected Anthropic review output type")
		}
		if out.Len()+len(block.Text) > outputLimit {
			return nil, errors.New("unexpected Anthropic review message")
		}
		out.WriteString(block.Text)
	}
	if out.Len() == 0 {
		return nil, errors.New("the Anthropic API returned an empty review")
	}
	if review.ValidModel(response.Model) {
		selection.reported = response.Model
	}
	return out.Bytes(), nil
}
