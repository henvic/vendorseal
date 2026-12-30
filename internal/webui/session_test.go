package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestWebSessionReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	userDir := t.TempDir()
	cacheDir := t.TempDir()
	const dep = "example.org/dep"
	const fileA = "vendor/" + dep + "/a.go"
	const fileKeep = "vendor/" + dep + "/keep.go"
	const fileB = "vendor/" + dep + "/b.go"
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	testrepo.Write(t, dir, fileA, "package dep\nconst V = 1\n")
	testrepo.Write(t, dir, fileKeep, "package dep\nconst Keep = true\n")
	testrepo.Git(t, dir, "add", ".")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, fileA, "package dep\nconst V = 2\n")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	open := func(loadCtx context.Context) (*webAPI, error) {
		r, err := review.Open(loadCtx, dir, review.Options{Base: base, IncludeUnchanged: true, Env: testReviewEnv()})
		if err != nil {
			return nil, err
		}
		api := openWebAPI(loadCtx, r, apiConfig{
			project:         "example.org/app",
			base:            base,
			skipCapslock:    true,
			skipGovulncheck: true,
			target:          review.HostTarget(),
			configDir:       userDir,
			cacheDir:        cacheDir,
		})
		return api, nil
	}
	session := newWebSession(open)
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
	})
	if err := session.openInitial(ctx, open); err != nil {
		t.Fatal(err)
	}
	const host = "127.0.0.1:43210"
	access := newWebAccess("example.org/app")
	handler := webHandler(session, host, access)

	call := func(method, path string, body any, origin, token string) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, "http://"+host+"/_vendorseal"+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// Enforce auth, origin, and method checks on /api/reload.
	if w := call(http.MethodGet, "/api/reload", nil, "", access.token); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/reload = %d, want 405", w.Code)
	}
	if w := call(http.MethodPost, "/api/reload", nil, "", access.token); w.Code != http.StatusForbidden {
		t.Fatalf("POST /api/reload without origin = %d, want 403", w.Code)
	}
	if w := call(http.MethodPost, "/api/reload", nil, "http://"+host, "wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/reload with bad token = %d, want 401", w.Code)
	}

	// Initial review is revision 1, comparison 1.
	w := call(http.MethodGet, "/api/review", nil, "", access.token)
	if w.Code != http.StatusOK || w.Header().Get("X-Vendorseal-Revision") != "1" || w.Header().Get("X-Vendorseal-Comparison") != "1" {
		t.Fatalf("initial /api/review: %d rev=%q comp=%q", w.Code, w.Header().Get("X-Vendorseal-Revision"), w.Header().Get("X-Vendorseal-Comparison"))
	}
	var index webIndex
	if err := json.Unmarshal(w.Body.Bytes(), &index); err != nil {
		t.Fatal(err)
	}
	var idA, idKeep int
	for _, f := range index.Files {
		switch f.Path {
		case dep + "/a.go":
			idA = f.ID
		case dep + "/keep.go":
			idKeep = f.ID
		}
	}
	// Mark both a.go and keep.go reviewed.
	if w := call(http.MethodPost, "/api/reviewed", map[string]any{"files": []int{idA, idKeep}, "reviewed": true}, "http://"+host, access.token); w.Code != http.StatusOK {
		t.Fatalf("mark reviewed: %d %s", w.Code, w.Body)
	}

	// Modify a.go and add b.go on disk: a.go now returns 409 until reload.
	testrepo.Write(t, dir, fileA, "package dep\nconst V = 3\n")
	testrepo.Write(t, dir, fileB, "package dep\nconst B = true\n")
	if w := call(http.MethodGet, "/api/file?id=0", nil, "", access.token); w.Code != http.StatusConflict {
		t.Fatalf("stale file read = %d, want 409", w.Code)
	}

	// Reload in-session using the same bearer token.
	w = call(http.MethodPost, "/api/reload", nil, "http://"+host, access.token)
	if w.Code != http.StatusOK || w.Header().Get("X-Vendorseal-Revision") != "2" || w.Header().Get("X-Vendorseal-Comparison") != "2" {
		t.Fatalf("POST /api/reload: %d rev=%q comp=%q body=%s", w.Code, w.Header().Get("X-Vendorseal-Revision"), w.Header().Get("X-Vendorseal-Comparison"), w.Body)
	}
	var reloaded struct {
		OK         bool  `json:"ok"`
		Revision   int64 `json:"revision"`
		Comparison int64 `json:"comparison"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reloaded); err != nil || !reloaded.OK || reloaded.Revision != 2 || reloaded.Comparison != 2 {
		t.Fatalf("reload body = %s (%v)", w.Body, err)
	}

	// Fresh catalog includes b.go, keeps keep.go reviewed, resets a.go reviewed, and serves fresh diffs.
	w = call(http.MethodGet, "/api/review", nil, "", access.token)
	if w.Code != http.StatusOK || w.Header().Get("X-Vendorseal-Revision") != "2" || w.Header().Get("X-Vendorseal-Comparison") != "2" {
		t.Fatalf("reloaded /api/review: %d rev=%q comp=%q", w.Code, w.Header().Get("X-Vendorseal-Revision"), w.Header().Get("X-Vendorseal-Comparison"))
	}
	index = webIndex{}
	if err := json.Unmarshal(w.Body.Bytes(), &index); err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]webFile, len(index.Files))
	for _, f := range index.Files {
		byPath[f.Path] = f
	}
	if _, ok := byPath[dep+"/b.go"]; !ok {
		t.Fatalf("missing newly added b.go after reload: %+v", index.Files)
	}
	if !byPath[dep+"/keep.go"].Reviewed {
		t.Fatal("unchanged keep.go lost its Reviewed mark across reload")
	}
	if byPath[dep+"/a.go"].Reviewed {
		t.Fatal("modified a.go kept its stale Reviewed mark across reload")
	}
	w = call(http.MethodGet, "/api/file?id="+strings.TrimSpace(string(rune('0'+byPath[dep+"/a.go"].ID))), nil, "", access.token)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "+const V = 3") {
		t.Fatalf("reloaded a.go view: %d %s", w.Code, w.Body)
	}
}

func TestWebSessionReloadGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	userDir := t.TempDir()
	cacheDir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
	testrepo.Git(t, dir, "add", ".")
	base := testrepo.Git(t, dir, "write-tree")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var blockOpen chan struct{}
	openEntered := make(chan struct{}, 2)
	var failOpen error
	open := func(loadCtx context.Context) (*webAPI, error) {
		if blockOpen != nil {
			openEntered <- struct{}{}
			<-blockOpen
		}
		if failOpen != nil {
			return nil, failOpen
		}
		r, err := review.Open(loadCtx, dir, review.Options{Base: base, IncludeUnchanged: true, Env: testReviewEnv()})
		if err != nil {
			return nil, err
		}
		api := openWebAPI(loadCtx, r, apiConfig{
			project:         "example.org/app",
			base:            base,
			skipCapslock:    true,
			skipGovulncheck: true,
			target:          review.HostTarget(),
			configDir:       userDir,
			cacheDir:        cacheDir,
		})
		api.index.AIProviders = []ai.Provider{{ID: "codex", Name: "Codex"}}
		return api, nil
	}
	session := newWebSession(open)
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
	})
	if err := session.openInitial(ctx, open); err != nil {
		t.Fatal(err)
	}

	// 1. Refuse reload while an AI review holds aiBusy.
	session.current.api.aiBusy <- struct{}{}
	w := httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Cancel") && !strings.Contains(w.Body.String(), "cancel") {
		t.Fatalf("reload during AI review: %d %s", w.Code, w.Body)
	}
	<-session.current.api.aiBusy

	// 2. While reload is building, concurrent reload and AI review both return 409.
	blockOpen = make(chan struct{})
	failOpen = errors.New("broken go.mod")
	reloadDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		session.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
		reloadDone <- rec
	}()
	select {
	case <-openEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not enter open")
	}
	// Second concurrent reload rejected.
	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already in progress") {
		t.Fatalf("concurrent reload: %d %s", w.Code, w.Body)
	}
	// Starting or continuing an AI review during reload is rejected with a reload message.
	for _, tc := range []struct{ path, body string }{
		{"/api/ai-review", `{"scope":"all","provider":"codex"}`},
		{"/api/ai-job/continue", `{"id":"913bf04c-7332-4158-a7f3-a40e3da83c0a"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		session.ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "reload is in progress") {
			t.Fatalf("POST %s during reload: %d %s", tc.path, w.Code, w.Body)
		}
	}
	close(blockOpen)
	res := <-reloadDone
	blockOpen = nil
	if res.Code != http.StatusInternalServerError || !strings.Contains(res.Body.String(), "broken go.mod") {
		t.Fatalf("failed reload: %d %s", res.Code, res.Body)
	}

	// 3. Failed reload leaves revision 1 intact and allows a subsequent reload to succeed.
	failOpen = nil
	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/review", nil))
	if w.Code != http.StatusOK || w.Header().Get("X-Vendorseal-Revision") != "1" {
		t.Fatalf("snapshot after failed reload: %d rev=%q", w.Code, w.Header().Get("X-Vendorseal-Revision"))
	}

	// 4. An in-flight request holding a ref on revision 1 finishes cleanly while revision 2 swaps in.
	prev := session.current
	prev.refs.Add(1)
	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
	if w.Code != http.StatusOK || w.Header().Get("X-Vendorseal-Revision") != "2" {
		prev.refs.Done()
		t.Fatalf("reload after recovery: %d rev=%q body=%s", w.Code, w.Header().Get("X-Vendorseal-Revision"), w.Body)
	}
	select {
	case <-prev.closed:
		t.Fatal("previous snapshot closed while a handler still held a reference")
	case <-time.After(20 * time.Millisecond):
	}
	prev.refs.Done()
	select {
	case <-prev.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("previous snapshot did not finish closing after handler returned")
	}
	if _, err := os.Stat(filepath.Join(dir, "vendor/example.org/dep/a.go")); err != nil {
		t.Fatalf("reload touched real repo file: %v", err)
	}
}

func TestReloadRangeAndRunHistoryComparison(t *testing.T) {
	t.Parallel()
	userDir := t.TempDir()
	cacheDir := t.TempDir()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	commit := func(msg string) string {
		testrepo.Git(t, dir, "add", "-A")
		testrepo.Git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-q", "-m", msg)
		return testrepo.Git(t, dir, "rev-parse", "HEAD")
	}
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\nconst V = 1\n")
	baseCommit := commit("base")
	testrepo.Git(t, dir, "branch", "-M", "main")

	testrepo.Git(t, dir, "checkout", "-q", "-b", "feature")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\nconst V = 2\n")
	feat1 := commit("feature 1")

	testrepo.Git(t, dir, "checkout", "-q", "main")
	testrepo.Write(t, dir, "README.md", "main moved\n")
	commit("main moved")

	open := func(loadCtx context.Context) (*webAPI, error) {
		r, err := review.Open(loadCtx, dir, review.Options{Range: "main...feature", IncludeUnchanged: true, Env: testReviewEnv()})
		if err != nil {
			return nil, err
		}
		api := openWebAPI(loadCtx, r, apiConfig{
			project:         r.ProjectName(loadCtx),
			skipCapslock:    true,
			skipGovulncheck: true,
			target:          review.HostTarget(),
			configDir:       userDir,
			cacheDir:        cacheDir,
		})
		api.index.AIProviders = []ai.Provider{{ID: "codex", Name: "Codex"}}
		api.shared.aiBatchRun = func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error) {
			return map[int][]review.Note{}, "gpt-test", nil
		}
		return api, nil
	}
	session := newWebSession(open)
	if err := session.openInitial(t.Context(), open); err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var idx webIndex
	w := httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/review", nil))
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &idx) != nil {
		t.Fatalf("GET /api/review: %d %s", w.Code, w.Body)
	}
	if idx.Range != "main...feature" || idx.Base != "main" || idx.Target != "feature" || !idx.MergeBase ||
		idx.BaseCommit != baseCommit || idx.TargetCommit != feat1 || idx.WorkingSource != "Checked-in files" {
		t.Fatalf("range webIndex = %+v", idx)
	}

	// Starting an AI run persists the resolved comparison commits in Agents run history.
	req := httptest.NewRequest(http.MethodPost, "/api/ai-review", strings.NewReader(`{"scope":"all","provider":"codex","model":"gpt-test"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	session.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/ai-review: %d %s", w.Code, w.Body)
	}
	var started webAIJob
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	session.current.api.tasks.wait()

	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/ai-runs?id="+started.ID, nil))
	var rec runRecord
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rec) != nil {
		t.Fatalf("GET /api/ai-runs: %d %s", w.Code, w.Body)
	}
	if rec.Job.Comparison == nil || !rec.Job.Comparison.MergeBase ||
		rec.Job.Comparison.Base != "main" || rec.Job.Comparison.Target != "feature" ||
		rec.Job.Comparison.BaseCommit != baseCommit || rec.Job.Comparison.TargetCommit != feat1 {
		t.Fatalf("persisted run comparison = %+v", rec.Job.Comparison)
	}

	// Advance feature branch and reload in place; targetCommit and changed files update.
	testrepo.Git(t, dir, "checkout", "-q", "feature")
	testrepo.Write(t, dir, "vendor/example.org/dep/b.go", "package dep\nconst B = 1\n")
	feat2 := commit("feature 2")
	testrepo.Git(t, dir, "checkout", "-q", "main")

	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/reload: %d %s", w.Code, w.Body)
	}
	idx = webIndex{}
	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/review", nil))
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &idx) != nil {
		t.Fatalf("GET /api/review after reload: %d %s", w.Code, w.Body)
	}
	if idx.TargetCommit != feat2 || idx.BaseCommit != baseCommit {
		t.Fatalf("reloaded commits = (%q, %q), want (%q, %q)", idx.BaseCommit, idx.TargetCommit, baseCommit, feat2)
	}
	var foundB bool
	for _, f := range idx.Files {
		if f.Path == "example.org/dep/b.go" && f.Status == "A" {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("reloaded range did not pick up new feature commit file b.go: %+v", idx.Files)
	}

	// Mutations carrying a stale X-Vendorseal-Comparison header are rejected.
	stale := httptest.NewRequest(http.MethodPost, "/api/reviewed", strings.NewReader(`{"file":0,"reviewed":true}`))
	stale.Header.Set("Content-Type", "application/json")
	stale.Header.Set("X-Vendorseal-Comparison", "1")
	w = httptest.NewRecorder()
	session.ServeHTTP(w, stale)
	if w.Code != http.StatusConflict {
		t.Fatalf("POST /api/reviewed with stale comparison = %d %s, want 409", w.Code, w.Body)
	}
}

func TestWebSessionReloadCanceledDoesNotInstallDegradedSnapshot(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	userDir := t.TempDir()
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
	base := testrepo.Tree(t, dir)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cancelReq context.CancelFunc
	open := func(loadCtx context.Context) (*webAPI, error) {
		r, err := review.Open(loadCtx, dir, review.Options{Base: base, IncludeUnchanged: true, Env: testReviewEnv()})
		if err != nil {
			return nil, err
		}
		if cancelReq != nil {
			// Simulate client cancellation after review.Open completes, before metadata finishes.
			cancelReq()
		}
		return openWebAPI(loadCtx, r, apiConfig{
			project:         "example.org/app",
			base:            base,
			skipCapslock:    true,
			skipGovulncheck: true,
			target:          review.HostTarget(),
			configDir:       userDir,
		}), nil
	}
	session := newWebSession(open)
	t.Cleanup(func() { _ = session.Close() })
	if err := session.openInitial(ctx, open); err != nil {
		t.Fatal(err)
	}

	reqCtx, stop := context.WithCancel(t.Context())
	cancelReq = stop
	req := httptest.NewRequest(http.MethodPost, "/api/reload", nil).WithContext(reqCtx)
	w := httptest.NewRecorder()
	session.ServeHTTP(w, req)

	w = httptest.NewRecorder()
	session.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/review", nil))
	if w.Code != http.StatusOK || w.Header().Get("X-Vendorseal-Revision") != "1" {
		t.Fatalf("canceled reload replaced healthy snapshot: %d rev=%q", w.Code, w.Header().Get("X-Vendorseal-Revision"))
	}
}

func TestWebSessionStaleEndpoint(t *testing.T) {
	t.Parallel()
	env := testReviewEnv()
	env.DisableWorkspace = false
	dir := testrepo.New(t)
	userDir := t.TempDir()
	origGoMod := "module example.org/app\ngo 1.24\n"
	testrepo.Write(t, dir, "go.mod", origGoMod)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\nconst V = 1\n")
	base := testrepo.Tree(t, dir)

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	open := func(loadCtx context.Context) (*webAPI, error) {
		r, err := review.Open(loadCtx, dir, review.Options{Base: base, IncludeUnchanged: true, Env: env})
		if err != nil {
			return nil, err
		}
		api := openWebAPI(loadCtx, r, apiConfig{
			project:         "example.org/app",
			base:            base,
			skipCapslock:    true,
			skipGovulncheck: true,
			target:          review.HostTarget(),
			configDir:       userDir,
		})
		api.shared.stale.now = clock
		return api, nil
	}
	session := newWebSession(open)
	t.Cleanup(func() { _ = session.Close() })
	if err := session.openInitial(ctx, open); err != nil {
		t.Fatal(err)
	}
	const host = "127.0.0.1:43211"
	access := newWebAccess("example.org/app")
	handler := webHandler(session, host, access)

	getStale := func(token string) (*httptest.ResponseRecorder, webStale) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/_vendorseal/api/stale", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var out webStale
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode /api/stale: %v (%s)", err, w.Body)
			}
		}
		return w, out
	}

	// Auth is enforced.
	if w, _ := getStale(""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/stale = %d, want 401", w.Code)
	}

	// Clean initial check populates the 2s cache.
	w, got := getStale(access.token)
	if w.Code != http.StatusOK || len(got.Files) != 0 {
		t.Fatalf("initial /api/stale = %d %+v", w.Code, got)
	}
	if w.Header().Get("X-Vendorseal-Revision") != "1" || w.Header().Get("X-Vendorseal-Comparison") != "1" {
		t.Fatalf("missing session headers: rev=%q comp=%q", w.Header().Get("X-Vendorseal-Revision"), w.Header().Get("X-Vendorseal-Comparison"))
	}

	// Editing go.mod within the 2s cache TTL returns the cached clean result.
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n// bumped\n")
	now = now.Add(time.Second)
	if _, got := getStale(access.token); len(got.Files) != 0 {
		t.Fatalf("within cache TTL /api/stale = %+v, want cached empty", got)
	}

	// After 2s TTL expires, the fresh check reports go.mod.
	now = now.Add(2 * time.Second)
	if _, got := getStale(access.token); len(got.Files) != 1 || got.Files[0] != "go.mod" {
		t.Fatalf("after TTL /api/stale = %+v, want [go.mod]", got)
	}

	// Switching analysis target keeps the shared comparison staleness intact.
	targetReq := httptest.NewRequest(http.MethodPost, "http://"+host+"/_vendorseal/api/target", strings.NewReader(`{"target":"linux/amd64"}`))
	targetReq.Header.Set("Authorization", "Bearer "+access.token)
	targetReq.Header.Set("Origin", "http://"+host)
	targetReq.Header.Set("Content-Type", "application/json")
	tw := httptest.NewRecorder()
	handler.ServeHTTP(tw, targetReq)
	if tw.Code != http.StatusOK {
		t.Fatalf("POST /api/target = %d %s", tw.Code, tw.Body)
	}
	if _, got := getStale(access.token); len(got.Files) != 1 || got.Files[0] != "go.mod" {
		t.Fatalf("after target switch /api/stale = %+v, want [go.mod]", got)
	}

	// Reloading captures the new go.mod baseline and clears staleness immediately.
	reloadReq := httptest.NewRequest(http.MethodPost, "http://"+host+"/_vendorseal/api/reload", nil)
	reloadReq.Header.Set("Authorization", "Bearer "+access.token)
	reloadReq.Header.Set("Origin", "http://"+host)
	rw := httptest.NewRecorder()
	handler.ServeHTTP(rw, reloadReq)
	if rw.Code != http.StatusOK {
		t.Fatalf("POST /api/reload = %d %s", rw.Code, rw.Body)
	}
	if _, got := getStale(access.token); len(got.Files) != 0 {
		t.Fatalf("after reload /api/stale = %+v, want empty", got)
	}
}
