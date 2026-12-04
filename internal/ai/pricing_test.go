package ai

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestReviewEstimate(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "fixture")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	var calls atomic.Int32
	var offline atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.RequestURI() != "/api.json" || r.Method != "GET" || r.Header.Get("Authorization") != "" || r.ContentLength != 0 {
			t.Errorf("unexpected catalog request %s %s", r.Method, r.URL)
		}
		if offline.Load() {
			http.Error(w, "unavailable", 503)
			return
		}
		fmt.Fprint(w, `{"openai":{"models":{"gpt-6.2-sol":{"cost":{"input":2,"output":10}},"gpt-5.3-codex":{"cost":{"input":2,"output":6}},"fixture":{"cost":{"input":40,"output":50}}}},"google":{"models":{"free":{"cost":{"input":0,"output":0}}}},"anthropic":{"models":{"fixture":{"cost":{"input":1,"output":2,"tiers":[{"tier":{"type":"context","size":10000},"input":5,"output":8}]}},"missing":{"cost":{"output":1}},"negative":{"cost":{"input":-1,"output":3}}}}}`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "cache", "pricing.json")
	url := srv.URL + "/api.json"
	var catalog priceCatalog
	estimate := func(provider, model string, prompts ...int) Estimate {
		return catalog.estimate(t.Context(), Options{Provider: provider, Model: model}, prompts, url, path)
	}
	for _, tc := range []struct{ provider, model string }{{"agent", "fixture"}, {"agy", "fixture"}, {"claude", ""}} {
		e := estimate(tc.provider, tc.model, 500)
		if e.Total != nil || e.Reason == "" || e.InputTokens != 500 || calls.Load() != 0 {
			t.Fatalf("unpriced account: %+v", e)
		}
	}
	if e := estimate("claude", "fixture"); e.Total == nil || *e.Total != (CostRange{}) || calls.Load() != 0 {
		t.Fatalf("empty plan: %+v", e)
	}
	e := estimate("claude", "fixture", 10000, 12000)
	if calls.Load() != 1 || e.Total == nil || math.Abs(e.Total.Low-.075) > 1e-10 || math.Abs(e.Total.High-.09) > 1e-10 || e.Stale || len(e.Lines) != 2 || e.Fetched == nil || e.OutputHigh != 4000 {
		t.Fatalf("per-request estimate: %+v, total %+v", e, e.Total)
	}
	for _, model := range []string{"gpt-5.3-codex", "gpt-5.3-codex-xhigh", "gpt-5.3-codex[effort=xhigh]"} {
		e := estimate("agent", model, 1000)
		if e.ReferenceModel != "openai/gpt-5.3-codex" || e.ReferenceUSD == nil || math.Abs(e.ReferenceUSD.Low-.005) > 1e-10 || math.Abs(e.ReferenceUSD.High-.014) > 1e-10 || e.Total != nil || len(e.Lines) != 1 {
			t.Fatalf("Cursor reference for %s: %+v", model, e)
		}
	}
	for _, model := range []string{"auto", "gpt-5.3-codex-xhigh-fast", "gpt-5.3-codex-spark-preview-xhigh"} {
		if e := estimate("agent", model, 1000); e.ReferenceUSD != nil || e.Total != nil || e.Reason == "" {
			t.Fatalf("unmatched Cursor selection %s: %+v", model, e)
		}
	}
	// The Modules form uses the same explicit model for subscription and
	// API-key reviews. Only the latter should report a billable total.
	e = estimate("codex", "gpt-6.2-sol", 1000)
	if e.Total != nil || e.ReferenceModel != "openai/gpt-6.2-sol" || e.ReferenceUSD == nil || math.Abs(e.ReferenceUSD.Low-.007) > 1e-10 {
		t.Fatalf("signed-in Codex estimate: %+v", e)
	}
	t.Setenv("CODEX_API_KEY", "fixture")
	e = estimate("codex", "gpt-6.2-sol", 1000)
	if e.ReferenceUSD != nil || e.Total == nil || math.Abs(e.Total.Low-.007) > 1e-10 {
		t.Fatalf("API-key Codex estimate: %+v", e)
	}
	t.Setenv("GEMINI_API_KEY", "fixture")
	if e := estimate("agy", "free", 30); e.Total == nil || *e.Total != (CostRange{}) {
		t.Fatalf("explicit free rate: %+v", e)
	}
	for _, model := range []string{"unknown", "negative", "missing", "free"} {
		if e := estimate("claude", model, 20); e.Total != nil || e.Reason == "" {
			t.Fatalf("unexpected price for %s: %+v", model, e)
		}
	}
	var next priceCatalog
	opts := Options{Provider: "claude", Model: "fixture"}
	if e := next.estimate(t.Context(), opts, []int{200}, url, path); e.Total == nil || e.Stale || calls.Load() != 1 {
		t.Fatalf("disk cache: %+v", e)
	}
	next.snapshot.Fetched = time.Now().Add(-25 * time.Hour)
	savePrices(path, next.snapshot)
	offline.Store(true)
	var cold priceCatalog
	if e := cold.estimate(t.Context(), opts, []int{20}, url, path); e.Total == nil || !e.Stale || calls.Load() != 2 {
		t.Fatalf("offline stale cache: %+v", e)
	}
	var empty priceCatalog
	if e := empty.estimate(t.Context(), opts, []int{20}, url, ""); e.Total != nil || e.InputTokens != 20 || e.Fetched != nil {
		t.Fatalf("offline empty cache: %+v", e)
	}
}
