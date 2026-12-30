package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/report"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestTargetPreferencePersistence(t *testing.T) {
	t.Parallel()
	userDir := t.TempDir()
	repo := t.TempDir()
	c := reviewChecklist{userDir: userDir, repo: repo, project: repo}
	if _, ok := c.loadTarget(); ok {
		t.Fatal("unexpected initial saved target")
	}
	want := review.Target{GOOS: "linux", GOARCH: "amd64"}
	if review.HostTarget() == want {
		want = review.Target{GOOS: "darwin", GOARCH: "arm64"}
	}
	if err := c.saveTarget(want); err != nil {
		t.Fatalf("saveTarget: %v", err)
	}
	got, ok := c.loadTarget()
	if !ok || got != want {
		t.Fatalf("loadTarget = (%+v, %t), want (%+v, true)", got, ok, want)
	}
	// Saving the host target clears the stored override cleanly.
	if err := c.saveTarget(review.HostTarget()); err != nil {
		t.Fatalf("saveTarget(host): %v", err)
	}
	if _, ok := c.loadTarget(); ok {
		t.Fatal("host target should clear persisted preference")
	}
}

func TestSessionLiveTargetSwitch(t *testing.T) {
	t.Parallel()
	userDir := t.TempDir()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire example.org/dep v1.0.0\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit; go 1.23\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/only_linux.go", "//go:build linux\n\npackage dep\n")

	supported := []review.Target{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
	}
	var session *webSession
	open := func(loadCtx context.Context) (*webAPI, error) {
		r, err := openFixture(t, dir, "", true)
		if err != nil {
			return nil, err
		}
		api := openWebAPI(loadCtx, r, apiConfig{
			project:          "example.org/app",
			skipCapslock:     true,
			skipGovulncheck:  true,
			target:           session.target(),
			supportedTargets: supported,
			configDir:        userDir,
		})
		return api, nil
	}
	session = newWebSession(open)
	session.setTarget(review.Target{GOOS: "darwin", GOARCH: "arm64"})
	if err := session.openInitial(t.Context(), open); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := session.Close(); err != nil {
			t.Errorf("session.Close: %v", err)
		}
	}()

	req := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		r := httptest.NewRequest(method, path, rdr)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		session.ServeHTTP(w, r)
		return w
	}

	// Initial review starts on darwin/arm64.
	w := req(http.MethodGet, "/api/review", nil)
	if w.Code != 200 {
		t.Fatalf("GET /api/review = %d: %s", w.Code, w.Body.String())
	}
	rev1 := w.Header().Get("X-Vendorseal-Revision")
	comp1 := w.Header().Get("X-Vendorseal-Comparison")
	if comp1 == "" {
		t.Fatal("missing initial X-Vendorseal-Comparison header")
	}
	var idx webIndex
	if err := json.Unmarshal(w.Body.Bytes(), &idx); err != nil {
		t.Fatal(err)
	}
	if idx.AnalysisTarget != "darwin/arm64" {
		t.Fatalf("initial review target = %q, want darwin/arm64", idx.AnalysisTarget)
	}

	// Summary reports the active analysis platform cleanly.
	w = req(http.MethodGet, "/api/summary", nil)
	var sum report.ReviewReport
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum.Scans.CoverageMarkdown, "Analysis platform — darwin/arm64, cgo disabled") {
		t.Fatalf("initial summary coverage:\n%s", sum.Scans.CoverageMarkdown)
	}

	// Method and input validation.
	if w := req(http.MethodGet, "/api/target", nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/target = %d, want 405", w.Code)
	}
	if w := req(http.MethodPost, "/api/target", map[string]string{"target": "invalid"}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid target = %d, want 400", w.Code)
	}
	if w := req(http.MethodPost, "/api/target", map[string]string{"target": "plan9/386"}); w.Code != http.StatusBadRequest {
		t.Fatalf("unsupported target = %d, want 400", w.Code)
	}

	// Switch blocked while an AI review is active.
	session.current.api.aiBusy <- struct{}{}
	if w := req(http.MethodPost, "/api/target", map[string]string{"target": "linux/amd64"}); w.Code != http.StatusConflict {
		t.Fatalf("busy AI switch = %d, want 409", w.Code)
	}
	<-session.current.api.aiBusy

	shared := session.current.api.shared
	// Live switch to linux/amd64 bumps revision, keeps comparison identity, and saves preference.
	w = req(http.MethodPost, "/api/target", map[string]string{"target": "linux/amd64"})
	if w.Code != 200 {
		t.Fatalf("POST /api/target = %d: %s", w.Code, w.Body.String())
	}
	if session.current.api.shared != shared {
		t.Fatal("switch replaced the pinned review")
	}
	rev2 := w.Header().Get("X-Vendorseal-Revision")
	if rev2 == "" || rev2 == rev1 {
		t.Fatalf("revision did not advance: %q -> %q", rev1, rev2)
	}
	if got := w.Header().Get("X-Vendorseal-Comparison"); got != comp1 {
		t.Fatalf("target switch changed comparison header: %q -> %q", comp1, got)
	}
	var switchBody struct {
		OK         bool   `json:"ok"`
		Revision   int64  `json:"revision"`
		Comparison int64  `json:"comparison"`
		Target     string `json:"target"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &switchBody); err != nil || !switchBody.OK || switchBody.Comparison != 1 || switchBody.Target != "linux/amd64" {
		t.Fatalf("switch body = %s (%v)", w.Body.String(), err)
	}
	// Repeating the active target is a no-op that preserves both revision and comparison.
	w = req(http.MethodPost, "/api/target", map[string]string{"target": "linux/amd64"})
	if w.Code != 200 || w.Header().Get("X-Vendorseal-Revision") != rev2 || w.Header().Get("X-Vendorseal-Comparison") != comp1 {
		t.Fatalf("no-op target switch = %d rev=%q comp=%q", w.Code, w.Header().Get("X-Vendorseal-Revision"), w.Header().Get("X-Vendorseal-Comparison"))
	}
	switchBody = struct {
		OK         bool   `json:"ok"`
		Revision   int64  `json:"revision"`
		Comparison int64  `json:"comparison"`
		Target     string `json:"target"`
	}{}
	if err := json.Unmarshal(w.Body.Bytes(), &switchBody); err != nil || switchBody.Comparison != 1 {
		t.Fatalf("no-op switch body = %s (%v)", w.Body.String(), err)
	}
	w = req(http.MethodGet, "/api/review", nil)
	if got := w.Header().Get("X-Vendorseal-Comparison"); got != comp1 {
		t.Fatalf("after switch comparison header = %q, want %q", got, comp1)
	}
	idx = webIndex{}
	if err := json.Unmarshal(w.Body.Bytes(), &idx); err != nil {
		t.Fatal(err)
	}
	if idx.AnalysisTarget != "linux/amd64" {
		t.Fatalf("after switch target = %q, want linux/amd64", idx.AnalysisTarget)
	}
	w = req(http.MethodGet, "/api/summary", nil)
	sum = report.ReviewReport{}
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum.Scans.CoverageMarkdown, "Analysis platform — linux/amd64, cgo disabled") {
		t.Fatalf("after switch summary coverage:\n%s", sum.Scans.CoverageMarkdown)
	}

	// Subsequent reload advances comparison identity and preserves the switched target.
	w = req(http.MethodPost, "/api/reload", nil)
	if w.Code != 200 {
		t.Fatalf("POST /api/reload = %d: %s", w.Code, w.Body.String())
	}
	comp2 := w.Header().Get("X-Vendorseal-Comparison")
	if comp2 == "" || comp2 == comp1 {
		t.Fatalf("reload did not advance comparison header: %q -> %q", comp1, comp2)
	}
	w = req(http.MethodGet, "/api/review", nil)
	if got := w.Header().Get("X-Vendorseal-Comparison"); got != comp2 {
		t.Fatalf("reloaded review comparison header = %q, want %q", got, comp2)
	}
	idx = webIndex{}
	if err := json.Unmarshal(w.Body.Bytes(), &idx); err != nil {
		t.Fatal(err)
	}
	if idx.AnalysisTarget != "linux/amd64" {
		t.Fatalf("reload lost target: got %q, want linux/amd64", idx.AnalysisTarget)
	}

	// Invalid config storage must not prevent a live switch.
	session.current.api.shared.checklist.userDir = filepath.Join(dir, "go.mod")
	w = req(http.MethodPost, "/api/target", map[string]string{"target": "windows/amd64"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "only to this session") || session.target().String() != "windows/amd64" {
		t.Fatalf("switch without writable storage: %d %s", w.Code, w.Body.String())
	}
}
