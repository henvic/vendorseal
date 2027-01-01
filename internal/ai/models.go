package ai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// Model identifies a selectable AI model returned by a provider catalog.
type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Models asks the installed CLI or direct API for its picker entries without
// starting a turn.
func (c *Client) Models(ctx context.Context, dir, id string) ([]Model, error) {
	adapter, ok := c.provider(id)
	if !ok {
		return nil, InputError("unknown AI review provider")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	models, err := adapter.listModels(ctx, c, dir)
	if errors.Is(err, errLocalOffline) {
		return []Model{}, nil
	}
	return models, err
}

// modelCollector deduplicates and sanitizes model entries parsed from CLI output.
type modelCollector struct {
	models []Model
	seen   map[string]bool
}

// add records a model if id is valid and unseen, sanitizing name for display.
func (mc *modelCollector) add(id, name string) {
	if !review.ValidModel(id) || mc.seen[id] {
		return
	}
	if mc.seen == nil {
		mc.seen = make(map[string]bool)
	}
	mc.seen[id] = true
	name = strings.TrimSpace(display.Text(name))
	if name == "" {
		name = id
	}
	mc.models = append(mc.models, Model{ID: id, Name: name})
}

// result returns the collected models or an error if the list is empty.
func (mc *modelCollector) result() ([]Model, error) {
	if len(mc.models) == 0 {
		return nil, errors.New("the CLI returned no selectable models")
	}
	return mc.models, nil
}

// fetchOpenAIModelIDs retrieves all model IDs available to key from the OpenAI /v1/models endpoint.
func fetchOpenAIModelIDs(ctx context.Context, client *http.Client, key string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.openai.com/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not connect to the OpenAI model catalog")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, errors.New(authDiagnostic)
	}
	var list struct{ Data []struct{ ID string } }
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list) != nil {
		return nil, errors.New("could not read the OpenAI account model catalog")
	}
	ids := make([]string, 0, len(list.Data))
	for _, item := range list.Data {
		ids = append(ids, item.ID)
	}
	return ids, nil
}

// accountModels intersects Codex CLI's picker models with the OpenAI account
// catalog and drops unsupported review models, falling back to filtered account
// models if the intersection is empty. Keeping the API key outside Codex lets
// the picker reflect models actually usable for direct API reviews.
func accountModels(ctx context.Context, client *http.Client, key string, models []Model) ([]Model, error) {
	ids, err := fetchOpenAIModelIDs(ctx, client, key)
	if err != nil {
		return nil, err
	}
	available := make(map[string]bool, len(ids))
	for _, id := range ids {
		available[id] = true
	}
	models = slices.DeleteFunc(models, func(m Model) bool {
		return !available[m.ID] || isUnsupportedOpenAIReviewModel(m.ID)
	})
	if len(models) == 0 {
		return filterOpenAIModels(ids)
	}
	return models, nil
}

// directOpenAIModels fetches the OpenAI account catalog and returns sorted review-compatible models.
func directOpenAIModels(ctx context.Context, client *http.Client, key string) ([]Model, error) {
	ids, err := fetchOpenAIModelIDs(ctx, client, key)
	if err != nil {
		return nil, err
	}
	return filterOpenAIModels(ids)
}

// filterOpenAIModels keeps valid, review-compatible OpenAI model IDs and sorts them by preference.
func filterOpenAIModels(ids []string) ([]Model, error) {
	seen := make(map[string]bool)
	var models []Model
	for _, id := range ids {
		if !review.ValidModel(id) || seen[id] || !isOpenAIReviewModel(id) {
			continue
		}
		seen[id] = true
		models = append(models, Model{ID: id, Name: id})
	}
	if len(models) == 0 {
		return nil, errors.New("no compatible models found in the OpenAI account catalog")
	}
	slices.SortFunc(models, compareOpenAIModels)
	return models, nil
}

// datedModelSuffix matches a trailing -YYYY-MM-DD snapshot date on an OpenAI model ID.
var datedModelSuffix = regexp.MustCompile(`-20[0-9]{2}-[0-9]{2}-[0-9]{2}$`)

// isUnsupportedOpenAIReviewModel reports whether id is an OpenAI model unsuitable for structured-output reviews.
func isUnsupportedOpenAIReviewModel(id string) bool {
	lower := strings.ToLower(id)
	if lower == "gpt-4o-2024-05-13" || hasModelVariant(lower, "pro") {
		return true
	}
	for _, skip := range []string{
		"-audio", "-realtime", "-transcribe", "-tts", "-image", "-deep-research",
		"-search", "-instruct", "-embedding", "-moderation", "-chat-latest",
		"whisper", "dall-e", "sora",
	} {
		if strings.Contains(lower, skip) {
			return true
		}
	}
	return false
}

// isOpenAIReviewModel reports whether id names an OpenAI model supported for direct API reviews.
func isOpenAIReviewModel(id string) bool {
	if isUnsupportedOpenAIReviewModel(id) {
		return false
	}
	lower := strings.ToLower(id)
	return isPrimaryOpenAIModel(lower) ||
		strings.HasPrefix(lower, "gpt-4.1") ||
		strings.HasPrefix(lower, "gpt-4o") ||
		strings.HasPrefix(lower, "o4") ||
		strings.HasPrefix(lower, "o3") ||
		lower == "o1" || strings.HasPrefix(lower, "o1-20")
}

// isPrimaryOpenAIModel reports whether a lowercased OpenAI model ID belongs to a primary review family (gpt-6, gpt-5, or codex).
func isPrimaryOpenAIModel(lower string) bool {
	return strings.HasPrefix(lower, "gpt-6") || strings.HasPrefix(lower, "gpt-5") || strings.HasPrefix(lower, "codex")
}

// hasModelVariant reports whether a lowercased model ID contains variant as a hyphen-delimited token.
func hasModelVariant(lower, variant string) bool {
	return strings.HasSuffix(lower, "-"+variant) || strings.Contains(lower, "-"+variant+"-")
}

// openAIModelRank returns a sort rank for an OpenAI model, preferring undated primary models over legacy, mini, nano, and dated variants.
func openAIModelRank(id string) int {
	lower := strings.ToLower(id)
	isDated := datedModelSuffix.MatchString(lower)
	isMini := hasModelVariant(lower, "mini")
	isNano := hasModelVariant(lower, "nano")
	isPrimary := isPrimaryOpenAIModel(lower)
	switch {
	case !isDated && isPrimary && !isMini && !isNano:
		return 0
	case !isDated && !isPrimary && !isMini && !isNano:
		return 1
	case !isDated && isPrimary && isMini:
		return 2
	case !isDated && !isPrimary && isMini:
		return 3
	case !isDated && isNano:
		return 4
	case isPrimary && !isMini && !isNano:
		return 5
	case isPrimary:
		return 6
	default:
		return 7
	}
}

// compareOpenAIModels orders OpenAI models by ascending rank and then descending ID.
func compareOpenAIModels(a, b Model) int {
	return cmp.Or(cmp.Compare(openAIModelRank(a.ID), openAIModelRank(b.ID)), strings.Compare(b.ID, a.ID))
}
