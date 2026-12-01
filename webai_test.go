package main

import (
	"bytes"
	"context"
	"encoding/json"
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
)

func TestWebAIReview(t *testing.T) {
	dir := t.TempDir()
	const dep = "example.org/dep"
	const path = "vendor/" + dep + "/file.go"
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	fixtureFile(t, dir, path, "before\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, path, "after\n")
	r, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := newWebAPI(t.Context(), r, base, dep)
	a.index.AIProviders = []aiProvider{{ID: "codex", Name: "Codex"}, {ID: "agy", Name: "Antigravity", Unavailable: "unavailable"}}
	mux := http.NewServeMux()
	a.routes(mux)
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	id := 0
	req := webAIRequest{File: &id, Provider: "codex", PatchID: view.PatchID}
	const route = "/api/ai-review"
	a.aiRun = func(context.Context, string, string, change, fileView) ([]note, error) {
		t.Fatal("invalid request reached the provider")
		return nil, nil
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

	finding := func(_ context.Context, project, provider string, c change, v fileView) ([]note, error) {
		if project != dir || c.Path != path || patchID(v.Patch) != req.PatchID || v.PatchID != req.PatchID || provider != "codex" {
			t.Errorf("unexpected review in %q of %q for %q with %q", project, c.Path, v.PatchID, provider)
		}
		return []note{{Path: c.Path, Patch: v.PatchID, Tool: provider, Start: 1, End: 1, Comment: "Potential missing validation."}}, nil
	}
	a.aiRun = finding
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
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "resolve", File: req.File, PatchID: req.PatchID,
		ID: n.ID, Version: n.Version}, 200, nil)
	webRequest(t, mux, route, req, 200, &result)
	if result.Added != 0 || len(result.Notes) != 1 || !result.Notes[0].Resolved || result.Notes[0].Edited {
		t.Fatalf("rerun after resolving AI note: %+v", result)
	}
	n = result.Notes[0]
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "edit", File: req.File, PatchID: req.PatchID,
		ID: n.ID, Version: n.Version, Range: "1", Comment: "Investigate the missing validation."}, 200, nil)
	result = webAIResult{}
	webRequest(t, mux, route, req, 200, &result)
	if result.Added != 0 || len(result.Notes) != 1 || !result.Notes[0].Edited || !result.Notes[0].Resolved || result.Notes[0].Tool != "codex" || result.Notes[0].Version == n.Version {
		t.Fatalf("rerun after human edit: %+v", result)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan int, 1)
	a.aiRun = func(ctx context.Context, project, provider string, c change, v fileView) ([]note, error) {
		close(started)
		<-ctx.Done()
		// A provider can finish returning output while a client cancels.
		return []note{{Path: path, Patch: v.PatchID, Tool: provider, Start: 1, End: 1, Comment: "Canceled."}}, nil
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
	a.aiRun = func(ctx context.Context, project, provider string, c change, v fileView) ([]note, error) {
		fixtureFile(t, dir, path, "changed since the review started\n")
		return finding(ctx, project, provider, c, v)
	}
	webRequest(t, mux, route, req, 409, nil)
	book, err := openNotebook(dir)
	if err != nil || len(book.notes) != 1 || book.notes[0].Comment != "Investigate the missing validation." {
		t.Fatalf("notes after cancellation and file change: %v, %v", book, err)
	}
}

// Each fixture uses an injected provider. No external CLI or model runs.
func scopedAIWeb(t *testing.T, before, after map[string]string) *webAPI {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const modules = "# example.org/dep v1.0.0\nexample.org/dep\n# example.org/dep/sub v1.0.0\nexample.org/dep/sub\n"
	fixtureFile(t, dir, "vendor/modules.txt", modules)
	for path, content := range before {
		fixtureFile(t, dir, "vendor/"+path, content)
	}
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	for path, content := range after {
		fixtureFile(t, dir, "vendor/"+path, content)
	}
	r, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	a := newWebAPI(t.Context(), r, base, "")
	a.index.AIProviders = []aiProvider{{ID: "codex", Name: "Codex"}}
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
	a.aiBatchRun = func(_ context.Context, dir, provider, model string, b aiBatch) (map[int][]note, string, error) {
		calls++
		sentBytes += int64(b.promptBytes())
		if dir != a.review.dir || provider != "codex" || model != "fixture-model" {
			t.Fatal("wrong project or reviewer")
		}
		notes := make(map[int][]note)
		for _, f := range b.files {
			paths = append(paths, f.change.Path)
			notes[f.id] = []note{{Path: f.change.Path, Patch: f.patchID, Start: 1, End: 1, Comment: "Check input validation.", Tool: provider}}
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
	if len(a.review.views) != 0 {
		t.Fatal("batch review retained source files in the browser cache")
	}
}

func TestWebAIBatchRevalidation(t *testing.T) {
	const path = "example.org/dep/a.go"
	const other = "example.org/dep/b.go"
	a := scopedAIWeb(t, nil, map[string]string{path: "one\n", other: "two\n"})
	a.aiBatchRun = func(_ context.Context, dir, provider, model string, b aiBatch) (map[int][]note, string, error) {
		// The provider cites a.go, but could have used the now-stale b.go
		// as context. Neither file's findings may be saved.
		fixtureFile(t, dir, "vendor/"+other, "new contents\n")
		f := b.files[0]
		return map[int][]note{f.id: {{Path: f.change.Path, Patch: f.patchID, Start: 1, End: 1, Comment: "Check the caller.", Tool: provider}}}, "", nil
	}
	limit := 2
	events := scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last := events[len(events)-1]
	if last.Reviewed != 0 || last.Added != 0 || !strings.Contains(last.Error, errReviewChanged.Error()) {
		t.Fatalf("stale batch: %+v", last)
	}
	book, err := openNotebook(a.review.dir)
	if err != nil || len(book.notes) != 0 {
		t.Fatalf("stale notes stored: %+v, %v", book, err)
	}
}

func TestWebAIScopedCancel(t *testing.T) {
	a := scopedAIWeb(t, nil, map[string]string{"example.org/dep/file.go": "package dep\n"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.aiBatchRun = func(_ context.Context, _, provider, _ string, b aiBatch) (map[int][]note, string, error) {
		f := b.files[0]
		cancel() // response arrives concurrently with the browser leaving
		return map[int][]note{f.id: {{Path: f.change.Path, Patch: f.patchID, Start: 1, End: 1, Comment: "Discard this.", Tool: provider}}}, "", nil
	}
	limit := 1
	events := scopeEvents(t, ctx, a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last := events[len(events)-1]
	if last.Added != 0 || last.Reviewed != 0 || last.Error != context.Canceled.Error() {
		t.Fatalf("canceled review: %+v", events)
	}
	book, err := openNotebook(a.review.dir)
	if err != nil || len(book.notes) != 0 {
		t.Fatalf("canceled review saved notes: %+v, %v", book, err)
	}
}

func TestWebAIStopsProviderChildren(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix process-group fixture")
	}
	a := scopedAIWeb(t, nil, map[string]string{"example.org/dep/file.go": "package dep\n"})
	a.index.AIProviders = []aiProvider{{ID: "claude", Name: "Claude Code"}}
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
	a.aiBatchRun = func(_ context.Context, dir, provider, model string, b aiBatch) (map[int][]note, string, error) {
		calls++
		if calls == 2 {
			return nil, "", context.DeadlineExceeded
		}
		f := b.files[0]
		return map[int][]note{f.id: {{Path: f.change.Path, Patch: f.patchID, Start: 1, End: 1, Comment: "Check earlier change.", Tool: provider}}}, "", nil
	}
	limit := 2
	events := scopeEvents(t, t.Context(), a, webAIRequest{Scope: "all", Provider: "codex", MaxBatches: &limit})
	last := events[len(events)-1]
	if calls != 2 || last.Reviewed != 2 || last.Total != 3 || last.Findings != 1 || last.Added != 1 || !strings.Contains(last.Error, "timed out") {
		t.Fatalf("partial run: %+v, calls %d", events, calls)
	}
	book, err := openNotebook(a.review.dir)
	if err != nil || len(book.notes) != 1 || book.notes[0].Path != "vendor/example.org/dep/a.go" {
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
	a.capslock.scan = &webScan[capabilityReports]{done: done, report: capabilityReports{dep: {
		NewCapabilities: []webCapability{{Name: "NETWORK", Locations: []webCapabilityLocation{{webLocation: webLocation{Path: path, Line: 1}}}}},
	}}}
	webRequest(t, mux, "/api/ai-plan?scope=all", nil, 200, &withHints)
	if !withHints.Capabilities || withHints.Bytes <= plain.Bytes {
		t.Fatalf("plan with cached hints: %+v, original %+v", withHints, plain)
	}
	for _, plan := range []webAIPlan{plain, withHints} {
		a.aiBatchRun = func(_ context.Context, _, _, _ string, b aiBatch) (map[int][]note, string, error) {
			if int64(b.promptBytes()) != plan.Bytes || b.files[0].hasCapabilities != plan.Capabilities {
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
