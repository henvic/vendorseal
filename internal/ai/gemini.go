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
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// agyProvider adapts the Google Antigravity CLI and direct Gemini API-key reviews.
type agyProvider struct{}

// Compile-time checks that agyProvider implements cliProvider and directReviewer.
var (
	_ cliProvider    = agyProvider{}
	_ directReviewer = agyProvider{}
)

// id returns the canonical provider ID and CLI binary name for Google Antigravity.
func (agyProvider) id() string { return "agy" }

// name returns the display name of the Google Antigravity provider.
func (agyProvider) name() string { return "Google Antigravity" }

// apiKey returns GeminiAPIKey from env, if set.
func (agyProvider) apiKey(env Env) string { return env.GeminiAPIKey }

// cliAuthWarning returns the warning shown when Google Antigravity runs via CLI login without GEMINI_API_KEY.
func (agyProvider) cliAuthWarning(Env) string {
	return "running via Google Antigravity CLI; your plan's usage limits and terms apply—use GEMINI_API_KEY for CI and automated reviews"
}

// apiOnlyError reports that API-only mode requires GEMINI_API_KEY.
func (agyProvider) apiOnlyError() error {
	return errors.New("agy requires GEMINI_API_KEY in API-only mode (pass --allow-cli to run via CLI)")
}

// listModels returns selectable models from the Gemini API when GEMINI_API_KEY is set, or from "agy models" in an isolated workspace.
func (p agyProvider) listModels(ctx context.Context, client *Client, dir string) ([]Model, error) {
	if key := p.apiKey(client.env()); key != "" {
		return directGeminiModels(ctx, client.httpClient(), key)
	}
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	env, err := agentLoginEnv(client.env(), dir, ws.home, p.id(), ws.env)
	if err != nil {
		return nil, err
	}
	out, err := commandOutput(ctx, ws.cli, ws.work, env, []string{"models"}, nil, 8<<20)
	if err != nil {
		return nil, err
	}
	return p.parseModels(out, false)
}

// parseModels parses whitespace-delimited "id  name" lines emitted by the agy CLI.
func (agyProvider) parseModels(out []byte, _ bool) ([]Model, error) {
	var mc modelCollector
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		i := strings.IndexAny(line, " \t")
		if i < 0 || (!strings.HasPrefix(line[i:], "  ") && line[i] != '\t') {
			continue
		}
		id, name := line[:i], strings.TrimSpace(line[i:])
		if name != "" {
			mc.add(id, name)
		}
	}
	return mc.result()
}

// runDirectReview sends an API-key review directly to the Gemini generateContent API.
func (agyProvider) runDirectReview(ctx context.Context, client *Client, key string, selection *modelSelection, prompt []byte) ([]byte, error) {
	return runDirectGemini(ctx, key, selection, prompt, client.transport())
}

// runCLIReview executes a restricted Google Antigravity CLI review in an isolated workspace.
func (p agyProvider) runCLIReview(ctx context.Context, client *Client, dir string, selection *modelSelection, prompt []byte) ([]byte, error) {
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	env, err := agentLoginEnv(client.env(), dir, ws.home, p.id(), ws.env)
	if err != nil {
		return nil, err
	}
	args, err := agentReviewArgs(ctx, p.id(), ws.home, ws.work, ws.cli, env)
	if err != nil {
		return nil, err
	}
	args = withModel(args, selection.requested)
	out, err := runAgyReview(ctx, ws.cli, ws.work, env, args, prompt)
	if errors.Is(err, errAgyAuth) {
		return nil, fmt.Errorf("%w. To sign in, open agy in your terminal", err)
	}
	return out, err
}

// geminiFindingsSchema builds the Gemini API responseSchema for structured review findings, including a "file" field for multi-file batches.
func geminiFindingsSchema(batchPaths []string) map[string]any {
	properties := map[string]any{
		"side":    map[string]any{"type": "STRING", "enum": []string{"old", "new"}},
		"start":   map[string]any{"type": "INTEGER"},
		"end":     map[string]any{"type": "INTEGER"},
		"comment": map[string]any{"type": "STRING"},
		"redFlag": map[string]any{"type": "BOOLEAN"},
	}
	required := []string{"side", "start", "end", "comment", "redFlag"}
	if len(batchPaths) > 0 {
		fileSchema := map[string]any{"type": "STRING"}
		if enum := schemaEnumPaths(batchPaths); len(enum) > 0 {
			fileSchema["enum"] = enum
		}
		properties["file"] = fileSchema
		required = append([]string{"file"}, required...)
	}
	return map[string]any{
		"type": "OBJECT",
		"properties": map[string]any{
			"findings": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type":       "OBJECT",
					"properties": properties,
					"required":   required,
				},
			},
		},
		"required": []string{"findings"},
	}
}

// geminiVersionPattern extracts the major and optional minor version numbers from a Gemini model ID.
var geminiVersionPattern = regexp.MustCompile(`^gemini-([0-9]+)(?:\.([0-9]+))?`)

// geminiDatedSuffix matches dated or numeric snapshot suffixes on Gemini model IDs.
var geminiDatedSuffix = regexp.MustCompile(`-(?:[0-9]{3}|[0-9]{2}-[0-9]{2}|[0-9]{4}-[0-9]{2}-[0-9]{2})$`)

// isGeminiReviewModel reports whether id names a Gemini model suitable for text-based code review.
func isGeminiReviewModel(id string) bool {
	lower := strings.ToLower(id)
	if !strings.HasPrefix(lower, "gemini-") {
		return false
	}
	if strings.HasPrefix(lower, "gemini-1.0") || strings.HasPrefix(lower, "gemini-pro") || lower == "gemini-ultra" {
		return false
	}
	for _, skip := range []string{
		"-image", "-tts", "-audio", "-live", "-robotics", "-embedding",
		"computer-use", "deep-research", "vision", "aqa", "customtools",
	} {
		if strings.Contains(lower, skip) {
			return false
		}
	}
	return true
}

// geminiVersion extracts the major and minor version numbers from a Gemini model ID.
func geminiVersion(id string) (major, minor int) {
	m := geminiVersionPattern.FindStringSubmatch(strings.ToLower(id))
	if len(m) < 2 {
		return 0, 0
	}
	major, _ = strconv.Atoi(m[1])
	if len(m) > 2 && m[2] != "" {
		minor, _ = strconv.Atoi(m[2])
	}
	return major, minor
}

// geminiModelTier returns a sort rank for a Gemini model within its version, preferring stable Pro over standard, Lite, preview/exp, and dated variants.
func geminiModelTier(id string) int {
	lower := strings.ToLower(id)
	isDated := geminiDatedSuffix.MatchString(lower)
	isExp := strings.Contains(lower, "-exp") || strings.Contains(lower, "-preview")
	isLite := strings.Contains(lower, "lite") || strings.Contains(lower, "-8b")
	isPro := hasModelVariant(lower, "pro")
	tier := 0
	switch {
	case isPro:
		tier = 0
	case !isLite:
		tier = 1
	default:
		tier = 2
	}
	if isExp {
		tier += 3
	}
	if isDated {
		tier += 6
	}
	return tier
}

// compareGeminiModels orders Gemini models by descending version, ascending tier, and ascending ID.
func compareGeminiModels(a, b Model) int {
	aMaj, aMin := geminiVersion(a.ID)
	bMaj, bMin := geminiVersion(b.ID)
	return cmp.Or(
		cmp.Compare(bMaj, aMaj),
		cmp.Compare(bMin, aMin),
		cmp.Compare(geminiModelTier(a.ID), geminiModelTier(b.ID)),
		strings.Compare(a.ID, b.ID),
	)
}

// directGeminiModels fetches, filters, and sorts review-compatible models from the Gemini API catalog.
func directGeminiModels(ctx context.Context, client *http.Client, key string) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://generativelanguage.googleapis.com/v1beta/models?pageSize=200", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", key)
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not connect to the Gemini model catalog")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, errors.New(authDiagnostic)
	}
	var list struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list) != nil {
		return nil, errors.New("could not read the Gemini account model catalog")
	}
	seen := make(map[string]bool, len(list.Models))
	var models []Model
	for _, item := range list.Models {
		if !slices.Contains(item.SupportedGenerationMethods, "generateContent") {
			continue
		}
		id := strings.TrimPrefix(item.Name, "models/")
		if !review.ValidModel(id) || seen[id] || !isGeminiReviewModel(id) {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(display.Text(item.DisplayName))
		if name == "" {
			name = id
		}
		models = append(models, Model{ID: id, Name: name})
	}
	if len(models) == 0 {
		return nil, errors.New("no compatible models found in the Gemini account catalog")
	}
	slices.SortFunc(models, compareGeminiModels)
	return models, nil
}

// runDirectGemini sends API-key Gemini reviews directly to the Gemini
// generateContent REST API with no tools enabled and structured JSON output.
func runDirectGemini(ctx context.Context, key string, selection *modelSelection, prompt []byte, transport http.RoundTripper) ([]byte, error) {
	model := selection.requested
	if model == "" {
		return nil, InputError("select a model for Gemini API-key reviews")
	}
	if !review.ValidModel(model) {
		return nil, InputError("use a model ID of up to 128 characters beginning with a letter or digit")
	}
	client := directHTTPClient(transport)
	body, err := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": reviewInstructions}},
		},
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": string(prompt)}},
			},
		},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
			"responseSchema":   geminiFindingsSchema(selection.batchPaths),
		},
	})
	if err != nil {
		return nil, err
	}
	endpoint := "https://generativelanguage.googleapis.com/v1beta/models/" + url.PathEscape(model) + ":generateContent"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", key)
	reportRequest(ctx, len(prompt))
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not connect to the Gemini review endpoint")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			return nil, errors.New(authDiagnostic)
		}
		var apiErr struct {
			Error struct {
				Status string `json:"status"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&apiErr)
		var detail string
		switch apiErr.Error.Status {
		case "UNAUTHENTICATED", "PERMISSION_DENIED":
			return nil, errors.New(authDiagnostic)
		case "NOT_FOUND":
			detail = ": model not found or unavailable for this account"
		case "RESOURCE_EXHAUSTED":
			detail = ": rate limit or quota exceeded"
		case "UNAVAILABLE":
			detail = ": provider temporarily unavailable"
		case "INVALID_ARGUMENT":
			detail = ": invalid request or unsupported model"
		}
		status := http.StatusText(res.StatusCode)
		if status != "" {
			return nil, fmt.Errorf("the Gemini review request failed (HTTP %d %s)%s", res.StatusCode, status, detail)
		}
		return nil, fmt.Errorf("the Gemini review request failed (HTTP %d)%s", res.StatusCode, detail)
	}
	var response struct {
		ModelVersion   string `json:"modelVersion"`
		PromptFeedback *struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		Candidates []struct {
			FinishReason string `json:"finishReason"`
			Content      struct {
				Role  string `json:"role"`
				Parts []struct {
					Text         string          `json:"text"`
					Thought      bool            `json:"thought"`
					FunctionCall json.RawMessage `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4*outputLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not read the Gemini review response")
	}
	if len(data) > 4*outputLimit || json.Unmarshal(data, &response) != nil {
		return nil, errors.New("invalid Gemini review response")
	}
	if response.PromptFeedback != nil && response.PromptFeedback.BlockReason != "" {
		return nil, errors.New("the Gemini API blocked the review request")
	}
	if len(response.Candidates) == 0 {
		return nil, errors.New("the Gemini API returned an empty review")
	}
	cand := response.Candidates[0]
	switch cand.FinishReason {
	case "STOP":
	case "MAX_TOKENS":
		return nil, errors.New("incomplete Gemini review response (output token limit reached)")
	case "SAFETY", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII", "RECITATION":
		return nil, errors.New("incomplete Gemini review response (filtered by provider)")
	default:
		return nil, errors.New("incomplete Gemini review response")
	}
	if cand.Content.Role != "" && cand.Content.Role != "model" {
		return nil, errors.New("unexpected Gemini review output type")
	}
	var out bytes.Buffer
	for _, part := range cand.Content.Parts {
		if len(part.FunctionCall) > 0 {
			return nil, errors.New("unexpected Gemini review output type")
		}
		if part.Thought {
			continue
		}
		if out.Len()+len(part.Text) > outputLimit {
			return nil, errors.New("unexpected Gemini review message")
		}
		out.WriteString(part.Text)
	}
	if out.Len() == 0 {
		return nil, errors.New("the Gemini API returned an empty review")
	}
	if review.ValidModel(response.ModelVersion) {
		selection.reported = response.ModelVersion
	}
	return out.Bytes(), nil
}
