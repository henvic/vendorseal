package ai

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"
)

const (
	outputLowPerRequest  = 500
	outputHighPerRequest = 2000
)

const estimateBasis = "Assumes 4 encoded bytes per input token including review instructions, and 500–2,000 billable output tokens per request. Uses uncached text rates. Actual usage can fall outside this range."

// EstimatedInputTokens counts the instructions once for each planned request.
func (b Batch) EstimatedInputTokens() int {
	return (b.PromptBytes() + len(reviewInstructions) + 3) / 4
}

type Estimate struct {
	ReferenceModel string         `json:"referenceModel,omitempty"`
	ReferenceUSD   *CostRange     `json:"referenceUSD,omitempty"`
	InputTokens    int64          `json:"inputTokens"`
	OutputLow      int64          `json:"outputTokensLow"`
	OutputHigh     int64          `json:"outputTokensHigh"`
	Basis          string         `json:"basis"`
	Reason         string         `json:"reason,omitempty"`
	Source         string         `json:"source,omitempty"`
	Fetched        *time.Time     `json:"fetchedAt,omitempty"`
	Stale          bool           `json:"stale,omitempty"`
	Lines          []EstimateLine `json:"rates,omitempty"`
	Total          *CostRange     `json:"totalUSD,omitempty"`
}

type CostRange struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

type EstimateLine struct {
	InputTokens int64     `json:"inputTokens"`
	Requests    int       `json:"requests"`
	InputRate   float64   `json:"inputUSDPerMillion"`
	OutputRate  float64   `json:"outputUSDPerMillion"`
	InputUSD    float64   `json:"inputUSD"`
	OutputUSD   CostRange `json:"outputUSD"`
}

type tokenRates struct {
	Input     *float64
	Output    *float64
	Reasoning *float64
}

type modelCost struct {
	tokenRates
	Long  *tokenRates `json:"context_over_200k"`
	Tiers []struct {
		tokenRates
		Tier struct {
			Type string
			Size int
		}
	}
}

func (c modelCost) forPrompt(tokens int) (tokenRates, bool) {
	r := c.tokenRates
	threshold := 0
	for _, t := range c.Tiers {
		if t.Tier.Type != "context" || t.Tier.Size <= 0 {
			return r, false
		}
		if tokens > t.Tier.Size && t.Tier.Size > threshold {
			r, threshold = t.tokenRates, t.Tier.Size
		}
	}
	if len(c.Tiers) == 0 && c.Long != nil && tokens > 200000 {
		r = *c.Long
	}
	return r, r.Input != nil && r.Output != nil && *r.Input >= 0 && *r.Output >= 0 && (r.Reasoning == nil || *r.Reasoning == *r.Output)
}

// Hosted agents can expose several labs' models. Only resolve recognized
// model families, preserving routing variants such as fast or preview.
func hostedModel(model string) (provider, catalogModel string) {
	switch {
	case strings.HasPrefix(model, "gpt-"):
		provider = "openai"
	case strings.HasPrefix(model, "claude-"):
		provider = "anthropic"
	case strings.HasPrefix(model, "gemini-"):
		provider = "google"
	default:
		return "", ""
	}
	for _, effort := range []string{"none", "low", "medium", "high", "xhigh"} {
		if base, ok := strings.CutSuffix(model, "-"+effort); ok {
			return provider, base
		}
		if base, ok := strings.CutSuffix(model, "[effort="+effort+"]"); ok {
			return provider, base
		}
	}
	return provider, model
}

// ReviewEstimate prices the planned requests locally. Only the public catalog
// URL goes over the network, independent of the model and review inputs.
func ReviewEstimate(ctx context.Context, opts Options, prompts []int) Estimate {
	return reviewPrices.estimate(ctx, opts, prompts, catalogURL, pricingCacheFile())
}

func (c *priceCatalog) estimate(ctx context.Context, opts Options, prompts []int, url, path string) Estimate {
	e := Estimate{Basis: estimateBasis, OutputLow: int64(len(prompts)) * outputLowPerRequest, OutputHigh: int64(len(prompts)) * outputHighPerRequest}
	for _, n := range prompts {
		e.InputTokens += int64(n)
	}
	if len(prompts) == 0 {
		e.Total = &CostRange{}
		return e
	}
	model := opts.Model
	if model == "" || model == "default" || model == "auto" {
		e.Reason = "Select an explicit model to look up its price."
		return e
	}
	_, key := commandFor(opts.Provider)
	reference := opts.Provider == "agent" || apiKey(opts.Provider, key) == ""
	var provider string
	switch opts.Provider {
	case "codex":
		provider = "openai"
	case "claude":
		provider = "anthropic"
	case "agy":
		provider = "google"
	case "agent":
	default:
		e.Reason = "The provider uses account-specific pricing."
		return e
	}
	if opts.Provider == "agent" || (opts.Provider == "agy" && reference) {
		provider, model = hostedModel(model)
		if provider == "" {
			e.Reason = "No public model rate could be matched to this selection."
			return e
		}
	}
	e.Source = catalogURL
	s, stale := c.load(ctx, url, path)
	if !s.valid() {
		e.Reason = "The pricing catalog is unavailable."
		return e
	}
	e.Fetched, e.Stale = &s.Fetched, stale
	var cost modelCost
	// Prefer a published price for the exact selection over its base model.
	if _, ok := s.Prices[provider][opts.Model]; ok {
		model = opts.Model
	}
	if err := json.Unmarshal(s.Prices[provider][model], &cost); err != nil {
		e.Reason = "No exact pricing match for this provider and model."
		return e
	}
	total := CostRange{}
	groups := make(map[[2]float64]int)
	for _, tokens := range prompts {
		r, ok := cost.forPrompt(tokens)
		if !ok {
			e.Lines = nil
			e.Reason = "The catalog has incomplete or unsupported rates for this model."
			return e
		}
		key := [2]float64{*r.Input, *r.Output}
		i, ok := groups[key]
		if !ok {
			i = len(e.Lines)
			groups[key] = i
			e.Lines = append(e.Lines, EstimateLine{InputRate: *r.Input, OutputRate: *r.Output})
		}
		line := &e.Lines[i]
		line.Requests++
		line.InputTokens += int64(tokens)
	}
	for i := range e.Lines {
		line := &e.Lines[i]
		line.InputUSD = float64(line.InputTokens) / 1e6 * line.InputRate
		outputPerRequest := line.OutputRate / 1e6 * float64(line.Requests)
		line.OutputUSD = CostRange{Low: outputPerRequest * outputLowPerRequest, High: outputPerRequest * outputHighPerRequest}
		total.Low += line.InputUSD + line.OutputUSD.Low
		total.High += line.InputUSD + line.OutputUSD.High
	}
	if math.IsInf(total.High, 0) {
		e.Lines = nil
		e.Reason = "The catalog returned an invalid price."
		return e
	}
	if reference {
		e.ReferenceUSD = &total
		e.ReferenceModel = provider + "/" + model
	} else {
		e.Total = &total
	}
	return e
}
