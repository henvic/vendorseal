package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const catalogURL = "https://models.dev/api.json"
const maxCatalogBytes = 32 << 20

// Keep just the published cost records for the billing routes we use. A
// malformed rate for one model shouldn't prevent pricing another model.
type catalogSnapshot struct {
	Fetched time.Time                             `json:"fetched"`
	Prices  map[string]map[string]json.RawMessage `json:"prices"`
}

type priceCatalog struct {
	mu         sync.Mutex
	snapshot   catalogSnapshot
	retryAfter time.Time
}

var reviewPrices priceCatalog

func pricingCacheFile() string {
	dir, err := os.UserCacheDir()
	if err != nil || !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, "vendorseal", "pricing-v1.json")
}

func (s catalogSnapshot) valid() bool {
	return !s.Fetched.IsZero() && !s.Fetched.After(time.Now()) && len(s.Prices) != 0
}

func limitedJSON(r io.Reader, dst any) error {
	data, err := io.ReadAll(io.LimitReader(r, maxCatalogBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxCatalogBytes {
		return errors.New("pricing catalog exceeds size limit")
	}
	return json.Unmarshal(data, dst)
}

func fetchPrices(ctx context.Context, url string) (catalogSnapshot, error) {
	var snapshot catalogSnapshot
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return snapshot, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return snapshot, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return snapshot, errors.New("pricing catalog unavailable")
	}
	var providers map[string]json.RawMessage
	if err := limitedJSON(resp.Body, &providers); err != nil {
		return snapshot, err
	}
	snapshot.Prices = make(map[string]map[string]json.RawMessage)
	for _, id := range []string{"openai", "anthropic", "google"} {
		var provider struct {
			Models map[string]struct{ Cost json.RawMessage }
		}
		if err := json.Unmarshal(providers[id], &provider); err != nil || len(provider.Models) == 0 {
			return catalogSnapshot{}, errors.New("incomplete pricing catalog")
		}
		prices := make(map[string]json.RawMessage)
		for model, m := range provider.Models {
			if len(m.Cost) > 0 {
				prices[model] = m.Cost
			}
		}
		snapshot.Prices[id] = prices
	}
	snapshot.Fetched = time.Now().UTC()
	return snapshot, nil
}

func savePrices(path string, s catalogSnapshot) {
	if path == "" {
		return
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".pricing-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(s)
	if closeErr := f.Close(); err == nil && closeErr == nil {
		_ = os.Rename(f.Name(), path)
	}
}

func (c *priceCatalog) load(ctx context.Context, url, path string) (catalogSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.snapshot.valid() && path != "" {
		if f, err := os.Open(path); err == nil {
			var s catalogSnapshot
			err = limitedJSON(f, &s)
			f.Close()
			if err == nil && s.valid() {
				c.snapshot = s
			}
		}
	}
	if c.snapshot.valid() && time.Since(c.snapshot.Fetched) < 24*time.Hour {
		return c.snapshot, false
	}
	if time.Now().After(c.retryAfter) && ctx.Err() == nil {
		s, err := fetchPrices(ctx, url)
		if err == nil {
			c.snapshot = s
			savePrices(path, s)
			return s, false
		}
		if ctx.Err() == nil {
			c.retryAfter = time.Now().Add(time.Minute)
		}
	}
	return c.snapshot, true
}
