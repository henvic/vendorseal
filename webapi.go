package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

type webFile struct {
	ID         int    `json:"id"`
	Path       string `json:"path"`
	Module     string `json:"module"`
	Status     string `json:"status"`
	OldVersion string `json:"oldVersion"`
	NewVersion string `json:"newVersion"`
	DocURL     string `json:"docURL,omitempty"`
}

type webIndex struct {
	AIProviders     []aiProvider `json:"aiProviders"`
	Capabilities    bool         `json:"capabilities,omitempty"`
	Vulnerabilities bool         `json:"vulnerabilities,omitempty"`
	Project         string       `json:"project"`
	Base            string       `json:"base"`
	Sources         string       `json:"sources"`
	Files           []webFile    `json:"files"`
	Warning         string       `json:"warning"`
}

type webAPI struct {
	ctx    context.Context // lifetime of the review and its project scans
	mu     sync.Mutex      // serialize access to cached views and notebook updates
	review review
	index  webIndex

	capslock    webScanner[capabilityReports]
	govulncheck webScanner[webVulnReport]
	modules     map[string]map[string]bool // working Go packages by sidebar module
	scan        chan struct{}              // independent of file and note requests
	aiBusy      chan struct{}
	aiRun       func(context.Context, string, string, change, fileView) ([]note, error)
	aiBatchRun  func(context.Context, string, string, string, aiBatch) (map[int][]note, string, error)
}

func newWebAPI(ctx context.Context, r *review, base, module string) *webAPI {
	if base == "" {
		base = "HEAD"
	}
	project := filepath.Base(r.dir)
	if manifest, err := workingManifest(r.dir, "mod"); err == nil && manifest.Module.Path != "" {
		project = manifest.Module.Path
	}
	a := &webAPI{ctx: ctx, review: *r, index: webIndex{
		Project: safeText(project), Base: safeText(base), Sources: r.sources(), Files: []webFile{},
	}}
	// reviewNotes indexes this slice. Both API views use the same file IDs,
	// including when a module filter was supplied on the command line.
	a.review.Files = nil
	a.review.views = make(map[change]fileView)
	a.capslock = detectScanner[capabilityReports]("capslock")
	a.index.Capabilities = a.capslock.binary != ""
	a.govulncheck = detectScanner[webVulnReport]("govulncheck")
	a.index.Vulnerabilities = a.govulncheck.binary != ""
	a.modules = make(map[string]map[string]bool)
	a.scan = make(chan struct{}, 1)
	a.index.AIProviders = aiProviders(r.dir)
	a.aiBusy = make(chan struct{}, 1)
	a.aiRun = runAIReview
	a.aiBatchRun = runAIBatch
	for _, c := range r.allFiles {
		if module != "" && c.Module != module {
			continue
		}
		name := safeText(c.Module)
		a.index.Files = append(a.index.Files, webFile{
			ID: len(a.review.Files), Path: safeText(vendorRelative(c.Path)), Module: name,
			Status: c.Status, OldVersion: safeText(c.OldVersion), NewVersion: safeText(c.NewVersion), DocURL: fileDocURL(c),
		})
		a.review.Files = append(a.review.Files, c)
		if a.modules[name] == nil {
			a.modules[name] = make(map[string]bool)
		}
		if pkg := a.capabilityPackage(c); pkg != "" {
			a.modules[name][pkg] = true
		}
	}
	return a
}

type webRow struct {
	Old  int    `json:"old"`
	New  int    `json:"new"`
	Text string `json:"text"`
}

type webNote struct {
	Tool       string `json:"tool,omitempty"`
	Model      string `json:"model,omitempty"`
	Edited     bool   `json:"edited,omitempty"`
	Resolved   bool   `json:"resolved,omitempty"`
	PatchID    string `json:"patchID"`
	ID         string `json:"id"`
	Version    string `json:"version"`
	File       int    `json:"file"`
	Old        bool   `json:"old"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
	Comment    string `json:"comment"`
	RawComment string `json:"rawComment"` // only used to populate the editor
}

func displayWebNote(file int, n note) webNote {
	lines := strings.Split(strings.ReplaceAll(n.Comment, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = safeSource(line)
	}
	return webNote{
		ID: fmt.Sprintf("%x", sha256.Sum256([]byte(n.filename))), Version: fmt.Sprintf("%x", sha256.Sum256([]byte(n.displayString()))),
		Tool: n.Tool, Model: n.Model, Edited: n.Edited, Resolved: n.Resolved, PatchID: n.Patch,
		File: file, Old: n.Old, Start: n.Start, End: n.End, Comment: strings.Join(lines, "\n"), RawComment: n.Comment,
	}
}

func webNotes(file int, notes []note) []webNote {
	out := make([]webNote, 0, len(notes))
	for _, n := range notes {
		out = append(out, displayWebNote(file, n))
	}
	return out
}

type webView struct {
	CapabilityReport  *webCapabilityReport `json:"capabilityReport,omitempty"`
	CapabilityPackage string               `json:"capabilityPackage,omitempty"`
	CompareURL        string               `json:"compareURL,omitempty"`
	PatchID           string               `json:"patchID"`
	Binary            bool                 `json:"binary"`
	Rows              []webRow             `json:"rows"`
	Source            []string             `json:"source"`
	Notes             []webNote            `json:"notes"`
	Warning           string               `json:"warning"`
}

var publishedVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+incompatible)?$`)

// moduleRelease resolves a vendor/modules.txt version, including a versioned
// replacement. Local replacements have no published version to compare.
func moduleRelease(module, spec string) (string, string) {
	fields := strings.Fields(spec)
	if len(fields) == 4 && fields[1] == "=>" {
		module = fields[2]
		fields = fields[3:]
	}
	if len(fields) != 1 || !publishedVersion.MatchString(fields[0]) {
		return "", ""
	}
	return module, fields[0]
}

func insightsCompare(c change) string {
	oldModule, oldVersion := moduleRelease(c.Module, c.OldVersion)
	newModule, newVersion := moduleRelease(c.Module, c.NewVersion)
	if oldModule == "" || oldModule != newModule || oldVersion == newVersion {
		return ""
	}
	return "https://deps.dev/go/" + url.PathEscape(oldModule) + "/" + url.PathEscape(oldVersion) + "/compare?v2=" + url.QueryEscape(newVersion)
}

func (a *webAPI) file(book *notebook, id int) (any, error) {
	c := a.review.Files[id]
	v, err := a.review.File(c)
	if err != nil {
		return nil, err
	}
	pkg := a.capabilityPackage(c)
	out := webView{
		CapabilityPackage: safeText(pkg),
		CompareURL:        insightsCompare(c),
		PatchID:           v.PatchID, Binary: v.Binary, Warning: safeText(book.warning()),
		Rows: []webRow{}, Source: []string{}, Notes: webNotes(id, book.matching(c.Path, v.PatchID)),
	}
	if pkg != "" {
		if reports, ready := a.capslock.cachedReport(); ready {
			report := reports.forFile(pkg, a.index.Files[id].Path)
			out.CapabilityReport = &report
		}
	}
	if v.Patch != "" {
		for _, row := range diffRows(v.Patch) {
			out.Rows = append(out.Rows, webRow{Old: row.old, New: row.new, Text: safeSource(row.text)})
		}
	}
	if v.Source != "" {
		for line := range strings.SplitSeq(strings.TrimSuffix(v.Source, "\n"), "\n") {
			out.Source = append(out.Source, safeSource(line))
		}
	}
	return out, nil
}

func (a *webAPI) listNotes(book *notebook, summary bool) (any, error) {
	items, skipped, err := book.reviewNotes(&a.review)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"count": len(items)}
	if report, ready := a.govulncheck.cachedReport(); ready {
		result["vulnerabilities"] = len(report.Findings)
	}
	if summary {
		return result, nil
	}
	notes := make([]webNote, 0, len(items))
	for _, item := range items {
		notes = append(notes, displayWebNote(item.file, book.notes[item.note]))
	}
	warning := safeText(book.warning())
	if skipped != 0 {
		warning = strings.TrimSpace(warning + fmt.Sprintf(" Skipped changed files: %d. Reopen the review to refresh.", skipped))
	}
	result["notes"], result["warning"] = notes, warning
	return result, nil
}

type webNoteChange struct {
	File    *int   `json:"file"`
	PatchID string `json:"patchID"`
	Action  string `json:"action"`
	ID      string `json:"id"`
	Version string `json:"version"`
	Range   string `json:"range"`
	Comment string `json:"comment"`
}

var webRange = regexp.MustCompile(`^(old[ \t]+)?([0-9]+)(?:[ \t]*[-–][ \t]*([0-9]+))?$`)

// Validate the complete range field before formatting input for the notebook.
func (req webNoteChange) input() (string, error) {
	m := webRange.FindStringSubmatch(strings.TrimSpace(req.Range))
	if m == nil {
		return "", invalidNote("enter a line or range, e.g. 14, 14-18, or old 14-18")
	}
	if strings.TrimSpace(req.Comment) == "" {
		return "", invalidNote("enter a comment")
	}
	location := m[2]
	if m[3] != "" {
		location += "-" + m[3]
	}
	if m[1] != "" {
		location = "old " + location
	}
	return location + ": " + req.Comment, nil
}

type webError struct {
	status int
	err    error
}

func (e webError) Error() string { return e.err.Error() }

func (a *webAPI) changeNote(book *notebook, req webNoteChange) (any, error) {
	if req.File == nil || *req.File < 0 || *req.File >= len(a.review.Files) {
		return nil, webError{http.StatusBadRequest, errors.New("invalid file ID")}
	}
	id := *req.File
	c := a.review.Files[id]
	if c.Status == "=" {
		return nil, webError{http.StatusBadRequest, errors.New("choose a line in a changed file")}
	}
	v, err := a.review.File(c)
	if err != nil {
		return nil, err
	}
	if req.PatchID != v.PatchID {
		return nil, webError{http.StatusConflict, errors.New("this diff has changed; reopen the review")}
	}
	var input string
	if req.Action == "add" || req.Action == "edit" {
		input, err = req.input()
		if err != nil {
			return nil, err
		}
	}
	switch req.Action {
	case "add":
		err = book.Add(c, v.Patch, input)
	case "edit", "delete", "resolve", "reopen":
		var original note
		for _, n := range book.matching(c.Path, v.PatchID) {
			shown := displayWebNote(id, n)
			if shown.ID == req.ID && shown.Version == req.Version {
				original = n
				break
			}
		}
		if original.filename == "" {
			return nil, webError{http.StatusConflict, errors.New("the note changed or was removed; refresh before trying again")}
		}
		switch req.Action {
		case "edit":
			err = book.Edit(original, c, v.Patch, input)
		case "delete":
			err = book.Delete(original)
		case "resolve", "reopen":
			resolved := req.Action == "resolve"
			if err := book.SetResolved(original, resolved); err != nil {
				return nil, err
			}
			original.Resolved = resolved
			return displayWebNote(id, original), nil
		}
	default:
		return nil, webError{http.StatusBadRequest, errors.New("unknown note action")}
	}
	if err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func webJSON(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		status := http.StatusInternalServerError
		var problem webError
		var invalid invalidNote
		var conflict noteConflict
		switch {
		case errors.As(err, &problem):
			status = problem.status
		case errors.Is(err, errReviewChanged), errors.As(err, &conflict):
			status = http.StatusConflict
		case errors.As(err, &invalid):
			status = http.StatusUnprocessableEntity
		}
		w.WriteHeader(status)
		value = map[string]string{"error": safeText(err.Error())}
	}
	_ = json.NewEncoder(w).Encode(value)
}

func (a *webAPI) respond(w http.ResponseWriter, fn func(*notebook) (any, error)) {
	// Each request sees notes saved by other tabs, the TUI and other processes.
	// notebook.update also checks the record on disk while holding its write lock.
	a.mu.Lock()
	book, err := openNotebook(a.review.dir)
	var value any
	if err == nil {
		value, err = fn(book)
	}
	a.mu.Unlock()
	webJSON(w, value, err)
}

func (a *webAPI) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/ai-plan", a.serveAIPlan)
	mux.HandleFunc("POST /api/ai-review", a.serveAIReview)
	mux.HandleFunc("GET /api/capabilities", a.serveCapabilities)
	mux.HandleFunc("GET /api/vulnerabilities", a.serveVulnerabilities)
	mux.HandleFunc("GET /api/review", func(w http.ResponseWriter, r *http.Request) {
		a.respond(w, func(book *notebook) (any, error) {
			index := a.index
			index.Warning = safeText(book.warning())
			return index, nil
		})
	})
	mux.HandleFunc("GET /api/file", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		if err != nil || id < 0 || id >= len(a.review.Files) {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("file not in this review")})
			return
		}
		a.respond(w, func(book *notebook) (any, error) { return a.file(book, id) })
	})
	mux.HandleFunc("GET /api/notes", func(w http.ResponseWriter, r *http.Request) {
		a.respond(w, func(book *notebook) (any, error) {
			return a.listNotes(book, r.URL.Query().Get("summary") == "1")
		})
	})
	mux.HandleFunc("POST /api/notes", func(w http.ResponseWriter, r *http.Request) {
		var req webNoteChange
		if err := readWebJSON(w, r, 8<<20, &req); err != nil {
			webJSON(w, nil, err)
			return
		}
		a.respond(w, func(book *notebook) (any, error) { return a.changeNote(book, req) })
	})
}

func readWebJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return webError{http.StatusUnsupportedMediaType, errors.New("expected application/json")}
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return webError{http.StatusRequestEntityTooLarge, err}
		}
		return webError{http.StatusBadRequest, err}
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return webError{http.StatusBadRequest, err}
	}
	return nil
}
