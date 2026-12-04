package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestWebAIReview(t *testing.T) {
	dir := t.TempDir()
	const dep = "example.org/dep"
	const path = "vendor/" + dep + "/file.go"
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	testrepo.Write(t, dir, path, "before\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, path, "after\n")
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := newWebAPI(t.Context(), r, base, dep)
	a.checklist.userDir = t.TempDir()
	a.index.AIProviders = []ai.Provider{{ID: "codex", Name: "Codex"}, {ID: "agy", Name: "Antigravity", Unavailable: "unavailable"}}
	mux := http.NewServeMux()
	a.routes(mux)
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	id := 0
	req := webAIRequest{File: &id, Provider: "codex", PatchID: view.PatchID}
	const route = "/api/ai-review"
	a.aiFileRun = func(context.Context, string, ai.Options, review.Change, review.View, []string) ([]review.Note, string, error) {
		t.Fatal("invalid request reached the provider")
		return nil, "", nil
	}
	webRequest(t, mux, route, nil, 405, nil)
	for _, provider := range []string{"agy", "/bin/test", ""} {
		bad := req
		bad.Provider = provider
		webRequest(t, mux, route, bad, 400, nil)
	}
	bad := req
	bad.PatchID = "outdated"
	webRequest(t, mux, route, bad, 409, nil)

	a.aiFileRun = func(context.Context, string, ai.Options, review.Change, review.View, []string) ([]review.Note, string, error) {
		return nil, "", ai.InputError("no changed source lines")
	}
	webRequest(t, mux, route, req, http.StatusUnprocessableEntity, nil)

	finding := func(_ context.Context, project string, opts ai.Options, c review.Change, v review.View, caps []string) ([]review.Note, string, error) {
		if project != a.review.RepoRoot() || c.Path != path || review.PatchID(v.Patch) != req.PatchID || v.PatchID != req.PatchID || opts.Provider != "codex" {
			t.Errorf("unexpected review in %q of %q for %q with %q", project, c.Path, v.PatchID, opts.Provider)
		}
		return []review.Note{{Path: c.Path, Patch: v.PatchID, Tool: opts.Provider, Start: 1, End: 1, Comment: "Potential missing validation.", Assessment: review.Assessment{RedFlag: true, Evidence: "Fixture evidence."}}}, "", nil
	}
	a.aiFileRun = finding
	var result webAIResult
	// Review input and the on-disk destination come from the server snapshot.
	webRequest(t, mux, route, map[string]any{
		"file": 0, "provider": "codex", "patchID": req.PatchID, "patch": "client-supplied",
		"path": "other.go", "prompt": "client-supplied",
	}, 200, &result)
	if result.Added != 1 || result.Findings != 1 || len(result.Notes) != 1 || result.Notes[0].Tool != "codex" || result.Notes[0].Edited || result.Notes[0].Resolved {
		t.Fatalf("new AI finding: %+v", result)
	}
	n := result.Notes[0]
	checkFlags := func(want int) {
		t.Helper()
		for _, path := range []string{"/api/notes", "/api/notes?summary=1"} {
			var data struct {
				RedFlags map[string]int
				Count    int
			}
			webRequest(t, mux, path, nil, 200, &data)
			if data.Count != 1 || data.RedFlags[dep] != want {
				t.Fatalf("%s = %+v, want %d open red flags", path, data, want)
			}
		}
	}
	if !n.RedFlag || n.Evidence != "Fixture evidence." {
		t.Fatalf("missing assessment: %+v", n)
	}
	checkFlags(1)
	origin := n.RunID
	if !jobIDPattern.MatchString(origin) {
		t.Fatalf("missing originating run: %+v", n)
	}
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "resolve", File: req.File, PatchID: req.PatchID,
		ID: n.ID, Version: n.Version}, 200, nil)
	webRequest(t, mux, route, req, 200, &result)
	if result.Added != 0 || len(result.Notes) != 1 || !result.Notes[0].Resolved || result.Notes[0].Edited {
		t.Fatalf("rerun after resolving AI note: %+v", result)
	}
	checkFlags(0)
	n = result.Notes[0]
	var reopened webNote
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "reopen", File: req.File, PatchID: req.PatchID,
		ID: n.ID, Version: n.Version}, 200, &reopened)
	if reopened.Resolved || !reopened.RedFlag {
		t.Fatalf("reopened: %+v", reopened)
	}
	checkFlags(1)
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "resolve", File: req.File, PatchID: req.PatchID,
		ID: reopened.ID, Version: reopened.Version}, 200, &n)
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "edit", File: req.File, PatchID: req.PatchID,
		ID: n.ID, Version: n.Version, Range: "1", Comment: "Investigate the missing validation."}, 200, nil)
	result = webAIResult{}
	webRequest(t, mux, route, req, 200, &result)
	if result.Added != 0 || len(result.Notes) != 1 || !result.Notes[0].Edited || !result.Notes[0].Resolved || result.Notes[0].Tool != "codex" || result.Notes[0].Version == n.Version || result.Notes[0].RunID != origin || !result.Notes[0].RedFlag {
		t.Fatalf("rerun after human edit: %+v", result)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan int, 1)
	a.aiFileRun = func(ctx context.Context, project string, opts ai.Options, c review.Change, v review.View, caps []string) ([]review.Note, string, error) {
		close(started)
		<-ctx.Done()
		// A provider can finish returning output while a client cancels.
		return []review.Note{{Path: path, Patch: v.PatchID, Tool: opts.Provider, Start: 1, End: 1, Comment: "Canceled."}}, "", nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, route, bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, request)
		done <- w.Code
	}()
	<-started
	webRequest(t, mux, "/api/file?id=0", nil, 200, nil)
	webRequest(t, mux, route, req, 409, nil)
	cancel()
	if <-done == 200 {
		t.Fatal("canceled review succeeded")
	}
	a.aiFileRun = func(ctx context.Context, project string, opts ai.Options, c review.Change, v review.View, caps []string) ([]review.Note, string, error) {
		testrepo.Write(t, dir, path, "changed since the review started\n")
		return finding(ctx, project, opts, c, v, caps)
	}
	webRequest(t, mux, route, req, 409, nil)
	book, err := review.OpenNotebook(t.Context(), dir)
	if err != nil || len(book.Notes) != 1 || book.Notes[0].Comment != "Investigate the missing validation." {
		t.Fatalf("notes after cancellation and file change: %v, %v", book, err)
	}
}

// Each fixture uses an injected provider. No external CLI or model runs.
func scopedAIWeb(t *testing.T, before, after map[string]string) *webAPI {
	t.Helper()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const modules = "# example.org/dep v1.0.0\nexample.org/dep\n# example.org/dep/sub v1.0.0\nexample.org/dep/sub\n"
	testrepo.Write(t, dir, "vendor/modules.txt", modules)
	for path, content := range before {
		testrepo.Write(t, dir, "vendor/"+path, content)
	}
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	for path, content := range after {
		testrepo.Write(t, dir, "vendor/"+path, content)
	}
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	a := newWebAPI(t.Context(), r, base, "")
	a.checklist.userDir = t.TempDir()
	a.index.AIProviders = []ai.Provider{{ID: "codex", Name: "Codex"}}
	return a
}

func scopeEvents(t *testing.T, ctx context.Context, a *webAPI, req webAIRequest) []webAIProgress {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/ai-review", bytes.NewReader(data))
	request.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.serveAIReview(w, request)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/x-ndjson") || !w.Flushed {
		t.Fatalf("unexpected stream response: %d %v %s", w.Code, w.Header(), w.Body)
	}
	var events []webAIProgress
	dec := json.NewDecoder(w.Body)
	for {
		var event webAIProgress
		err := dec.Decode(&event)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if len(events) < 2 || !events[len(events)-1].Done {
		t.Fatalf("incomplete stream: %+v", events)
	}
	return events
}

func TestWebAIScopes(t *testing.T) {
	const dep = "example.org/dep"
	const nested = dep + "/sub"
	a := scopedAIWeb(t, map[string]string{dep + "/original.go": "untouched\n"}, map[string]string{
		dep + "/new.go": "added\n", dep + "/z-last.go": "also added\n", nested + "/new.go": "another module\n",
		dep + "/binary.bin": "\x00data", dep + "/large.go": strings.Repeat("x", 129<<10), dep + "/empty.go": "",
	})
	mux := http.NewServeMux()
	a.routes(mux)
	var paths []string
	var sentBytes int64
	calls := 0
	a.aiBatchRun = func(_ context.Context, dir string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		calls++
		sentBytes += int64(b.PromptBytes())
		if dir != a.review.RepoRoot() || opts.Provider != "codex" || opts.Model != "fixture-model" {
			t.Fatal("wrong project or reviewer")
		}
		notes := make(map[int][]review.Note)
		for i := range b.Len() {
			f := b.File(i)
			paths = append(paths, f.Change.Path)
			notes[f.ID] = []review.Note{{Path: f.Change.Path, Patch: review.PatchID(f.Patch), Start: 1, End: 1, Comment: "Check input validation.", Tool: opts.Provider}}
		}
		return notes, "fixture-resolved", nil
	}
	const route = "/api/ai-review"
	id := 0
	limit := 1
	for _, invalid := range []webAIRequest{
		{Scope: "all", File: &id}, {Scope: "all", PatchID: "stale"}, {Scope: "all", Module: dep},
		{Scope: "module"}, {Scope: "module", Module: "example.org"}, {Scope: "repo"},
		{Scope: "all", Model: "--bad-option"},
	} {
		invalid.Provider = "codex"
		invalid.MaxBatches = &limit
		webRequest(t, mux, route, invalid, 400, nil)
	}
	webRequest(t, mux, route, webAIRequest{Scope: "all", Provider: "codex"}, 400, nil)
	webRequest(t, mux, "/api/ai-plan?scope=module&module=elsewhere", nil, 400, nil)
	var plan webAIPlan
	webRequest(t, mux, "/api/ai-plan?scope=module&module="+dep, nil, 200, &plan)
	if plan.Total != 5 || plan.Eligible != 2 || plan.Skipped != 3 || plan.Batches != 1 || plan.Bytes == 0 || plan.Capabilities || calls != 0 {
		t.Fatalf("local plan = %+v, provider calls = %d", plan, calls)
	}
	var estimate ai.Estimate
	webRequest(t, mux, "/api/ai-estimate", map[string]any{"provider": "agent", "promptTokens": plan.PromptTokens}, 200, &estimate)
	if len(plan.PromptTokens) != 1 || estimate.InputTokens != int64(plan.PromptTokens[0]) || estimate.InputTokens <= plan.Bytes/4 || estimate.Total != nil || calls != 0 {
		t.Fatalf("local estimate = %+v, plan = %+v", estimate, plan)
	}
	req := webAIRequest{Scope: "module", Module: dep, Provider: "codex", MaxBatches: &limit, Model: "fixture-model"}
	events := scopeEvents(t, t.Context(), a, req)
	last := events[len(events)-1]
	if last.Module != dep || last.Model != "fixture-resolved" || last.Total != 5 || last.Reviewed != 2 || last.Added != 2 || last.Findings != 2 || last.Skipped != 3 || last.Error != "" || calls != 1 {
		t.Fatalf("module review: %+v, calls %d", last, calls)
	}
	if !slices.Equal(paths, []string{"vendor/" + dep + "/new.go", "vendor/" + dep + "/z-last.go"}) || sentBytes != plan.Bytes {
		t.Fatalf("unexpected module inputs: %v", paths)
	}
	var skipped []string
	for _, e := range events {
		if e.Skip != nil && e.Skip.Reason != "" {
			skipped = append(skipped, e.Skip.Path)
		}
	}
	if !slices.Equal(skipped, []string{dep + "/binary.bin", dep + "/empty.go", dep + "/large.go"}) {
		t.Fatalf("skipped files: %v", skipped)
	}
	webRequest(t, mux, "/api/ai-plan?scope=all", nil, 200, &plan)
	if plan.Batches != 2 {
		t.Fatalf("expected one batch per module, got %+v", plan)
	}
	limit = plan.Batches
	sentBytes = 0
	events = scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit, Model: "fixture-model"})
	last = events[len(events)-1]
	if last.Total != 6 || last.Reviewed != 3 || last.Skipped != 3 || last.Findings != 3 || last.Added != 1 || last.Error != "" || last.Batches != 2 || calls != 3 || sentBytes != plan.Bytes {
		t.Fatalf("all dependencies: %+v, calls %d", last, calls)
	}
}

func TestScopedAIManifest(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.1.0", "./dep"))
	session, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	a := newWebAPI(t.Context(), session, base, "")
	a.checklist.userDir = t.TempDir()
	a.index.AIProviders = []ai.Provider{{ID: "codex", Name: "Codex"}}
	mux := http.NewServeMux()
	a.routes(mux)
	if len(session.Changes) != 1 || !session.Changes[0].GeneratedManifest {
		t.Fatalf("want only a generated manifest change, got %+v", session.Changes)
	}
	var plan webAIPlan
	webRequest(t, mux, "/api/ai-plan?scope=all", nil, http.StatusOK, &plan)
	if plan.Total != 0 || plan.Batches != 0 {
		t.Fatalf("plan for generated manifest: %+v", plan)
	}
	var lines map[string]moduleLines
	webRequest(t, mux, "/api/module-lines", nil, http.StatusOK, &lines)
	if len(lines) != 0 {
		t.Fatalf("line totals for generated manifest: %v", lines)
	}
	events := scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: new(int)})
	if last := events[len(events)-1]; last.Total != 0 || last.Batches != 0 || last.Error != "" {
		t.Fatalf("run for generated manifest: %+v", last)
	}
	real := scopedAIWeb(t, nil, map[string]string{"modules.txt": "# example.org/dep v1.2.0\nexample.org/dep\n"})
	ids, err := real.scopeFiles(webAIRequest{Scope: "all"})
	if err != nil || len(ids) != 1 || real.index.Files[ids[0]].Path != "modules.txt" {
		t.Fatalf("scope for a checked-in manifest: %v, %v", ids, err)
	}
}

func TestWebAISelectedUnchangedModule(t *testing.T) {
	const dep = "example.org/dep"
	const nested = dep + "/sub"
	const source = "package sub\n"
	a := scopedAIWeb(t, map[string]string{
		dep + "/keep.go": "package dep\n", nested + "/keep.go": source,
		nested + "/binary.bin": "\x00", nested + "/empty.go": "",
	}, map[string]string{dep + "/new.go": "package dep\n"})
	mux := http.NewServeMux()
	a.routes(mux)
	req := webAIRequest{Scope: "modules", Modules: []string{dep, nested}, Provider: "codex"}
	var plan webAIPlan
	webRequest(t, mux, "/api/ai-plan", req, 200, &plan)
	if plan.Total != 1 {
		t.Fatalf("diff-only plan: %+v", plan)
	}
	req.IncludeUnchangedModules = true
	webRequest(t, mux, "/api/ai-plan", req, 200, &plan)
	if plan.Total != 4 || plan.Eligible != 2 || plan.Skipped != 2 || plan.Batches != 2 {
		t.Fatalf("mixed plan: %+v", plan)
	}
	req.MaxBatches = &plan.Batches
	var sourceID int
	a.aiBatchRun = func(_ context.Context, _ string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		f := b.File(0)
		if b.Len() != 1 {
			t.Fatalf("unexpected batch length %d", b.Len())
		}
		switch f.Change.Path {
		case "vendor/" + dep + "/new.go":
			return nil, "", nil
		case "vendor/" + nested + "/keep.go":
			sourceID = f.ID
			n, err := review.ParseSourceNote(f.Change, f.View, "1: Check this line.")
			n.Tool = opts.Provider
			return map[int][]review.Note{f.ID: {n}}, "", err
		default:
			t.Fatalf("unexpected review of %s", f.Change.Path)
			return nil, "", nil
		}
	}
	for _, wantAdded := range []int{1, 0} {
		events := scopeEvents(t, t.Context(), a, req)
		if last := events[len(events)-1]; last.Error != "" || last.Added != wantAdded || last.Findings != 1 || last.Reviewed != 2 || last.Skipped != 2 {
			t.Fatalf("mixed review: %+v", last)
		}
	}
	var file webView
	webRequest(t, mux, fmt.Sprintf("/api/file?id=%d", sourceID), nil, 200, &file)
	if len(file.Notes) != 1 || file.Notes[0].SourceID != review.PatchID(source) || file.Notes[0].Start != 1 {
		t.Fatalf("full-file findings: %+v", file.Notes)
	}
}

func TestWebAIBatchRevalidation(t *testing.T) {
	const path = "example.org/dep/a.go"
	const other = "example.org/dep/b.go"
	a := scopedAIWeb(t, nil, map[string]string{path: "one\n", other: "two\n"})
	a.aiBatchRun = func(_ context.Context, dir string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		// The provider cites a.go, but could have used the now-stale b.go
		// as context. Neither file's findings may be saved.
		testrepo.Write(t, dir, "vendor/"+other, "new contents\n")
		f := b.File(0)
		return map[int][]review.Note{f.ID: {{Path: f.Change.Path, Patch: review.PatchID(f.Patch), Start: 1, End: 1, Comment: "Check the caller.", Tool: opts.Provider}}}, "", nil
	}
	limit := 2
	events := scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last := events[len(events)-1]
	if last.Reviewed != 0 || last.Added != 0 || !strings.Contains(last.Error, review.ErrChanged.Error()) {
		t.Fatalf("stale batch: %+v", last)
	}
	book, err := review.OpenNotebook(t.Context(), a.review.Dir)
	if err != nil || len(book.Notes) != 0 {
		t.Fatalf("stale notes stored: %+v, %v", book, err)
	}
}

type progressWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
	frames   int
	failAt   int
}

func (w *progressWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *progressWriter) FlushError() error {
	w.frames++
	if w.frames == w.failAt {
		return io.ErrClosedPipe
	}
	w.Flush()
	return nil
}

func TestWebAIStreamWrites(t *testing.T) {
	a := scopedAIWeb(t, nil, map[string]string{"example.org/dep/a.go": "package dep\n"})
	limit := 1
	req := webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit}
	for _, tc := range []struct {
		name                 string
		failAt, frames, runs int
	}{
		{"client disconnected before review", 2, 2, 0},
		{"client disconnected after review", 3, 3, 1},
		{"finished", 0, 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &progressWriter{ResponseRecorder: httptest.NewRecorder(), failAt: tc.failAt}
			runs := 0
			a.aiBatchRun = func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error) {
				runs++
				if !w.deadline.IsZero() {
					t.Fatal("client write deadline still active during review")
				}
				return nil, "", nil
			}
			data, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequestWithContext(t.Context(), "POST", "/api/ai-review", bytes.NewReader(data))
			request.Header.Set("Content-Type", "application/json")
			a.serveAIReview(w, request)
			if w.frames != tc.frames || runs != tc.runs || w.deadline.IsZero() {
				t.Fatalf("flushed %d frames, ran %d batches, final deadline %v", w.frames, runs, w.deadline)
			}
		})
	}
}

func TestWebAIScopedCancel(t *testing.T) {
	a := scopedAIWeb(t, nil, map[string]string{"example.org/dep/file.go": "package dep\n"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.aiBatchRun = func(_ context.Context, _ string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		f := b.File(0)
		cancel() // response arrives concurrently with the browser leaving
		return map[int][]review.Note{f.ID: {{Path: f.Change.Path, Patch: review.PatchID(f.Patch), Start: 1, End: 1, Comment: "Discard this.", Tool: opts.Provider}}}, "", nil
	}
	limit := 1
	events := scopeEvents(t, ctx, a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last := events[len(events)-1]
	if last.Added != 0 || last.Reviewed != 0 || last.Error != context.Canceled.Error() {
		t.Fatalf("canceled review: %+v", events)
	}
	book, err := review.OpenNotebook(t.Context(), a.review.Dir)
	if err != nil || len(book.Notes) != 0 {
		t.Fatalf("canceled review saved notes: %+v, %v", book, err)
	}
}

func TestWebAIStopsProviderChildren(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix process-group fixture")
	}
	a := scopedAIWeb(t, nil, map[string]string{"example.org/dep/file.go": "package dep\n"})
	a.index.AIProviders = []ai.Provider{{ID: "claude", Name: "Claude Code"}}
	bin := t.TempDir()
	const cli = `#!/bin/sh
sleep 60 &
printf "%s" "$!" > "${0%/*}/child"
wait
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_API_KEY", "fixture")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pid := make(chan string, 1)
	go func() {
		for ctx.Err() == nil {
			data, _ := os.ReadFile(filepath.Join(bin, "child"))
			if len(data) > 0 {
				pid <- string(data)
				cancel() // simulate closing the running browser request
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	limit := 1
	events := scopeEvents(t, ctx, a, webAIRequest{Scope: "all", Provider: "claude", MaxBatches: &limit})
	last := events[len(events)-1]
	if last.Error != context.Canceled.Error() || last.Reviewed != 0 {
		t.Fatalf("provider cancellation: %+v", last)
	}
	child := <-pid
	// A zombie may briefly persist between termination and reaping.
	state, err := exec.Command("/bin/ps", "-p", child, "-o", "stat=").CombinedOutput()
	if err != nil && len(bytes.TrimSpace(state)) != 0 {
		t.Fatalf("check provider child: %v: %s", err, state)
	}
	if err == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z") {
		t.Fatalf("provider child %s still running after cancellation: %s", child, state)
	}
}

func TestWebAIMultipleBatches(t *testing.T) {
	large := strings.Repeat("x", 100<<10) + "\n"
	a := scopedAIWeb(t, nil, map[string]string{
		"example.org/dep/a.go": large, "example.org/dep/b.go": large, "example.org/dep/c.go": large,
	})
	calls := 0
	a.aiBatchRun = func(_ context.Context, dir string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		calls++
		if calls == 2 {
			return nil, "", context.DeadlineExceeded
		}
		f := b.File(0)
		return map[int][]review.Note{f.ID: {{Path: f.Change.Path, Patch: review.PatchID(f.Patch), Start: 1, End: 1, Comment: "Check earlier change.", Tool: opts.Provider}}}, "", nil
	}
	limit := 2
	events := scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last := events[len(events)-1]
	if calls != 2 || last.Reviewed != 2 || last.Total != 3 || last.Findings != 1 || last.Added != 1 || !strings.Contains(last.Error, "timed out") {
		t.Fatalf("partial run: %+v, calls %d", events, calls)
	}
	book, err := review.OpenNotebook(t.Context(), a.review.Dir)
	if err != nil || len(book.Notes) != 1 || book.Notes[0].Path != "vendor/example.org/dep/a.go" {
		t.Fatalf("completed batch not preserved: %+v, %v", book, err)
	}
	calls = 0
	limit = 1
	events = scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last = events[len(events)-1]
	if calls != 1 || last.Batches != 1 || last.Reviewed != 2 || last.Added != 0 || !strings.Contains(last.Error, "batch limit") {
		t.Fatalf("limit allowed another provider call: %+v, calls %d", last, calls)
	}
}

func TestWebAIPlannedCapabilities(t *testing.T) {
	const dep = "example.org/dep"
	const path = dep + "/file.go"
	a := scopedAIWeb(t, nil, map[string]string{path: "package dep\n"})
	a.index.Capabilities = true
	mux := http.NewServeMux()
	a.routes(mux)
	var plain, withHints webAIPlan
	webRequest(t, mux, "/api/ai-plan?scope=all", nil, 200, &plain)
	if plain.Capabilities || a.capslock.scan != nil {
		t.Fatal("preview started a capability scan")
	}
	done := make(chan struct{})
	close(done)
	a.capslock.scan = &webScan[capabilityScan]{done: done, report: capabilityScan{packages: capabilityReports{dep: {
		NewCapabilities: []webCapability{{Name: "NETWORK", Locations: []webCapabilityLocation{{webLocation: webLocation{Path: path, Line: 1}}}}},
	}}}}
	webRequest(t, mux, "/api/ai-plan?scope=all", nil, 200, &withHints)
	if !withHints.Capabilities || withHints.Bytes <= plain.Bytes {
		t.Fatalf("plan with cached hints: %+v, original %+v", withHints, plain)
	}
	for _, plan := range []webAIPlan{plain, withHints} {
		a.aiBatchRun = func(_ context.Context, _ string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
			if int64(b.PromptBytes()) != plan.Bytes || b.File(0).HasCapabilities != plan.Capabilities {
				t.Fatal("request did not match previewed hints")
			}
			return nil, "model-for-clean-batch", nil
		}
		events := scopeEvents(t, t.Context(), a, webAIRequest{
			Scope: "all", Provider: "codex", MaxBatches: &plan.Batches, Capabilities: plan.Capabilities,
		})
		if last := events[len(events)-1]; last.Reviewed != 1 || last.Model != "model-for-clean-batch" || last.Error != "" {
			t.Fatalf("scoped review: %+v", last)
		}
	}
}

func TestWebAISingleFileOptions(t *testing.T) {
	const dep = "example.org/dep"
	const path = dep + "/file.go"
	a := scopedAIWeb(t, nil, map[string]string{path: "package dep\n"})
	a.index.Capabilities = true
	done := make(chan struct{})
	close(done)
	a.capslock.scan = &webScan[capabilityScan]{done: done, report: capabilityScan{packages: capabilityReports{dep: {
		NewCapabilities: []webCapability{{Name: "NETWORK", Locations: []webCapabilityLocation{{webLocation: webLocation{Path: path, Line: 1}}}}},
	}}}}
	mux := http.NewServeMux()
	a.routes(mux)
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	var gotModel string
	var gotCaps bool
	a.aiFileRun = func(_ context.Context, _ string, opts ai.Options, c review.Change, v review.View, caps []string) ([]review.Note, string, error) {
		gotModel = opts.Model
		gotCaps = slices.Equal(caps, []string{"NETWORK"})
		return []review.Note{{Path: c.Path, Patch: v.PatchID, Start: 1, End: 1, Comment: "Check network use.", Tool: opts.Provider, Model: "resolved-model"}}, "resolved-model", nil
	}
	id := 0
	var result webAIResult
	webRequest(t, mux, "/api/ai-review", webAIRequest{
		File: &id, PatchID: view.PatchID, Provider: "codex", Model: "requested-model", Capabilities: true,
	}, 200, &result)
	if gotModel != "requested-model" || !gotCaps || result.Added != 1 || result.Model != "resolved-model" ||
		len(result.Notes) != 1 || result.Notes[0].Model != "resolved-model" {
		t.Fatalf("single-file AI review: model=%q caps=%v result=%+v", gotModel, gotCaps, result)
	}
}

func TestAIModelSurvivesEdits(t *testing.T) {
	dir := t.TempDir()
	book, err := review.OpenNotebook(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	c := review.Change{Path: "vendor/example.org/pkg/file.go", Status: "M"}
	n, err := review.ParseNote(c, testrepo.Patch, "14: Verify the caller.")
	if err != nil {
		t.Fatal(err)
	}
	n.Tool, n.Model = "claude", "fixture-model"
	if added, err := book.AddToolNotes(c, testrepo.Patch, []review.Note{n}); err != nil || added != 1 {
		t.Fatalf("add with model: %d, %v", added, err)
	}
	if err := book.Edit(book.Notes[0], c, testrepo.Patch, "14: Verified the caller."); err != nil {
		t.Fatal(err)
	}
	book, err = review.OpenNotebook(t.Context(), dir)
	if err != nil || len(book.Notes) != 1 {
		t.Fatalf("load edited note: %v", err)
	}
	edited := book.Notes[0]
	if edited.ToolLabel() != "claude · fixture-model, edited" || displayWebNote(0, edited).Model != n.Model {
		t.Fatalf("lost edited model attribution: %+v", edited)
	}
	if added, err := book.AddToolNotes(c, testrepo.Patch, []review.Note{n}); err != nil || added != 0 {
		t.Fatalf("rerun with same model: %d, %v", added, err)
	}
	n.Model = "another-model"
	if added, err := book.AddToolNotes(c, testrepo.Patch, []review.Note{n}); err != nil || added != 1 {
		t.Fatalf("separate attribution for different model: %d, %v", added, err)
	}
}

func TestCapabilityNamesForAI(t *testing.T) {
	c := review.Change{Path: "vendor/pkg/file.go", Status: "M"}
	capability := func(name, path string, line int) webCapability {
		return webCapability{Name: name, Locations: []webCapabilityLocation{{webLocation: webLocation{Path: path, Line: line, Function: "untrusted-function"}, DocURL: "untrusted-url"}}}
	}
	report := webCapabilityReport{
		Capabilities: []webCapability{capability("ALREADY_PRESENT", "pkg/file.go", 14)},
		NewCapabilities: []webCapability{
			capability("CONTEXT", "pkg/file.go", 17),
			capability("NETWORK", "pkg/file.go", 14),
			capability("NETWORK", "pkg/file.go", 60),
			capability("OLD_LINE_NUMBER", "pkg/file.go", 4),
			capability("OTHER_FILE_ONLY", "pkg/other.go", 14),
			capability("OUTSIDE_HUNKS", "pkg/file.go", 50),
		},
	}
	if got := report.namesForAI(c, testrepo.Patch); !slices.Equal(got, []string{"NETWORK"}) {
		t.Errorf("capability names = %q", got)
	}
	if got := report.namesForAI(c, "@@ -14 +13,0 @@\n-deleted\n"); len(got) != 0 {
		t.Errorf("deletion-only diff supplied %q", got)
	}
	if got := report.fileComparison("pkg/file.go").Gained; !slices.Equal(got, []string{"CONTEXT", "NETWORK", "OLD_LINE_NUMBER", "OUTSIDE_HUNKS"}) {
		t.Errorf("file comparison lost call sites: %q", got)
	}
	report.ComparisonUnavailable = "skipped"
	if got := report.namesForAI(c, testrepo.Patch); len(got) != 0 {
		t.Errorf("incomplete comparison supplied %q", got)
	}
}

func TestBackgroundReviewAcrossModules(t *testing.T) {
	const parent = "example.org/dep"
	const nested = parent + "/sub"
	const id = "c3c4fce4-996e-4e16-aaf1-e683e1dce47b"
	for _, outcome := range []string{"complete", "canceled", "failed", "interrupted"} {
		t.Run(outcome, func(t *testing.T) {
			a := scopedAIWeb(t, nil, map[string]string{parent + "/a.go": "first\n", nested + "/b.go": "second\n"})
			serverCtx, shutdown := context.WithCancel(a.ctx)
			defer shutdown()
			a.ctx = serverCtx
			mux := http.NewServeMux()
			a.routes(mux)
			started, finish := make(chan struct{}), make(chan struct{})
			defer close(finish)
			a.aiBatchRun = func(ctx context.Context, _ string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
				f := b.File(0)
				if f.Change.Module == nested {
					close(started)
					select {
					case <-ctx.Done():
						return nil, "", ctx.Err()
					case <-finish:
						if outcome == "failed" {
							return nil, "", fmt.Errorf("provider returned an empty review")
						}
					case <-t.Context().Done():
						return nil, "", t.Context().Err()
					}
				}
				return map[int][]review.Note{f.ID: {{Path: f.Change.Path, Patch: review.PatchID(f.Patch), Tool: opts.Provider, Start: 1, End: 1, Comment: "Review change"}}}, "chosen-model", nil
			}
			ctx, detach := context.WithCancel(t.Context())
			defer detach()
			req := httptest.NewRequestWithContext(ctx, "POST", "/api/ai-review", strings.NewReader(`{"scope":"all","provider":"codex","maxBatches":3}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Vendorseal-Job", id)
			closed := make(chan struct{})
			go func() { defer close(closed); mux.ServeHTTP(httptest.NewRecorder(), req) }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("second module never started")
			}
			detach()
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("disconnected view still waiting")
			}
			var status struct{ Latest, Module webAIJob }
			webRequest(t, mux, "/api/ai-job?module="+parent, nil, 200, &status)
			if status.Latest.ID != id || status.Latest.State != "running" || status.Module.State != "complete" || status.Module.Added != 1 {
				t.Fatalf("first module: %+v", status)
			}
			var live runRecord
			webRequest(t, mux, "/api/ai-runs?id="+id, nil, 200, &live)
			var saved struct{ Notes []webNote }
			webRequest(t, mux, "/api/notes", nil, 200, &saved)
			if live.Job.State != "running" || len(saved.Notes) != 1 || saved.Notes[0].RunID != id ||
				!slices.ContainsFunc(live.Events, func(e runEvent) bool {
					return e.Note == saved.Notes[0].ID && e.Path == parent+"/a.go" && e.Location == "1"
				}) {
				t.Fatalf("live finding: %+v; notes: %+v", live, saved)
			}
			webRequest(t, mux, "/api/ai-job/cancel", map[string]string{"id": "stale"}, 409, nil)
			webRequest(t, mux, "/api/ai-review", map[string]any{"scope": "all", "provider": "codex", "maxBatches": 2}, 409, nil)
			wantState, wantAdded := outcome, 2
			if outcome != "complete" {
				wantAdded = 1
			}
			if outcome == "canceled" {
				webRequest(t, mux, "/api/ai-job/cancel", map[string]string{"id": id}, 200, nil)
			} else if outcome == "interrupted" {
				shutdown()
			} else {
				finish <- struct{}{}
			}
			a.workers.Wait()
			webRequest(t, mux, "/api/ai-job?module="+nested, nil, 200, &status)
			if status.Latest.State != wantState || status.Module.State != wantState || status.Latest.Added != wantAdded {
				t.Fatalf("after disconnect: %+v", status)
			}
			var notes struct{ Count int }
			webRequest(t, mux, "/api/notes?summary=1", nil, 200, &notes)
			if notes.Count != wantAdded {
				t.Fatalf("saved %d notes, want %d", notes.Count, wantAdded)
			}
			// A fresh server reads the same history without any live worker.
			reopened := &webAPI{checklist: a.checklist}
			archive := http.NewServeMux()
			reopened.routes(archive)
			var runs []runSummary
			webRequest(t, archive, "/api/ai-runs", nil, 200, &runs)
			if len(runs) != 1 || runs[0].ID != id || runs[0].State != wantState || runs[0].Ended.Before(runs[0].Started) {
				t.Fatalf("archived runs: %+v", runs)
			}
			var final runRecord
			webRequest(t, archive, fmt.Sprintf("/api/ai-runs?id=%s&after=%d", id, len(live.Events)), nil, 200, &final)
			if final.Offset != len(live.Events) || len(final.Events) == 0 || !final.Job.Done || final.Job.Added != wantAdded || len(final.Modules) != 2 {
				t.Fatalf("archived progress: %+v", final)
			}
			duplicate := httptest.NewRequest("POST", "/api/ai-review", strings.NewReader(`{"scope":"all","provider":"codex"}`))
			duplicate.Header.Set("Content-Type", "application/json")
			duplicate.Header.Set("X-Vendorseal-Job", id)
			duplicate.Header.Set("Prefer", "respond-async")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, duplicate)
			if response.Code != http.StatusConflict {
				t.Fatalf("reused ID: %d %s", response.Code, response.Body)
			}
			if outcome == "canceled" || outcome == "failed" || outcome == "interrupted" {
				resumed := newWebAPI(t.Context(), a.review, "", "")
				resumed.checklist = a.checklist
				resumed.index.AIProviders = a.index.AIProviders
				var called []string
				resumed.aiBatchRun = func(_ context.Context, _ string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
					for i := range b.Len() {
						called = append(called, b.File(i).Change.Module)
					}
					return nil, opts.Model, nil
				}
				next := http.NewServeMux()
				resumed.routes(next)
				webRequest(t, next, "/api/ai-job/continue", map[string]string{"id": id}, 200, nil)
				resumed.workers.Wait()
				var result runRecord
				webRequest(t, mux, "/api/ai-runs?id="+id, nil, 200, &result)
				if !slices.Equal(called, []string{nested}) || result.Job.ID != id || result.Job.State != "complete" || result.Job.Reviewed != 2 || result.Job.Added != 1 || result.Modules[0].Reviewed != 1 || result.Modules[1].Reviewed != 1 {
					t.Fatalf("continued modules %v, progress %+v", called, result)
				}
				webRequest(t, next, "/api/ai-job/continue", map[string]string{"id": id}, 409, nil)
			}
		})
	}
}

func TestReviewConversation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX provider fixture")
	}
	a := scopedAIWeb(t, nil, map[string]string{"example.org/dep/a.go": "package dep\n"})
	a.index.AIProviders = []ai.Provider{{ID: "agy", Name: "Antigravity"}}
	bin := t.TempDir()
	const cli = `#!/bin/sh
if [ "$1" = --version ]; then echo 1.5.20; exit; fi
echo '{"event":"init","init":{"agent":"vendorseal-review"}}'
cat >/dev/null
echo '{"event":"step_update","step_update":{"step_type":"thinking","text_delta":"hidden fixture"}}'
echo '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"visible fixture"}}'
if [ ! -f "${0%/*}/finish" ]; then exec sleep 30; fi
echo '{"event":"result","result":{"status":"SUCCESS","response":"{\"findings\":[]}"}}'
`
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GEMINI_API_KEY", "fixture-key")
	mux := http.NewServeMux()
	a.routes(mux)
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c0a"
	req := httptest.NewRequest("POST", "/api/ai-review", strings.NewReader(`{"scope":"all","provider":"agy"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vendorseal-Job", id)
	req.Header.Set("Prefer", "respond-async")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	const detail = "/api/ai-runs?id=" + id
	var live runRecord
	for deadline := time.Now().Add(5 * time.Second); ; {
		live = runRecord{}
		webRequest(t, mux, detail+"&conversation=1", nil, 200, &live)
		if live.Draft == "visible fixture" {
			break
		}
		if live.Job.Done || time.Now().After(deadline) {
			t.Fatalf("missing live provider text: %+v", live)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var plain runRecord
	webRequest(t, mux, detail, nil, 200, &plain)
	if plain.Draft != "" {
		t.Fatal("returned draft to closed conversation")
	}
	webRequest(t, mux, "/api/ai-job/cancel", map[string]string{"id": id}, 200, nil)
	a.workers.Wait()
	var canceled runRecord
	webRequest(t, mux, detail, nil, 200, &canceled)
	if canceled.Job.State != "canceled" || canceled.Modules[0].State != "canceled" {
		t.Fatalf("cancellation: %+v", canceled)
	}
	if err := os.WriteFile(filepath.Join(bin, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	webRequest(t, mux, "/api/ai-job/continue", map[string]string{"id": id}, 200, nil)
	a.workers.Wait()
	archive := http.NewServeMux()
	(&webAPI{checklist: a.checklist}).routes(archive)
	var saved runRecord
	webRequest(t, archive, detail, nil, 200, &saved)
	var roles []string
	for _, event := range saved.Events {
		if event.Role == "" {
			continue
		}
		roles = append(roles, event.Role)
		var message string
		webRequest(t, archive, "/api/ai-message?id="+id+"&message="+event.Message, nil, 200, &message)
		if strings.Contains(message, "hidden fixture") || strings.Contains(message, "fixture-key") {
			t.Fatal("private provider data in conversation")
		}
		switch event.Role {
		case "request":
			if !strings.Contains(message, "package dep") {
				t.Fatal("missing source in request")
			}
		case "partial":
			if message != "visible fixture" {
				t.Fatalf("partial: %q", message)
			}
		case "reply":
			if !strings.Contains(message, `"findings": []`) {
				t.Fatalf("reply: %q", message)
			}
		}
	}
	if saved.Job.State != "complete" || !slices.Equal(roles, []string{"request", "partial", "request", "reply"}) {
		t.Fatalf("state=%s messages=%v", saved.Job.State, roles)
	}
	webRequest(t, archive, "/api/ai-message?id="+id+"&message=../bad", nil, 400, nil)
}

func TestInterruptedRunHistory(t *testing.T) {
	a := scopedAIWeb(t, nil, nil)
	mux := http.NewServeMux()
	a.routes(mux)
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c0a"
	webRequest(t, mux, "/api/ai-runs?id="+id, nil, 404, nil)
	webRequest(t, mux, "/api/ai-runs?id=invalid", nil, 400, nil)
	webRequest(t, mux, "/api/ai-runs?after=-1", nil, 400, nil)
	root, err := a.checklist.open("agent-runs", true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	now := time.Now().UTC()
	stale := runRecord{Job: runSummary{webAIJob: webAIJob{ID: id, State: "running"}, Started: now, PID: os.Getpid()}}
	stale.Modules = []webAIJob{{State: "complete"}, {State: "running"}, {State: "queued"}}
	stale.Events = []runEvent{{At: now, Text: "Review started."}}
	if err := createRun(root, stale); err != nil {
		t.Fatal(err)
	}
	var record runRecord
	webRequest(t, mux, "/api/ai-runs?id="+id, nil, 200, &record)
	if !record.Job.Done || record.Job.State != "interrupted" || len(record.Events) != 1 ||
		len(record.Modules) != 3 || record.Modules[0].State != "complete" || record.Modules[1].State != "interrupted" || record.Modules[2].State != "interrupted" {
		t.Fatalf("recovered checkpoint: %+v", record)
	}
	if processAlive(0) || processAlive(-1) {
		t.Fatal("non-positive PID reported alive")
	}
	const badPID = "913bf04c-7332-4158-a7f3-a40e3da83c0b"
	neg := runRecord{Job: runSummary{webAIJob: webAIJob{ID: badPID, State: "running"}, Started: now.Add(-time.Second), PID: -1}}
	if err := createRun(root, neg); err != nil {
		t.Fatal(err)
	}
	// A single corrupt file must not break listing valid runs.
	if err := root.WriteFile("913bf04c-7332-4158-a7f3-a40e3da83c0c.json", []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	var runs []runSummary
	webRequest(t, mux, "/api/ai-runs", nil, 200, &runs)
	if len(runs) != 2 || runs[0].ID != id || runs[1].ID != badPID || runs[1].State != "interrupted" || !runs[1].Done {
		t.Fatalf("listed runs with corrupt sibling and negative PID: %+v", runs)
	}
}

func TestSelectedModulesCanBeCanceledIndependently(t *testing.T) {
	const prefix = "example.org/"
	const id = "913bf04c-7332-4158-a7f3-a40e3da83c0a"
	selected := []string{prefix + "a", prefix + "b", prefix + "c", prefix + "d"}
	after := map[string]string{}
	for _, mod := range append(slices.Clone(selected), prefix+"outside") {
		after["modules.txt"] += "# " + mod + " v1.0.0\n" + mod + "\n"
		after[mod+"/file.go"] = "package fixture\n"
	}
	a := scopedAIWeb(t, nil, after)
	mux := http.NewServeMux()
	a.routes(mux)
	var plan webAIPlan
	webRequest(t, mux, "/api/ai-plan", webAIRequest{Scope: "modules", Modules: append(slices.Clone(selected), selected[0])}, 200, &plan)
	if plan.Eligible != 4 || plan.Batches != 4 {
		t.Fatalf("selected plan: %+v", plan)
	}
	webRequest(t, mux, "/api/ai-plan", webAIRequest{Scope: "modules", Modules: []string{"unknown"}}, 400, nil)
	started := make(chan struct{})
	var ran []string
	a.aiBatchRun = func(ctx context.Context, _ string, opts ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		f := b.File(0)
		ran = append(ran, f.Change.Module)
		if f.Change.Module == selected[1] {
			close(started)
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(5 * time.Second):
				return nil, "", fmt.Errorf("active module was never canceled")
			}
		}
		return map[int][]review.Note{f.ID: {{Path: f.Change.Path, Patch: review.PatchID(f.Patch), Tool: opts.Provider, Start: 1, End: 1, Comment: "Review change"}}}, "", nil
	}
	body, err := json.Marshal(webAIRequest{Scope: "modules", Modules: selected, Provider: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/ai-review", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vendorseal-Job", id)
	req.Header.Set("Prefer", "respond-async")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	var job webAIJob
	if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil || job.ID != id || job.State != "running" {
		t.Fatalf("background start: %s (%v)", response.Body.String(), err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("second module did not start")
	}
	webRequest(t, mux, "/api/ai-job/cancel", map[string]string{"id": id, "module": prefix + "outside"}, 409, nil)
	for _, module := range []string{selected[2], selected[1]} {
		webRequest(t, mux, "/api/ai-job/cancel", map[string]string{"id": id, "module": module}, 200, nil)
	}
	a.workers.Wait()
	var status struct {
		Latest  webAIJob
		Modules []webAIJob
	}
	webRequest(t, mux, "/api/ai-job?modules=1", nil, 200, &status)
	if status.Latest.State != "finished" || status.Latest.Reviewed != 2 || status.Latest.Added != 2 || len(status.Modules) != 4 {
		t.Fatalf("after module cancellation: %+v", status)
	}
	for i, want := range []string{"complete", "canceled", "canceled", "complete"} {
		if m := status.Modules[i]; m.Target != selected[i] || m.State != want {
			t.Fatalf("module %d: %+v", i, m)
		}
	}
	if !slices.Equal(ran, []string{selected[0], selected[1], selected[3]}) {
		t.Fatalf("provider calls: %v", ran)
	}
	var notes struct{ Count int }
	webRequest(t, mux, "/api/notes?summary=1", nil, 200, &notes)
	if notes.Count != 2 {
		t.Fatalf("saved notes: %d", notes.Count)
	}
}

func TestContinuePartialModule(t *testing.T) {
	const dep = "example.org/dep"
	const sub = dep + "/sub"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "a", sub + "/b.go": "b", sub + "/c.go": "c", sub + "/skip.bin": "\x00"})
	ids, err := a.scopeFiles(webAIRequest{Scope: "all"})
	if err != nil || len(ids) != 4 {
		t.Fatalf("scope %v: %v", ids, err)
	}
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			rec := runRecord{Job: runSummary{webAIJob: webAIJob{Scope: "all", Provider: "codex", webAIProgress: webAIProgress{Total: 4, Reviewed: 2, Skipped: 1}}}, runDetail: runDetail{
				Modules: []webAIJob{{Target: dep, State: "complete", webAIProgress: webAIProgress{Total: 1, Reviewed: 1}}, {Target: sub, State: "canceled", webAIProgress: webAIProgress{Total: 3, Reviewed: 1, Skipped: 1}}},
				Skips:   []webAISkip{{Path: a.index.Files[ids[3]].Path}},
			}}
			if !legacy {
				rec.Checkpoint = &runCheckpoint{Files: map[string]bool{}}
				for i, id := range ids {
					rec.Checkpoint.Files[a.files[id].ComparisonID()] = i != 2
				}
			}
			remaining, _, err := a.remainingReview(&rec)
			want := ids[2:3]
			reviewed, skipped := 2, 1
			if legacy {
				want = ids[1:]
				reviewed, skipped = 1, 0
			}
			if err != nil || !slices.Equal(remaining, want) || rec.Job.Reviewed != reviewed || rec.Job.Skipped != skipped || len(rec.Skips) != skipped {
				t.Fatalf("remaining %v, job %+v, skips %v: %v", remaining, rec.Job, rec.Skips, err)
			}
			delete(rec.Checkpoint.Files, a.files[ids[0]].ComparisonID())
			if _, _, err := a.remainingReview(&rec); err == nil {
				t.Fatal("accepted a different comparison")
			}
		})
	}
}

func TestSkipAnalyzedModules(t *testing.T) {
	const dep, sub = "example.org/dep", "example.org/dep/sub"
	a := scopedAIWeb(t, nil, map[string]string{
		dep + "/a.go": "package a\n", sub + "/b.go": "package b\n", sub + "/c.go": "package c\n",
	})
	mux := http.NewServeMux()
	a.routes(mux)
	var calls []string
	a.aiBatchRun = func(_ context.Context, _ string, _ ai.Options, b ai.Batch) (map[int][]review.Note, string, error) {
		for i := range b.Len() {
			calls = append(calls, b.File(i).Change.Module)
		}
		return nil, "model", nil
	}
	checkCoverage := func(names ...string) {
		t.Helper()
		var status struct{ AnalyzedModules map[string]bool }
		webRequest(t, mux, "/api/ai-job?coverage=1", nil, 200, &status)
		if len(status.AnalyzedModules) != len(names) {
			t.Fatalf("coverage: %v, want %v", status.AnalyzedModules, names)
		}
		for _, name := range names {
			if !status.AnalyzedModules[name] {
				t.Fatalf("missing coverage for %s", name)
			}
		}
	}
	req := webAIRequest{Scope: "all", MaxBatches: new(1), Provider: "codex", SkipAnalyzed: true}
	checkCoverage()
	events := scopeEvents(t, t.Context(), a, req)
	if events[len(events)-1].Error == "" {
		t.Fatal("expected second module to hit the batch limit")
	}
	checkCoverage(dep) // The first module succeeded with zero findings before the run failed.
	calls = nil
	scopeEvents(t, t.Context(), a, req)
	if !slices.Equal(calls, []string{sub, sub}) {
		t.Fatalf("expected only the entire outstanding module, got %v", calls)
	}
	checkCoverage(dep, sub)
	webRequest(t, mux, "/api/ai-review", req, 409, nil)
	req.SkipAnalyzed, req.MaxBatches = false, new(2)
	calls = nil
	scopeEvents(t, t.Context(), a, req)
	if !slices.Equal(calls, []string{dep, sub, sub}) {
		t.Fatalf("explicit rerun: %v", calls)
	}

	// The same paths and counts with a different comparison must be reviewed again.
	testrepo.Write(t, a.review.Dir, "vendor/"+sub+"/c.go", "package changed\n")
	r, err := openFixture(t, a.review.Dir, a.index.Base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	reopened := newWebAPI(t.Context(), r, a.index.Base, "")
	reopened.checklist.userDir = a.checklist.userDir
	covered, err := reopened.analyzedModules(t.Context())
	if err != nil || !covered[dep] || covered[sub] {
		t.Fatalf("after edit: %v, %v", covered, err)
	}
}

func TestModuleCoverageCoarseMtime(t *testing.T) {
	const dep, sub = "example.org/dep", "example.org/dep/sub"
	a := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n", sub + "/b.go": "package b\n"})
	a.aiBatchRun = func(_ context.Context, _ string, _ ai.Options, _ ai.Batch) (map[int][]review.Note, string, error) {
		return nil, "model", nil
	}
	root, err := a.checklist.open("agent-runs", true)
	if err != nil {
		t.Fatal(err)
	}
	dirPath := root.Name()
	root.Close()

	// Fresh directory mtime within the current tick must not pin stale coverage
	// if another process publishes a second run at the exact same mtime.
	ids, err := a.scopeFiles(webAIRequest{Scope: "all"})
	if err != nil || len(ids) != 2 {
		t.Fatalf("scope %v: %v", ids, err)
	}
	writeComplete := func(id, module string, fileID int) {
		t.Helper()
		r, err := a.checklist.open("agent-runs", true)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		rec := runRecord{
			Job: runSummary{webAIJob: webAIJob{ID: id, Scope: "module", Target: module, State: "complete", webAIProgress: webAIProgress{Total: 1, Reviewed: 1, Done: true}}},
			runDetail: runDetail{
				Checkpoint: &runCheckpoint{Files: map[string]bool{a.files[fileID].ComparisonID(): true}},
				Modules:    []webAIJob{{ID: id, Target: module, State: "complete", webAIProgress: webAIProgress{Total: 1, Reviewed: 1, Done: true}}},
			},
		}
		if err := createRun(r, rec); err != nil {
			t.Fatal(err)
		}
	}
	writeComplete("913bf04c-7332-4158-a7f3-a40e3da83c10", dep, ids[0])
	info, err := os.Stat(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	firstTime := info.ModTime()
	covered, err := a.analyzedModules(t.Context())
	if err != nil || !covered[dep] || covered[sub] {
		t.Fatalf("first read: %v, %v", covered, err)
	}
	writeComplete("913bf04c-7332-4158-a7f3-a40e3da83c11", sub, ids[1])
	if err := os.Chtimes(dirPath, firstTime, firstTime); err != nil {
		t.Fatal(err)
	}
	covered, err = a.analyzedModules(t.Context())
	if err != nil || !covered[dep] || !covered[sub] {
		t.Fatalf("same-tick write missed: %v, %v", covered, err)
	}

	// An older cached directory mtime is still invalidated when a local run finishes.
	b := scopedAIWeb(t, nil, map[string]string{dep + "/a.go": "package a\n"})
	b.aiBatchRun = a.aiBatchRun
	br, err := b.checklist.open("agent-runs", true)
	if err != nil {
		t.Fatal(err)
	}
	bDir := br.Name()
	br.Close()
	old := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(bDir, old, old); err != nil {
		t.Fatal(err)
	}
	if covered, err := b.analyzedModules(t.Context()); err != nil || len(covered) != 0 {
		t.Fatalf("empty cache prime: %v, %v", covered, err)
	}
	scopeEvents(t, t.Context(), b, webAIRequest{Scope: "all", MaxBatches: new(1), Provider: "codex"})
	if err := os.Chtimes(bDir, old, old); err != nil {
		t.Fatal(err)
	}
	if covered, err := b.analyzedModules(t.Context()); err != nil || !covered[dep] {
		t.Fatalf("local completion did not invalidate cache: %v, %v", covered, err)
	}
}

func TestExcludedFilesDoNotCompleteModuleCoverage(t *testing.T) {
	const name = "example.org/dep"
	a := scopedAIWeb(t, nil, map[string]string{name + "/a.go": "package a\n", name + "/binary": "\x00bin"})
	a.aiBatchRun = func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error) {
		return nil, "", nil
	}
	req := webAIRequest{Scope: "all", MaxBatches: new(2), Provider: "codex", SkipAnalyzed: true}
	for range 2 {
		events := scopeEvents(t, t.Context(), a, req)
		last := events[len(events)-1]
		if last.Reviewed != 1 || last.Skipped != 1 || last.Error != "" {
			t.Fatalf("partially reviewed module: %+v", last)
		}
	}
}
