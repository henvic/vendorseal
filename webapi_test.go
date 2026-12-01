package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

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

func TestProjectScanSurvivesNavigation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &webAPI{ctx: t.Context(), scan: make(chan struct{}, 1)}
		var scanner webScanner[int]
		complete := make(chan struct{})
		calls := 0
		run := func(ctx context.Context, _ string, _ *review) (int, error) {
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
			report, err := scanner.projectReport(a, httptest.NewRecorder(), r, webScanTimeout, run)
			if report != 42 || err != nil {
				t.Errorf("shared scan returned %d, %v", report, err)
			}
		}
		tab, leave := context.WithCancel(t.Context())
		go request(tab)
		synctest.Wait()
		leave()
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

func TestInsightsCompare(t *testing.T) {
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
	} {
		if got := insightsCompare(change{Module: module, OldVersion: tc.old, NewVersion: tc.new}); got != tc.want {
			t.Errorf("comparing %q to %q: got %q, want %q", tc.old, tc.new, got, tc.want)
		}
	}
}

func TestFileDocURL(t *testing.T) {
	const module = "github.com/go-logr/logr"
	for _, tc := range []struct{ file, status, version, want string }{
		{"funcr/funcr.go", "M", "v1.4.3", module + "@v1.4.3/funcr"},
		{"funcr/funcr.go", "D", "", module + "@v1.4.2/funcr"},
		{"CHANGES.md", "M", "v1.4.3", module + "@v1.4.3"},
		{"funcr/funcr.go", "M", "v1.4.3 => example.org/fork v1.5.0", "example.org/fork@v1.5.0/funcr"},
		{"funcr/funcr.go", "M", "v1.4.3 => ../local", ""},
	} {
		c := change{Path: "vendor/" + module + "/" + tc.file, Module: module, Status: tc.status, OldVersion: "v1.4.2", NewVersion: tc.version}
		want := tc.want
		if want != "" {
			want = "https://pkg.go.dev/" + want
		}
		if got := fileDocURL(c); got != want {
			t.Errorf("%s (%s, %q): got %q, want %q", tc.file, tc.status, tc.version, got, want)
		}
	}
}

func TestWebReviewAndSharedNotes(t *testing.T) {
	dir := t.TempDir()
	const dep = "example.org/dep"
	const project = "github.com/henvic/pgxtutorial"
	const path = "vendor/" + dep + "/file.go"
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.mod", "module \""+project+"\" // review target\n")
	fixtureFile(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	fixtureFile(t, dir, path, "old\nkeep\n")
	fixtureFile(t, dir, "vendor/"+dep+"/same.go", "package same\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, "vendor/modules.txt", "# "+dep+" v1.1.0\n"+dep+"\n")
	fixtureFile(t, dir, path, "\tupdated\tvalue\u202e\nkeep\n")
	r, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mux := http.NewServeMux()
	api := newWebAPI(t.Context(), r, base, dep)
	api.routes(mux)
	var index webIndex
	webRequest(t, mux, "/api/review", nil, 200, &index)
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
	if want := "https://deps.dev/go/example.org%2Fdep/v1.0.0/compare?v2=v1.1.0"; view.CompareURL != want {
		t.Fatalf("file comparison link: got %q, want %q", view.CompareURL, want)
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
	book, err := openNotebook(dir)
	if err != nil || len(book.notes) != 1 || book.notes[0].Comment != comment || book.notes[0].Path != path || !book.notes[0].Old {
		t.Fatalf("saved note: %+v, %v", book, err)
	}
	var list struct{ Notes []webNote }
	webRequest(t, mux, "/api/notes", nil, 200, &list)
	if len(list.Notes) != 1 || list.Notes[0].Comment != "value⟦U+202E⟧\nsecond\tline" || list.Notes[0].RawComment != comment || list.Notes[0].End != 2 {
		t.Fatalf("listed notes: %+v", list)
	}
	n := list.Notes[0]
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
		webRequest(t, mux, "/api/notes", action, 409, nil)
		var saved struct{ Notes []webNote }
		webRequest(t, mux, "/api/notes", nil, 200, &saved)
		if len(saved.Notes) != 1 || saved.Notes[0] != resolved {
			t.Fatalf("listed resolved notes: %+v", saved.Notes)
		}
		action.Action, action.Version = "reopen", resolved.Version
		var reopened webNote
		webRequest(t, mux, "/api/notes", action, 200, &reopened)
		if reopened.Resolved || reopened.Version == resolved.Version || reopened.ID != n.ID {
			t.Fatalf("reopened note: %+v", reopened)
		}
		n = reopened
	})
	change.Action, change.ID, change.Version, change.Range, change.Comment = "edit", n.ID, n.Version, "1 - 2", "15: new note"
	lock := filepath.Join(notesDir, book.notes[0].filename+".tmp")
	fixtureFile(t, dir, lock, "")
	webRequest(t, mux, "/api/notes", change, 409, nil)
	if err := os.Remove(filepath.Join(dir, lock)); err != nil {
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
	unwritable := &notebook{dir: filepath.Join(dir, path)}
	_, err = api.changeNote(unwritable, change)
	w := httptest.NewRecorder()
	webJSON(w, nil, err)
	if w.Code != 500 {
		t.Fatalf("storage failure: got %d, %v", w.Code, err)
	}
	fixtureFile(t, dir, path, "newer working copy\n")
	var problem map[string]string
	webRequest(t, mux, "/api/notes", change, 409, &problem)
	if !strings.Contains(problem["error"], "changed since opening") {
		t.Fatalf("stale file: %v", problem)
	}
}

func TestWebWorkspaceName(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.work", "go 1.24\nuse ./app\n")
	fixtureFile(t, dir, "app/go.mod", "module example.org/app\n")
	api := newWebAPI(t.Context(), &review{dir: dir}, "", "")
	if api.index.Project != filepath.Base(dir) {
		t.Errorf("workspace name: got %q, want %q", api.index.Project, filepath.Base(dir))
	}
}

func TestWebNoteWarnings(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const changed, unchanged = "vendor/a.go", "vendor/b.go"
	fixtureFile(t, dir, changed, "base\n")
	fixtureFile(t, dir, unchanged, "same\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, changed, "working\n")
	r, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mux := http.NewServeMux()
	newWebAPI(t.Context(), r, base, "").routes(mux)
	book := notebook{dir: dir}
	if err := book.Add(change{Path: unchanged}, notePatch, "14: historical note"); err != nil {
		t.Fatal(err)
	}
	patch, err := r.Patch(r.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Add(r.Files[0], patch, "1: current note"); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, unchanged, "changed after opening\n")
	fixtureFile(t, dir, notesDir+"/broken.json", "{")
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
	fixtureFile(t, dir, changed, "changed after opening\n")
	check("/api/notes", warning+" Skipped changed files: 1. Reopen the review to refresh.")
	checkCount(0)
	if err := os.Remove(filepath.Join(dir, notesDir, "broken.json")); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, changed, "working\n")
	check("/api/notes", "")
	check("/api/file?id=0", "")
}
