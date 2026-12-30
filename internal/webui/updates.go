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

// releaseCheck is the JSON response returned by POST /api/updates reporting
// release availability.
type releaseCheck struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}

// serveUpdates handles POST /api/updates, checking GitHub for a newer stable
// Vendorseal release.
func (a *webAPI) serveUpdates(w http.ResponseWriter, r *http.Request) {
	build := a.index.Build
	transport := http.DefaultTransport
	if a.shared != nil && a.shared.transport != nil {
		transport = a.shared.transport
	}
	result, err := checkRelease(r.Context(), transport, build.Version, build.Modified)
	webJSON(w, result, err)
}

// checkRelease queries the GitHub latest-release API and classifies the
// installed build against the newest stable tag.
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
		return releaseCheck{}, webError{http.StatusBadGateway, errors.New("could not reach GitHub; try again")}
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotFound:
		return releaseCheck{Status: "none"}, nil
	case http.StatusForbidden:
		if res.Header.Get("X-RateLimit-Remaining") != "0" && res.Header.Get("Retry-After") == "" {
			return releaseCheck{}, webError{http.StatusBadGateway, errors.New("release check refused by GitHub; try again later")}
		}
		fallthrough
	case http.StatusTooManyRequests:
		return releaseCheck{}, webError{http.StatusTooManyRequests, errors.New("rate limited by GitHub; try again later")}
	case http.StatusOK:
	default:
		return releaseCheck{}, webError{http.StatusBadGateway, errors.New("release check could not be completed by GitHub; try again later")}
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
		return releaseCheck{}, webError{http.StatusBadGateway, errors.New("invalid release returned by GitHub; try again later")}
	}
	return releaseCheck{Status: releaseStatus(installed, modified, release.Tag), Version: display.Text(release.Tag)}, nil
}

// stableRelease matches canonical semantic version tags of the form vMAJOR.MINOR.PATCH.
var stableRelease = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// releaseStatus compares an installed version tag and dirty flag against latest,
// returning "available", "current", or "latest".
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
