package webui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/henvic/vendorseal/internal/display"
)

type releaseCheck struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}

func (a *webAPI) serveUpdates(w http.ResponseWriter, r *http.Request) {
	build := a.index.Build
	result, err := checkRelease(r.Context(), http.DefaultTransport, build.Version, build.Modified)
	webJSON(w, result, err)
}

func checkRelease(ctx context.Context, transport http.RoundTripper, installed string, modified bool) (releaseCheck, error) {
	const endpoint = "https://api.github.com/repos/henvic/vendorseal/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return releaseCheck{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "vendorseal")
	client := http.Client{
		Transport:     transport,
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return releaseCheck{}, webError{http.StatusBadGateway, errors.New("Could not reach GitHub. Try again.")}
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotFound:
		return releaseCheck{Status: "none"}, nil
	case http.StatusForbidden:
		if res.Header.Get("X-RateLimit-Remaining") != "0" && res.Header.Get("Retry-After") == "" {
			return releaseCheck{}, webError{http.StatusBadGateway, errors.New("GitHub refused the release check. Try again later.")}
		}
		fallthrough
	case http.StatusTooManyRequests:
		return releaseCheck{}, webError{http.StatusTooManyRequests, errors.New("GitHub is rate limiting release checks. Try again later.")}
	case http.StatusOK:
	default:
		return releaseCheck{}, webError{http.StatusBadGateway, errors.New("GitHub could not complete the release check. Try again later.")}
	}

	const limit = 2 << 20 // The full release includes notes and asset metadata.
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err != nil || len(body) > limit || json.Unmarshal(body, &release) != nil ||
		release.Draft || release.Prerelease || strings.TrimSpace(release.Tag) == "" || len(release.Tag) > 1024 {
		return releaseCheck{}, webError{http.StatusBadGateway, errors.New("GitHub returned an invalid release. Try again later.")}
	}
	return releaseCheck{Status: releaseStatus(installed, modified, release.Tag), Version: display.Text(release.Tag)}, nil
}

var stableRelease = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func releaseStatus(installed string, modified bool, latest string) string {
	local, remote := stableRelease.FindStringSubmatch(installed), stableRelease.FindStringSubmatch(latest)
	if modified || local == nil || remote == nil {
		return "latest"
	}
	for i := 1; i < len(local); i++ {
		// Canonical numeric components have no leading zeroes or size limit.
		order := cmp.Or(cmp.Compare(len(local[i]), len(remote[i])), strings.Compare(local[i], remote[i]))
		if order < 0 {
			return "available"
		}
		if order > 0 {
			return "latest"
		}
	}
	return "current"
}
