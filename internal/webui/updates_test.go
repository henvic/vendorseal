package webui

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReleaseStatus(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		local, remote string
		modified      bool
		want          string
	}{
		{"v1.9.9", "v1.10.0", false, "available"},
		{"v1.10.20", "v1.10.20", false, "current"},
		{"v2.0.0", "v1.99.0", false, "latest"},
		{"(devel)", "v1.0.0", false, "latest"},
		{"v1.0.0", "v1.0.1", true, "latest"},
		{"v1.0.0-rc.1", "v1.0.0", false, "latest"},
		{"v0.0.0-20240102123456-0123456789ab", "v1.0.0", false, "latest"},
		{"v1.0.0", "release-december", false, "latest"},
		{"v1.0.0", "v1.00.1", false, "latest"},
		{"v1.0.1", "v1.0.18446744073709551616", false, "available"},
	} {
		if got := releaseStatus(tt.local, tt.modified, tt.remote); got != tt.want {
			t.Errorf("releaseStatus(%q, %t, %q) = %q, want %q", tt.local, tt.modified, tt.remote, got, tt.want)
		}
	}
}

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckRelease(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		code        int
		body        string
		want        releaseCheck
		errorStatus int
	}{
		{"available", 200, `{"tag_name":"v1.2.3","html_url":"https://other.invalid"}`, releaseCheck{"available", "v1.2.3"}, 0},
		{"no public release", 404, "", releaseCheck{Status: "none"}, 0},
		{"redirect", 302, "", releaseCheck{}, 502},
		{"forbidden", 403, "", releaseCheck{}, 502},
		{"rate limit", 429, "", releaseCheck{}, 429},
		{"primary rate limit", 403, "", releaseCheck{}, 429},
		{"unavailable", 503, "", releaseCheck{}, 502},
		{"offline", 0, "", releaseCheck{}, 502},
		{"invalid JSON", 200, `{"tag_name":"v0.9.0"} other`, releaseCheck{}, 502},
		{"missing tag", 200, `{}`, releaseCheck{}, 502},
		{"prerelease", 200, `{"tag_name":"v0.9.0","prerelease":true}`, releaseCheck{}, 502},
		{"draft", 200, `{"tag_name":"v0.9.0","draft":true}`, releaseCheck{}, 502},
		{"long body", 200, `{"tag_name":"v1.0.1"}` + strings.Repeat(" ", 2<<20), releaseCheck{}, 502},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			transport := releaseTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls != 1 || r.Method != http.MethodGet || r.URL.String() != "https://api.github.com/repos/henvic/vendorseal/releases/latest" ||
					r.Body != nil || r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
					t.Fatalf("unexpected outbound request %d: %s %s, headers %v", calls, r.Method, r.URL, r.Header)
				}
				if _, ok := r.Context().Deadline(); !ok {
					t.Fatal("outbound request has no deadline")
				}
				if tt.code == 0 {
					return nil, errors.New("fixture network error")
				}
				header := make(http.Header)
				if tt.code == 302 {
					header.Set("Location", "https://other.invalid/")
				}
				if tt.name == "primary rate limit" {
					header.Set("X-RateLimit-Remaining", "0")
				}
				return &http.Response{StatusCode: tt.code, Header: header, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			})
			got, err := checkRelease(t.Context(), transport, "v1.0.0", false)
			if got != tt.want || (err == nil) != (tt.errorStatus == 0) || calls != 1 {
				t.Fatalf("checkRelease = %+v, %v (%d calls)", got, err, calls)
			}
			if err != nil {
				if problem, ok := errors.AsType[webError](err); !ok || problem.status != tt.errorStatus || strings.Contains(err.Error(), "fixture") {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestUpdateCheckAccess(t *testing.T) {
	t.Parallel()
	const host = "127.0.0.1:8080"
	access := newWebAccess("test")
	handler := testWebHandler(&webAPI{}, host, access)
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // Even a routing regression must not contact GitHub.
	for _, tt := range []struct {
		method, origin string
		want           int
	}{
		{"GET", "", 405}, {"HEAD", "", 405}, {"POST", "", 403}, {"POST", "https://example.org", 403},
	} {
		req := httptest.NewRequestWithContext(ctx, tt.method, "http://"+host+"/_vendorseal/api/updates", nil)
		req.Header.Set("Origin", tt.origin)
		req.Header.Set("Authorization", "Bearer "+access.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tt.want {
			t.Errorf("%s from %q: got %d, want %d", tt.method, tt.origin, w.Code, tt.want)
		}
	}

	// An injected transport lets POST /api/updates run end-to-end without contacting GitHub.
	stubAPI := &webAPI{
		shared: &sharedReview{
			transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"tag_name":"v2.0.0"}`)),
				}, nil
			}),
		},
	}
	stubAPI.index.Build.Version = "v1.0.0"
	stubHandler := testWebHandler(stubAPI, host, access)
	req := httptest.NewRequest(http.MethodPost, "http://"+host+"/_vendorseal/api/updates", nil)
	req.Header.Set("Origin", "http://"+host)
	req.Header.Set("Authorization", "Bearer "+access.token)
	w := httptest.NewRecorder()
	stubHandler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"available"`) || !strings.Contains(w.Body.String(), `"version":"v2.0.0"`) {
		t.Fatalf("POST /api/updates with stub transport = %d %s", w.Code, w.Body.String())
	}
}
