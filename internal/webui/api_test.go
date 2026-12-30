package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func buildWebAPI(ctx context.Context, r *review.Session, project, base, module string, skipCapslock, skipGovulncheck bool) *webAPI {
	userDir, _ := os.UserConfigDir()
	cacheDir, _ := os.UserCacheDir()
	return openWebAPI(ctx, r, apiConfig{
		project:         project,
		base:            base,
		module:          module,
		skipCapslock:    skipCapslock,
		skipGovulncheck: skipGovulncheck,
		target:          review.HostTarget(),
		configDir:       userDir,
		cacheDir:        cacheDir,
	})
}

func newWebAPI(ctx context.Context, r *review.Session, base, module string) *webAPI {
	return buildWebAPI(ctx, r, r.ProjectName(ctx), base, module, false, false)
}

func testReviewEnv() review.Env {
	return review.Env{
		Path:         os.Getenv("PATH"),
		GitExecPath:  os.Getenv("GIT_EXEC_PATH"),
		ToolchainEnv: testrepo.ToolchainEnv(),
	}
}

func openFixture(t *testing.T, dir, base string, all bool) (*review.Session, error) {
	t.Helper()
	testrepo.EnsureModule(t, dir)
	return review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: all, Env: testReviewEnv()})
}

func webRequest(t *testing.T, h http.Handler, path string, body any, want int, dst any) {
	t.Helper()
	method := http.MethodGet
	var b bytes.Buffer
	if body != nil {
		method = http.MethodPost
		if err := json.NewEncoder(&b).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &b)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body, want)
	}
	if dst != nil {
		if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReviewedFiles(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	userDir := t.TempDir()
	const dep = "example.org/dep"
	const prefix = "vendor/" + dep + "/"
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	testrepo.Write(t, dir, prefix+"deleted.go", "old\n")
	testrepo.Write(t, dir, prefix+"same.go", "unchanged\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	if err := os.Remove(filepath.Join(dir, prefix+"deleted.go")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, prefix+"added.go", "new\n")
	open := func(module string) (*webAPI, *http.ServeMux) {
		t.Helper()
		r, err := openFixture(t, dir, base, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		api := newWebAPI(t.Context(), r, base, module)
		api.shared.checklist.userDir = userDir
		mux := http.NewServeMux()
		api.routes(mux)
		return api, mux
	}
	catalog := func(mux *http.ServeMux) webIndex {
		t.Helper()
		var index webIndex
		webRequest(t, mux, "/api/review", nil, 200, &index)
		return index
	}
	mark := func(mux *http.ServeMux, id int, reviewed bool, status int) {
		t.Helper()
		var result struct{ Reviewed *bool }
		webRequest(t, mux, "/api/reviewed", map[string]any{"file": id, "reviewed": reviewed}, status, &result)
		if status == http.StatusOK && (result.Reviewed == nil || *result.Reviewed != reviewed) {
			t.Fatalf("unexpected response for reviewed=%t: %+v", reviewed, result)
		}
	}
	api, mux := open(dep)
	index := catalog(mux)
	if len(index.Files) != 3 || index.Files[0].Status != "A" || index.Files[1].Status != "D" || index.Files[2].Status != "=" || index.ChecklistError != "" {
		t.Fatalf("unexpected initial index: %+v", index)
	}
	for _, f := range index.Files {
		if f.Reviewed {
			t.Fatalf("new checklist contains mark for %s", f.Path)
		}
		mark(mux, f.ID, true, 200)
	}
	mark(mux, 2, false, 200)
	if got := catalog(mux).Files; !got[0].Reviewed || !got[1].Reviewed || got[2].Reviewed {
		t.Fatalf("clearing an unchanged file affected the wrong marks: %+v", got)
	}
	mark(mux, 2, true, 200)
	for _, body := range []any{map[string]int{"file": 0}, map[string]bool{"reviewed": true}, map[string]any{"file": -1, "reviewed": false}} {
		webRequest(t, mux, "/api/reviewed", body, 400, nil)
	}
	testrepo.Write(t, dir, prefix+"added.go", "edited\n")
	mark(mux, 0, true, 409)
	mark(mux, 0, false, 409)
	_, reopened := open("")
	resumed := catalog(reopened)
	if len(resumed.Files) != 4 || resumed.ChecklistError != "" {
		t.Fatalf("unexpected full catalog on reopen: %+v", resumed)
	}
	for _, f := range resumed.Files {
		want := f.Path == dep+"/deleted.go" || f.Path == dep+"/same.go"
		if f.Reviewed != want {
			t.Errorf("reopened %s reviewed=%t, want %t", f.Path, f.Reviewed, want)
		}
	}
	// Validate the full selection before writing. A stale snapshot in an otherwise
	// valid request is reported separately so the remaining files can be saved.
	webRequest(t, mux, "/api/reviewed", map[string]any{"files": []int{1, -1}, "reviewed": false}, 400, nil)
	if !catalog(mux).Files[1].Reviewed {
		t.Fatal("invalid batch cleared a valid mark")
	}
	var result struct{ Saved, Stale []int }
	webRequest(t, mux, "/api/reviewed", map[string]any{"files": []int{0, 1}, "reviewed": false}, 200, &result)
	if !slices.Equal(result.Saved, []int{1}) || !slices.Equal(result.Stale, []int{0}) {
		t.Fatalf("unexpected batch result: %+v", result)
	}
	if got := catalog(mux).Files; got[1].Reviewed || !got[2].Reviewed {
		t.Fatalf("bulk update affected the wrong marks: %+v", got)
	}
	webRequest(t, mux, "/api/reviewed", map[string]any{"files": []int{1}, "reviewed": true}, 200, nil)
	if !catalog(mux).Files[1].Reviewed {
		t.Fatal("bulk review mark was not saved")
	}
	testrepo.Write(t, dir, prefix+"deleted.go", "recreated\n")
	mark(mux, 1, true, 409)
	api.shared.files[0].GeneratedManifest = true
	mark(mux, 0, false, 400)
	api.shared.checklist.userDir = dir // an untrusted checkout cannot store private state
	if got := catalog(mux); got.ChecklistError == "" || got.Warning == "" || len(got.Files) != 3 {
		t.Errorf("unavailable private storage should still return the file catalog: %+v", got)
	}
	var view webView
	webRequest(t, mux, "/api/file?id=2", nil, 200, &view)
	if view.Warning == "" || len(view.Source) != 1 {
		t.Errorf("unavailable private storage should still return the file view: %+v", view)
	}
}

func TestProjectScanSurvivesNavigation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := &webAPI{shared: &sharedReview{}, scan: make(chan struct{}, 1)}
		var scanner webScanner[int]
		complete := make(chan struct{})
		calls := 0
		run := func(ctx context.Context, _ string, _ *review.Session) (int, error) {
			calls++
			select {
			case <-complete:
				return 42, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		request := func(ctx context.Context) {
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
			report, err := scanner.projectReport(a, r, webScanTimeout, run)
			if report != 42 || err != nil {
				t.Errorf("shared scan returned %d, %v", report, err)
			}
		}
		tab, leave := context.WithCancel(t.Context())
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := httptest.NewRequestWithContext(tab, method, "/", nil)
			_, err := scanner.projectReport(a, r, webScanTimeout, run)
			if e, ok := errors.AsType[webError](err); !ok || e.status != http.StatusConflict || scanner.scan != nil {
				t.Fatalf("%s without a scan: %v", method, err)
			}
		}
		left := make(chan error, 1)
		go func() {
			r := httptest.NewRequestWithContext(tab, http.MethodPost, "/", nil)
			_, err := scanner.projectReport(a, r, webScanTimeout, run)
			left <- err
		}()
		synctest.Wait()
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Fatalf("first request after navigation: %v", err)
		}
		go request(t.Context())
		synctest.Wait()
		close(complete)
		synctest.Wait()

		// A cached report is available while another project analyzer is running.
		a.scan <- struct{}{}
		request(t.Context())
		if calls != 1 {
			t.Errorf("ran scanner %d times, want one", calls)
		}
	})
}

func TestProjectScanQueueAndRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := &webAPI{shared: &sharedReview{}, scan: make(chan struct{}, 1)}
		scanner := webScanner[int]{binary: "capslock"}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		request := func(run func(context.Context, string, *review.Session) (int, error)) error {
			_, err := scanner.projectReport(a, r, time.Minute, run)
			return err
		}
		a.scan <- struct{}{}
		done := make(chan error, 1)
		go func() {
			done <- request(func(ctx context.Context, _ string, _ *review.Session) (int, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) != time.Minute {
					t.Errorf("queued scan has %v left", time.Until(deadline))
				}
				panic("fixture")
			})
		}()
		time.Sleep(2 * time.Minute)
		<-a.scan
		const want = "capslock analysis failed unexpectedly"
		if err := <-done; err == nil || err.Error() != want {
			t.Fatalf("recovered scanner panic: got %v, want %q", err, want)
		}
		// GET reports the retained failure directly instead of 409 Conflict.
		getReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		if _, err := scanner.projectReport(a, getReq, time.Minute, func(context.Context, string, *review.Session) (int, error) {
			t.Fatal("GET must not restart a failed scan")
			return 0, nil
		}); err == nil || err.Error() != want {
			t.Fatalf("GET after failed scan: got %v, want %q", err, want)
		}
		err := request(func(ctx context.Context, _ string, _ *review.Session) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		})
		if timeout, ok := errors.AsType[webError](err); !ok || timeout.status != http.StatusGatewayTimeout {
			t.Fatalf("running scan timeout: %v", err)
		}
		if err := request(func(context.Context, string, *review.Session) (int, error) { return 7, nil }); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got, ok := scanner.cachedReport(); !ok || got != 7 {
			t.Fatalf("cached retry: %d, %t", got, ok)
		}
	})
}

func TestIndependentScannerQueues(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := buildWebAPI(t.Context(), &review.Session{Project: review.Project{Dir: t.TempDir()}}, "", "", "", false, false)
		if a.capslock.queue == nil || a.govulncheck.queue == nil || a.capslock.queue == a.govulncheck.queue {
			t.Fatalf("capslock and govulncheck should have independent queues")
		}
		blockCaps := make(chan struct{})
		capsStarted := make(chan struct{})
		capsDone := make(chan error, 1)
		go func() {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			_, err := a.capslock.projectReport(a, r, webScanTimeout, func(ctx context.Context, _ string, _ *review.Session) (analysis.CapabilityScan, error) {
				close(capsStarted)
				<-blockCaps
				return analysis.CapabilityScan{}, nil
			})
			capsDone <- err
		}()
		<-capsStarted
		if _, status := a.capslock.snapshot(); status != "running" {
			t.Fatal("expected capslock scan to be running while in flight")
		}
		// govulncheck completes without waiting for the blocked capslock scan.
		vulnReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		report, err := a.govulncheck.projectReport(a, vulnReq, webScanTimeout, func(context.Context, string, *review.Session) (analysis.VulnReport, error) {
			return analysis.VulnReport{Findings: []analysis.Vulnerability{{ID: "GO-2026-0001"}}}, nil
		})
		if err != nil || len(report.Findings) != 1 {
			t.Fatalf("govulncheck while capslock is running: %+v, %v", report, err)
		}
		close(blockCaps)
		if err := <-capsDone; err != nil {
			t.Fatalf("capslock scan: %v", err)
		}
		if _, status := a.capslock.snapshot(); status == "running" {
			t.Fatal("expected capslock scan to finish after completion")
		}
	})
}

func TestInsightsCompare(t *testing.T) {
	t.Parallel()
	const module = "github.com/henvic/httpretty"
	const compare = "https://deps.dev/go/github.com%2Fhenvic%2Fhttpretty/v0.1.1/compare?v2=v0.2.0"
	for _, tc := range []struct{ old, new, want string }{
		{"v0.1.1", "v0.2.0", compare},
		{"", "v0.2.0", ""},
		{"v0.1.1", "", ""},
		{"v0.1.1", "v0.1.1", ""},
		{"v0.1.1", "v0.2.0 => ../local", ""},
		{"v0.1.1", "v0.2.0 => example.org/fork v0.2.0", ""},
		{"v0.1.1", "v0.0.0 => " + module + " v0.2.0", compare},
		{"v0.1.1 => example.org/fork v0.0.0-20260102030405-123456789abc", "v0.1.1 => example.org/fork v2.0.0+incompatible",
			"https://deps.dev/go/example.org%2Ffork/v0.0.0-20260102030405-123456789abc/compare?v2=v2.0.0%2Bincompatible"},
		{"v0.1.1", "main", ""},
		{"v0.1.1 => example.org/../fork v1.0.0", "v0.2.0 => example.org/../fork v1.1.0", ""},
		{"v0.1.1 => local/fork v1.0.0", "v0.2.0 => local/fork v1.1.0", ""},
	} {
		if got := insightsCompare(review.Change{Module: module, OldVersion: tc.old, NewVersion: tc.new}); got != tc.want {
			t.Errorf("comparing %q to %q: got %q, want %q", tc.old, tc.new, got, tc.want)
		}
	}
}

func TestWebReviewAndSharedNotes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const dep = "example.org/dep"
	const project = "github.com/henvic/pgxtutorial"
	const path = "vendor/" + dep + "/file.go"
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module \""+project+"\" // review target\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	testrepo.Write(t, dir, path, "old\nkeep\n")
	testrepo.Write(t, dir, "vendor/"+dep+"/same.go", "package same\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.1.0\n"+dep+"\n")
	testrepo.Write(t, dir, path, "\tupdated\tvalue\u202e\nkeep\n")
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mux := http.NewServeMux()
	api := newWebAPI(t.Context(), r, base, dep)
	api.shared.checklist.userDir = t.TempDir()
	api.routes(mux)
	var index webIndex
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if index.Build.Version == "" || index.Build.GoVersion != runtime.Version() || index.Build.Platform != runtime.GOOS+"/"+runtime.GOARCH {
		t.Errorf("unexpected build details in review response: %+v", index.Build)
	}
	if index.BaseSource != "Checked-in files" || index.WorkingSource != "Local files" {
		t.Errorf("dependency sources = %q → %q", index.BaseSource, index.WorkingSource)
	}
	if index.Project != project || index.Base != base || len(index.Files) != 2 || index.Files[0].Path != dep+"/file.go" || index.Files[1].Status != "=" {
		t.Fatalf("module-scoped catalog: %+v", index)
	}
	if got := index.Files[0].DocURL; got != "https://pkg.go.dev/example.org/dep@v1.1.0" {
		t.Errorf("documentation link in file catalog: %q", got)
	}
	var view webView
	webRequest(t, mux, "/api/file?id=1", nil, 200, &view)
	if len(view.Rows) != 0 || len(view.Source) != 1 || view.Source[0] != "package same" {
		t.Fatalf("unchanged source: %+v", view)
	}
	webRequest(t, mux, "/api/file?id=2", nil, 404, nil)
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if want := "https://deps.dev/go/example.org%2Fdep/v1.0.0/compare?v2=v1.1.0"; view.CompareURL != want || index.ModuleComparisons[dep] != want {
		t.Fatalf("file comparison %q and module comparison %q, want %q", view.CompareURL, index.ModuleComparisons[dep], want)
	}
	if len(view.Source) != 2 || view.Source[0] != "\tupdated\tvalue⟦U+202E⟧" || len(view.Rows) < 3 || view.Rows[len(view.Rows)-2] != (webRow{New: 1, Text: "+\tupdated\tvalue⟦U+202E⟧"}) {
		t.Fatalf("changed source and rows: %+v", view)
	}
	file := 0
	const comment = "value\u202e\nsecond\tline"
	change := webNoteChange{Action: "add", File: &file, PatchID: view.PatchID, Range: "old 1 – 2", Comment: comment}
	for _, tc := range []struct{ location, comment, message string }{
		{"1:", comment, "enter a line or range"},
		{"1 extra", comment, "enter a line or range"},
		{"1-2", " \n\t", "enter a comment"},
		{"2-1", comment, "invalid ending line"},
		{"1-20", comment, "within one displayed diff hunk"},
	} {
		invalid := change
		invalid.Range, invalid.Comment = tc.location, tc.comment
		var problem map[string]string
		webRequest(t, mux, "/api/notes", invalid, 422, &problem)
		if !strings.Contains(problem["error"], tc.message) {
			t.Errorf("range %q, comment %q: %s", tc.location, tc.comment, problem["error"])
		}
	}
	webRequest(t, mux, "/api/notes", change, 200, nil)
	book, err := api.openNotebook(t.Context())
	if err != nil || len(book.Notes) != 1 || book.Notes[0].Comment != comment || book.Notes[0].Path != path || !book.Notes[0].Old {
		t.Fatalf("saved note: %+v, %v", book, err)
	}
	var list struct {
		Count, Open int
		Notes       []webNote
	}
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if list.Count != 1 || list.Open != 1 || len(list.Notes) != 1 || list.Notes[0].Comment != "value⟦U+202E⟧\nsecond\tline" || list.Notes[0].RawComment != comment || list.Notes[0].End != 2 {
		t.Fatalf("listed notes: %+v", list)
	}
	n := list.Notes[0]
	if n.CreatedAt.IsZero() || !n.CreatedAt.Equal(book.Notes[0].CreatedAt) {
		t.Fatalf("listed creation time = %v, notebook = %v", n.CreatedAt, book.Notes[0].CreatedAt)
	}
	t.Run("resolve and reopen", func(t *testing.T) {
		if n.Resolved || n.PatchID != view.PatchID {
			t.Fatalf("new note: %+v", n)
		}
		action := webNoteChange{Action: "resolve", File: &file, PatchID: n.PatchID, ID: n.ID, Version: n.Version}
		var resolved webNote
		webRequest(t, mux, "/api/notes", action, 200, &resolved)
		if !resolved.Resolved || resolved.Version == n.Version || resolved.ID != n.ID || resolved.RawComment != n.RawComment {
			t.Fatalf("resolved note: %+v", resolved)
		}
		if !resolved.CreatedAt.Equal(n.CreatedAt) {
			t.Errorf("resolving a note changed its creation time from %v to %v", n.CreatedAt, resolved.CreatedAt)
		}
		webRequest(t, mux, "/api/notes", action, 409, nil)
		var saved struct {
			Count, Open int
			Notes       []webNote
		}
		webRequest(t, mux, "/api/notes", nil, 200, &saved)
		if saved.Count != 1 || saved.Open != 0 || len(saved.Notes) != 1 || saved.Notes[0] != resolved {
			t.Fatalf("listed resolved notes: %+v", saved)
		}
		var summary struct{ Count, Open int }
		webRequest(t, mux, "/api/notes?summary=1", nil, 200, &summary)
		if summary.Count != 1 || summary.Open != 0 {
			t.Fatalf("summary with resolved note: %+v", summary)
		}
		action.Action, action.Version = "reopen", resolved.Version
		var reopened webNote
		webRequest(t, mux, "/api/notes", action, 200, &reopened)
		if reopened.Resolved || reopened.Version == resolved.Version || reopened.ID != n.ID {
			t.Fatalf("reopened note: %+v", reopened)
		}
		webRequest(t, mux, "/api/notes?summary=1", nil, 200, &summary)
		if summary.Count != 1 || summary.Open != 1 {
			t.Fatalf("summary with reopened note: %+v", summary)
		}
		n = reopened
	})
	change.Action, change.ID, change.Version, change.Range, change.Comment = "edit", n.ID, n.Version, "1 - 2", "15: new note"
	stale := change
	stale.Version = "stale"
	webRequest(t, mux, "/api/notes", stale, 409, nil)
	stale.Range = "1: embedded comment"
	webRequest(t, mux, "/api/notes", stale, 422, nil)
	lock := filepath.Join(review.NotesPath(api.shared.checklist.userDir, api.shared.checklist.project), book.Notes[0].Filename()+".tmp")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	webRequest(t, mux, "/api/notes", change, 409, nil)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	// Two tabs submit edits based on the same version.
	payload, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/api/notes", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			codes <- w.Code
		}()
	}
	if first, second := <-codes, <-codes; min(first, second) != 200 || max(first, second) != 409 {
		t.Fatalf("concurrent edits returned %d and %d", first, second)
	}
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if len(view.Notes) != 1 || view.Notes[0].Old || view.Notes[0].End != 2 || view.Notes[0].Comment != "15: new note" || view.Notes[0].ID != n.ID || view.Notes[0].Version == n.Version {
		t.Fatalf("edited inline note: %+v", view.Notes)
	}
	if !view.Notes[0].CreatedAt.Equal(n.CreatedAt) {
		t.Errorf("editing a note changed its creation time from %v to %v", n.CreatedAt, view.Notes[0].CreatedAt)
	}
	change.Action = "delete"
	webRequest(t, mux, "/api/notes", change, 409, nil) // a tab still showing the original note
	change.Version = view.Notes[0].Version
	webRequest(t, mux, "/api/notes", change, 200, nil)
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if len(list.Notes) != 0 {
		t.Fatalf("notes after deletion: %+v", list.Notes)
	}

	change.Action, change.Range, change.Comment, change.PatchID = "add", "1", "note", "stale patch"
	webRequest(t, mux, "/api/notes", change, 409, nil)
	change.PatchID = view.PatchID
	file = 1
	webRequest(t, mux, "/api/notes", change, 400, nil)
	file = 0
	// The notebook root becomes unavailable between reading and saving.
	unwritable := &review.Notebook{UserDir: filepath.Join(dir, path), Repo: dir, Project: dir}
	_, err = api.changeNote(t.Context(), unwritable, change)
	w := httptest.NewRecorder()
	webJSON(w, nil, err)
	if w.Code != 500 {
		t.Fatalf("storage failure: got %d, %v", w.Code, err)
	}
	testrepo.Write(t, dir, path, "newer working copy\n")
	var problem map[string]string
	webRequest(t, mux, "/api/notes", change, 409, &problem)
	if !strings.Contains(problem["error"], "changed since opening") {
		t.Fatalf("stale file: %v", problem)
	}
}

func TestWebNoteCreationTime(t *testing.T) {
	t.Parallel()
	n := review.Note{Start: 1, End: 1, Comment: "Check this call.", Tool: "codex"}
	undated, err := json.Marshal(displayWebNote(0, n))
	if err != nil || bytes.Contains(undated, []byte(`"createdAt"`)) {
		t.Fatalf("undated note: %s, %v", undated, err)
	}
	n.CreatedAt = time.Date(2026, 12, 7, 11, 0, 0, 123, time.FixedZone("CET", 3600))
	first := displayWebNote(0, n)
	raw, err := json.Marshal(first)
	if err != nil || !bytes.Contains(raw, []byte(`"createdAt":"2026-12-07T10:00:00.000000123Z"`)) {
		t.Fatalf("dated note: %s, %v", raw, err)
	}
	n.CreatedAt = n.CreatedAt.Add(time.Nanosecond)
	recreated := displayWebNote(0, n)
	if first.ID != recreated.ID || first.Version == recreated.Version {
		t.Fatal("a recreated finding should retain its ID and get a new version")
	}
}

func TestWebMixedDiffNote(t *testing.T) {
	t.Parallel()
	const file = "example.org/dep/file.go"
	common := strings.Repeat("// unchanged\n", 37)
	const tail = "// after\n"
	a := scopedAIWeb(t,
		map[string]string{file: common + "old first\nold second\n" + tail},
		map[string]string{file: strings.Repeat("// inserted\n", 6) + common + "new first\nnew second\n" + tail},
	)
	mux := http.NewServeMux()
	a.routes(mux)
	const fileURL = "/api/file?id=0"
	var view webView
	webRequest(t, mux, fileURL, nil, 200, &view)
	id := 0
	change := webNoteChange{Action: "add", File: &id, PatchID: view.PatchID, Range: "old 38-39 → new 44-45", Comment: "Check this replacement."}
	for _, invalidRange := range []string{"new 1-43 → old 38", "old 38 → new 45", "old 38-39 → new 44-45: extra"} {
		invalid := change
		invalid.Range = invalidRange
		webRequest(t, mux, "/api/notes", invalid, 422, nil)
	}
	source := change
	source.PatchID, source.SourceID = "", view.SourceID
	webRequest(t, mux, "/api/notes", source, 422, nil)
	webRequest(t, mux, "/api/notes", change, 200, nil)

	var list struct{ Notes []listedNote }
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if len(list.Notes) != 1 {
		t.Fatalf("findings after adding one mixed note: %+v", list.Notes)
	}
	n := list.Notes[0]
	if !n.Old || n.Start != 38 || n.End != 39 || n.OtherStart != 44 || n.OtherEnd != 45 || n.PatchID != view.PatchID || n.SourceID != "" || n.Comment != change.Comment {
		t.Fatalf("mixed note: %+v", n)
	}
	want := []excerptLine{{38, 0, "del", "old first", 13, 2, 44}, {39, 0, "del", "old second", 14, 2, 44}, {0, 44, "add", "new first", 15, 2, 0}, {0, 45, "add", "new second", 16, 2, 0}}
	if n.Excerpt == nil || !slices.Equal(n.Excerpt.Lines, want) {
		t.Fatalf("mixed note excerpt = %+v", n.Excerpt)
	}
	change.Action, change.ID, change.Version = "edit", n.ID, n.Version
	change.Range = "old 39 → new 44"
	webRequest(t, mux, "/api/notes", change, 200, nil)
	var reopened webView
	webRequest(t, mux, fileURL, nil, 200, &reopened)
	if len(reopened.Notes) != 1 {
		t.Fatalf("notes after editing: %+v", reopened.Notes)
	}
	edited := reopened.Notes[0]
	if !edited.Old || edited.Start != 39 || edited.End != 39 || edited.OtherStart != 44 || edited.OtherEnd != 44 || edited.ID != n.ID || edited.Version == n.Version {
		t.Fatalf("edited mixed note: %+v", edited)
	}
}

func TestWebConcurrentFileReads(t *testing.T) {
	t.Parallel()
	const file = "example.org/dep/a.go"
	a := scopedAIWeb(t, nil, map[string]string{file: "package dep\n"})
	mux := http.NewServeMux()
	a.routes(mux)
	const path = "/api/file?id=0"
	start := make(chan struct{})
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			<-start
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			var view webView
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != http.StatusOK || view.PatchID == "" {
				t.Errorf("concurrent read returned %d: %s", w.Code, w.Body)
			}
		})
	}
	close(start)
	readers.Wait()

	// A cached diff must still honor cancellation and changes on disk.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), context.Canceled.Error()) {
		t.Errorf("canceled cached read returned %d: %s", w.Code, w.Body)
	}
	testrepo.Write(t, a.shared.review.Dir, "vendor/"+file, "package changed\n")
	webRequest(t, mux, path, nil, http.StatusConflict, nil)
}

func TestWebFullFileNote(t *testing.T) {
	t.Parallel()
	const dep = "github.com/henvic/pgtools"
	const path = "vendor/" + dep + "/sqltest/quick.go"
	source := strings.Repeat("// unchanged\n", 26) + "package sqltest\n"
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v0.3.0\n"+dep+"/sqltest\n")
	testrepo.Write(t, dir, path, source)
	base := testrepo.Tree(t, dir)
	open := func() *http.ServeMux {
		t.Helper()
		r, err := openFixture(t, dir, base, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		mux := http.NewServeMux()
		newWebAPI(t.Context(), r, base, dep).routes(mux)
		return mux
	}
	mux := open()
	file := 0
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if view.PatchID != "" || view.SourceID == "" || len(view.Source) != 27 {
		t.Fatalf("unchanged file: %+v", view)
	}
	change := webNoteChange{File: &file, Action: "add", Range: "25-27", Comment: "Check this range."}
	webRequest(t, mux, "/api/notes", change, 400, nil)
	change.SourceID, change.PatchID = view.SourceID, "ambiguous"
	webRequest(t, mux, "/api/notes", change, 400, nil)
	change.PatchID = ""
	webRequest(t, mux, "/api/notes", change, 200, nil)
	var list struct {
		Count          int
		Notes          []listedNote
		OtherDiffNotes []webOtherDiffNote
	}
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if list.Count != 1 || len(list.Notes) != 1 {
		t.Fatalf("listing after save: %+v", list)
	}
	n := list.Notes[0]
	if n.SourceID != view.SourceID || n.PatchID != "" || n.Start != 25 || n.End != 27 {
		t.Fatalf("saved note: %+v", n)
	}
	want := []excerptLine{{0, 25, "source", "// unchanged", 25, 0, 0}, {0, 26, "source", "// unchanged", 26, 0, 0}, {0, 27, "source", "package sqltest", 27, 0, 0}}
	if n.Excerpt == nil || !slices.Equal(n.Excerpt.Lines, want) {
		t.Fatalf("source note excerpt = %+v", n.Excerpt)
	}
	change.Action, change.ID, change.Version = "edit", n.ID, n.Version
	change.Range = "27-28"
	webRequest(t, mux, "/api/notes", change, 422, nil)
	change.Range = "old 27"
	webRequest(t, mux, "/api/notes", change, 422, nil)
	change.Range = "27"
	webRequest(t, mux, "/api/notes", change, 200, nil)
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if len(view.Notes) != 1 || view.Notes[0].Start != 27 {
		t.Fatalf("edited full-file note: %+v", view.Notes)
	}
	change.Action, change.Version = "resolve", view.Notes[0].Version
	var resolved webNote
	webRequest(t, mux, "/api/notes", change, 200, &resolved)
	if !resolved.Resolved || resolved.SourceID != n.SourceID {
		t.Fatalf("resolved note: %+v", resolved)
	}

	// Reopen against a different base. Line 27 stays outside the new diff.
	testrepo.Write(t, dir, path, "// old first line\n"+strings.TrimPrefix(source, "// unchanged\n"))
	testrepo.Git(t, dir, "add", path)
	base = testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, path, source)
	mux = open()
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if view.PatchID == "" || len(view.Notes) != 1 || view.Notes[0] != resolved {
		t.Fatalf("same contents with a different diff: %+v", view)
	}
	change.Action, change.Version = "reopen", resolved.Version
	change.PatchID, change.SourceID = view.PatchID, ""
	webRequest(t, mux, "/api/notes", change, 409, nil)
	change.PatchID, change.SourceID = "", resolved.SourceID
	webRequest(t, mux, "/api/notes", change, 200, nil)

	testrepo.Write(t, dir, path, source+"// new content\n")
	webRequest(t, mux, "/api/notes", change, 409, nil)
	mux = open()
	webRequest(t, mux, "/api/notes", change, 409, nil)
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if list.Count != 0 || len(list.OtherDiffNotes) != 1 || list.OtherDiffNotes[0].SourceID != n.SourceID {
		t.Fatalf("historical full-file note: %+v", list)
	}
	testrepo.Write(t, dir, path, source)
	mux = open()
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if len(view.Notes) != 1 || view.Notes[0].ID != n.ID {
		t.Fatalf("restored file: %+v", view.Notes)
	}
	change.Action, change.Version = "delete", view.Notes[0].Version
	webRequest(t, mux, "/api/notes", change, 200, nil)
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if list.Count != 0 || len(list.OtherDiffNotes) != 0 {
		t.Fatalf("listing after deletion: %+v", list)
	}
}

func TestWebWorkspaceName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.work", "go 1.24\nuse ./app\n")
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\n")
	api := newWebAPI(t.Context(), &review.Session{Project: review.Project{Dir: dir}}, "", "")
	if api.index.Project != filepath.Base(dir) {
		t.Errorf("workspace name: got %q, want %q", api.index.Project, filepath.Base(dir))
	}
}

func TestWebNoteFromAnotherDiff(t *testing.T) {
	t.Parallel()
	const dep = testrepo.Module
	const path = "vendor/" + dep + "/file.go"
	const comment = "Check value\u202e\nsecond line."
	dir := testrepo.New(t)
	middle := strings.Repeat("context\n", 24)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	testrepo.Write(t, dir, path, "before\n"+middle+"end\n")
	base := testrepo.Tree(t, dir)
	first := "after\n" + middle + "end\n"
	open := func(source string) *http.ServeMux {
		t.Helper()
		testrepo.Write(t, dir, path, source)
		r, err := openFixture(t, dir, base, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		mux := http.NewServeMux()
		newWebAPI(t.Context(), r, base, dep).routes(mux)
		return mux
	}
	mux := open(first)
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	file := 0
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "add", File: &file, PatchID: view.PatchID, Range: "old 1", Comment: comment}, 200, nil)
	type listing struct {
		Count          int
		Notes          []webNote
		OtherDiffNotes []webOtherDiffNote
	}
	var original listing
	webRequest(t, mux, "/api/notes", nil, 200, &original)
	if original.Count != 1 || len(original.Notes) != 1 || len(original.OtherDiffNotes) != 0 {
		t.Fatalf("original listing = %+v", original)
	}
	n := original.Notes[0]
	mux = open(first + "another hunk\n")
	var other listing
	webRequest(t, mux, "/api/notes", nil, 200, &other)
	want := webOtherDiffNote{Path: dep + "/file.go", webAnnotation: webAnnotation{
		Old: true, Start: 1, End: 1, Comment: "Check value⟦U+202E⟧\nsecond line.",
	}}
	if other.Count != 0 || len(other.Notes) != 0 || len(other.OtherDiffNotes) != 1 || other.OtherDiffNotes[0] != want {
		t.Fatalf("other diff listing = %+v, want %+v", other, want)
	}
	var summary map[string]int
	webRequest(t, mux, "/api/notes?summary=1", nil, 200, &summary)
	if count, ok := summary["count"]; !ok || count != 0 {
		t.Fatalf("other diff summary = %+v", summary)
	}
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if len(view.Notes) != 0 || view.PatchID == n.PatchID {
		t.Fatalf("other diff file contains original annotation: %+v", view)
	}
	webRequest(t, mux, "/api/notes", webNoteChange{
		Action: "delete", File: &file, PatchID: view.PatchID, ID: n.ID, Version: n.Version,
	}, 409, nil)
	var restored listing
	webRequest(t, open(first), "/api/notes", nil, 200, &restored)
	if restored.Count != 1 || len(restored.Notes) != 1 || restored.Notes[0] != n || len(restored.OtherDiffNotes) != 0 {
		t.Fatalf("restored listing = %+v", restored)
	}
}

func TestWebNoteWarnings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const changed, unchanged = "vendor/a.go", "vendor/b.go"
	testrepo.Write(t, dir, changed, "base\n")
	testrepo.Write(t, dir, unchanged, "same\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, changed, "working\n")
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mux := http.NewServeMux()
	api := newWebAPI(t.Context(), r, base, "")
	api.shared.checklist.userDir = t.TempDir()
	api.routes(mux)
	book := review.Notebook{UserDir: api.shared.checklist.userDir, Repo: api.shared.checklist.repo, Project: api.shared.checklist.project}
	if err := book.Add(review.Change{Path: unchanged}, review.View{Patch: testrepo.Patch}, review.NoteInput{
		Start: 14, End: 14, Comment: "historical note",
	}); err != nil {
		t.Fatal(err)
	}
	patch, err := r.Patch(t.Context(), r.Changes[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Add(r.Changes[0], review.View{Patch: patch}, review.NoteInput{
		Start: 1, End: 1, Comment: "current note",
	}); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, unchanged, "changed after opening\n")
	broken := filepath.Join(review.NotesPath(api.shared.checklist.userDir, api.shared.checklist.project), "broken.json")
	if err := os.WriteFile(broken, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	const warning = "Incomplete notes · skipped broken.json"
	checkCount := func(want int) {
		t.Helper()
		var summary map[string]int
		webRequest(t, mux, "/api/notes?summary=1", nil, 200, &summary)
		if got, ok := summary["count"]; !ok || got != want {
			t.Errorf("note count: got %v, want %d", summary, want)
		}
	}
	check := func(path, want string) {
		t.Helper()
		var response struct{ Warning string }
		webRequest(t, mux, path, nil, 200, &response)
		if response.Warning != want {
			t.Errorf("%s warning: got %q, want %q", path, response.Warning, want)
		}
	}
	check("/api/notes", warning)
	checkCount(1)
	check("/api/file?id=0", warning)
	var refreshed webView
	webRequest(t, mux, "/api/file?id=0&notes=1", nil, 200, &refreshed)
	if len(refreshed.Notes) != 1 || refreshed.Notes[0].Comment != "current note" || len(refreshed.Rows) != 0 || len(refreshed.Source) != 0 {
		t.Fatalf("refresh with unrelated file changed: %+v", refreshed)
	}
	testrepo.Write(t, dir, changed, "changed after opening\n")
	webRequest(t, mux, "/api/file?id=0&notes=1", nil, http.StatusConflict, nil)
	testrepo.Write(t, dir, unchanged, "same\n")
	check("/api/notes", warning+" Skipped changed files: 1. Reload the review to refresh.")
	check("/api/file?id=1&notes=1", warning)
	checkCount(0)
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, changed, "working\n")
	check("/api/notes", "")
	check("/api/file?id=0", "")
}

func TestScannerRejectsRepoSibling(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	testrepo.Git(t, repo, "init", "-q")
	module, bin := filepath.Join(repo, "submod"), filepath.Join(repo, "bin")
	for _, dir := range []string{module, bin} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	exe := "capslock"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(filepath.Join(bin, exe), nil, 0700); err != nil {
		t.Fatal(err)
	}
	if s := detectScanner[int](tool.SearchPath(module, bin), "capslock"); s.binary != "" {
		t.Errorf("accepted sibling scanner %q", s.binary)
	}
}

func (c *lineCounter) hasCached() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts != nil
}

func TestModuleLineCounts(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	const sub = dep + "/sub"
	a := scopedAIWeb(t, map[string]string{dep + "/edit.go": "keep\nold\n", dep + "/same.go": "unchanged\n", sub + "/bin": "\x00before"}, map[string]string{
		dep + "/edit.go": "keep\nnew\nextra\n", dep + "/added.go": "+++ source\n--- source\n", sub + "/bin": "\x00after",
		"modules.txt": "# " + dep + " v1.1.0\n" + dep + "\n# " + sub + " v1.0.0\n" + sub + "\n",
	})
	mux := http.NewServeMux()
	a.routes(mux)
	var index webIndex
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if a.shared.lines.hasCached() {
		t.Fatal("opening the file inventory computed line counts")
	}
	var got map[string]moduleLines
	webRequest(t, mux, "/api/module-lines", nil, 200, &got)
	want := map[string]moduleLines{
		dep:      {Added: 4, Deleted: 1},
		sub:      {},
		"vendor": {Added: 1, Deleted: 1},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("line totals: %+v", got)
	}
	var cached map[string]moduleLines
	webRequest(t, mux, "/api/module-lines", nil, 200, &cached)
	if !maps.Equal(cached, got) {
		t.Fatalf("cached line totals differ: %+v", cached)
	}
}
