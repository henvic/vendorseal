package webui

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/buildinfo"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

type webFile struct {
	ID                int    `json:"id"`
	Path              string `json:"path"`
	Module            string `json:"module"`
	Status            string `json:"status"`
	OldVersion        string `json:"oldVersion"`
	NewVersion        string `json:"newVersion"`
	DocURL            string `json:"docURL,omitempty"`
	GeneratedManifest bool   `json:"generatedManifest,omitempty"`
	Reviewed          bool   `json:"reviewed,omitempty"`
}

type webIndex struct {
	Build              buildinfo.Info              `json:"build"`
	ModuleLines        map[string]moduleLines      `json:"moduleLines,omitempty"`
	ModuleComparisons  map[string]string           `json:"moduleComparisons,omitempty"`
	ModuleDependencies map[string]moduleDependency `json:"moduleDependencies,omitempty"`
	AIProviders        []ai.Provider               `json:"aiProviders"`
	Capabilities       bool                        `json:"capabilities,omitempty"`
	Vulnerabilities    bool                        `json:"vulnerabilities,omitempty"`
	Project            string                      `json:"project"`
	Base               string                      `json:"base"`
	BaseSource         string                      `json:"baseSource"`
	WorkingSource      string                      `json:"workingSource"`
	Workspace          bool                        `json:"workspace,omitempty"`
	Vendored           bool                        `json:"vendored,omitempty"`
	Files              []webFile                   `json:"files"`
	Warning            string                      `json:"warning"`
	ChecklistError     string                      `json:"checklistError,omitempty"`
}

type webAPI struct {
	ctx       context.Context // lifetime of the review and its project scans
	notesMu   sync.Mutex      // serialize notebook updates from this server
	review    *review.Session
	module    string // module selected with -module, empty for the full review
	files     []review.Change
	index     webIndex
	checklist reviewChecklist

	linesMu                     sync.Mutex
	lineCounts                  map[string]moduleLines
	workingImports, baseImports webScanner[map[string]review.ImportPath]
	capslock                    webScanner[capabilityScan]
	userCacheDir                string // OS cache directory; empty disables persistence
	govulncheck                 webScanner[webVulnReport]
	modules                     map[string]map[string]bool // working Go packages by sidebar module
	versions                    chan struct{}              // independent of longer analysis jobs
	scan                        chan struct{}              // independent of file and note requests
	workers                     sync.WaitGroup             // browser opener and project scans
	aiBusy                      chan struct{}
	jobs                        aiJobs
	coverage                    moduleCoverage
	aiFileRun                   func(context.Context, string, ai.Options, review.Change, review.View, []string) ([]review.Note, string, error)
	aiBatchRun                  func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error)
}

func sourceLabel(input, files string) string {
	switch input {
	case "go.mod", "go.work":
		return "From " + input
	case "vendor/":
		return files
	case "empty":
		return "No dependency source"
	default:
		return ""
	}
}

func newWebAPI(ctx context.Context, r *review.Session, base, module string) *webAPI {
	if base == "" {
		base = "HEAD"
	}
	project := r.ProjectName(ctx)
	baseInput, workingInput := r.SourceInputs()
	a := &webAPI{ctx: ctx, review: r, module: module, index: webIndex{
		Build:   buildinfo.Read(),
		Project: display.Text(project), Base: display.Text(base), Files: []webFile{},
		BaseSource: sourceLabel(baseInput, "Checked-in files"), WorkingSource: sourceLabel(workingInput, "Local files"),
		Workspace: r.Workspace, Vendored: workingInput == "vendor/",
	}}
	a.capslock = detectScanner[capabilityScan](r.RepoRoot(), "capslock")
	userDir, _ := os.UserConfigDir()
	a.checklist = reviewChecklist{userDir: userDir, repo: r.RepoRoot(), project: r.Dir}
	a.userCacheDir, _ = os.UserCacheDir()
	a.index.Capabilities = a.capslock.binary != ""
	a.govulncheck = detectScanner[webVulnReport](r.RepoRoot(), "govulncheck")
	a.index.Vulnerabilities = a.govulncheck.binary != ""
	a.index.ModuleComparisons = make(map[string]string)
	a.index.ModuleDependencies = moduleDependencies(ctx, r, module)
	a.workingImports.binary, a.baseImports.binary = "go list", "go list"
	// Browsing an import path can proceed while a capability or vulnerability scan runs.
	a.workingImports.queue = make(chan struct{}, 1)
	a.baseImports.queue = a.workingImports.queue
	a.modules = make(map[string]map[string]bool)
	a.scan = make(chan struct{}, 1)
	a.versions = make(chan struct{}, 1)
	a.index.AIProviders = ai.Providers(r.RepoRoot())
	a.aiBusy = make(chan struct{}, 1)
	a.aiFileRun = ai.ReviewFile
	a.aiBatchRun = ai.ReviewBatch
	sourcePackages := make(map[string]bool)
	// The sidebar and notebook use positions in the same filtered file list.
	for _, c := range r.Inventory {
		pkg := a.capabilityPackage(c)
		if pkg != "" {
			sourcePackages[pkg] = true
		}
		if module != "" && c.Module != module {
			continue
		}
		name := display.Text(c.Module)
		if !c.GeneratedManifest && a.index.ModuleComparisons[name] == "" {
			if link := insightsCompare(c); link != "" {
				a.index.ModuleComparisons[name] = link
			}
		}
		a.index.Files = append(a.index.Files, webFile{
			ID: len(a.files), Path: display.Text(review.VendorRelative(c.Path)), Module: name,
			Status: c.Status, OldVersion: display.Text(c.OldVersion), NewVersion: display.Text(c.NewVersion), DocURL: fileDocURL(c),
			GeneratedManifest: c.GeneratedManifest,
		})
		a.files = append(a.files, c)
		if a.modules[name] == nil {
			a.modules[name] = make(map[string]bool)
		}
		if pkg != "" {
			a.modules[name][pkg] = true
		}
	}
	// An entry without any Go files has no sidebar row of its own. Show
	// its scan result under the module that declared it in modules.txt.
	if a.index.Capabilities {
		for owner, pkg := range vendorPackages(r.VendorManifest) {
			members := a.modules[display.Text(owner)]
			if members == nil && module == "" {
				members = a.modules["vendor"] // the manifest itself
			}
			if members != nil && !sourcePackages[pkg] {
				members[pkg] = true
			}
		}
	}
	return a
}

type webRow struct {
	Old  int    `json:"old"`
	New  int    `json:"new"`
	Text string `json:"text"`
}

type webAnnotation struct {
	review.Assessment
	RunID      string `json:"runID,omitempty"`
	SourceID   string `json:"sourceID,omitempty"`
	Tool       string `json:"tool,omitempty"`
	Model      string `json:"model,omitempty"`
	Edited     bool   `json:"edited,omitempty"`
	Resolved   bool   `json:"resolved,omitempty"`
	Old        bool   `json:"old"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
	OtherStart int    `json:"otherStart,omitempty"`
	OtherEnd   int    `json:"otherEnd,omitempty"`
	Comment    string `json:"comment"`
}

type webNote struct {
	webAnnotation
	CreatedAt  time.Time `json:"createdAt,omitzero"`
	PatchID    string    `json:"patchID,omitempty"`
	ID         string    `json:"id"`
	Version    string    `json:"version"`
	File       int       `json:"file"`
	RawComment string    `json:"rawComment"` // only used to populate the editor
}

type webOtherDiffNote struct {
	ID        string    `json:"id,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
	webAnnotation
	Path string `json:"path"`
}

func displayAnnotation(n review.Note) webAnnotation {
	lines := strings.Split(strings.ReplaceAll(n.Comment, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = display.Source(line)
	}
	return webAnnotation{
		Assessment: review.Assessment{RedFlag: n.RedFlag, Evidence: display.Text(n.Evidence), Check: display.Text(n.Check)},
		RunID:      n.RunID, SourceID: n.Source, Tool: n.Tool, Model: n.Model, Edited: n.Edited, Resolved: n.Resolved,
		Old: n.Old, Start: n.Start, End: n.End, OtherStart: n.OtherStart, OtherEnd: n.OtherEnd,
		Comment: strings.Join(lines, "\n"),
	}
}

func noteID(n review.Note) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(n.Filename())))
}

func noteVersion(n review.Note) string {
	// A deleted and recreated tool finding can have the same filename and text.
	version := n.CreatedAt.UTC().Format(time.RFC3339Nano) + "\x00" + n.DisplayString()
	return fmt.Sprintf("%x", sha256.Sum256([]byte(version)))
}

func currentWebNote(book *review.Notebook, c review.Change, v review.View, id, version string) (review.Note, bool) {
	for _, n := range book.MatchingView(c, v) {
		if noteID(n) == id && noteVersion(n) == version {
			return n, true
		}
	}
	return review.Note{}, false
}

func displayWebNote(file int, n review.Note) webNote {
	return webNote{
		webAnnotation: displayAnnotation(n),
		ID:            noteID(n),
		Version:       noteVersion(n),
		CreatedAt:     n.CreatedAt.UTC(),
		PatchID:       n.Patch,
		File:          file,
		RawComment:    n.Comment,
	}
}

func webNotes(file int, notes []review.Note) []webNote {
	out := make([]webNote, 0, len(notes))
	for _, n := range notes {
		out = append(out, displayWebNote(file, n))
	}
	return out
}

type webView struct {
	CapabilityReport  *webFileCapabilities `json:"capabilityReport,omitempty"`
	CapabilityPackage string               `json:"capabilityPackage,omitempty"`
	CompareURL        string               `json:"compareURL,omitempty"`
	PatchID           string               `json:"patchID"`
	SourceID          string               `json:"sourceID,omitempty"`
	Binary            bool                 `json:"binary"`
	Rows              []webRow             `json:"rows"`
	Source            []string             `json:"source"`
	Notes             []webNote            `json:"notes"`
	Flags             []webFlag            `json:"flags,omitempty"`
	FlagWarning       string               `json:"flagWarning,omitempty"`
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
	host, _, _ := strings.Cut(module, "/")
	if len(fields) != 1 || !publishedVersion.MatchString(fields[0]) || !fs.ValidPath(module) ||
		host == "." || !strings.Contains(host, ".") {
		return "", ""
	}
	return module, fields[0]
}

func insightsCompare(c review.Change) string {
	oldModule, oldVersion := moduleRelease(c.Module, c.OldVersion)
	newModule, newVersion := moduleRelease(c.Module, c.NewVersion)
	if oldModule == "" || oldModule != newModule || oldVersion == newVersion {
		return ""
	}
	return "https://deps.dev/go/" + url.PathEscape(oldModule) + "/" + url.PathEscape(oldVersion) + "/compare?v2=" + url.QueryEscape(newVersion)
}

func (a *webAPI) file(ctx context.Context, book *review.Notebook, id int, notesOnly bool) (any, error) {
	c := a.files[id]
	v, err := a.review.CachedFile(ctx, c)
	if err != nil {
		return nil, err
	}
	out := webView{
		PatchID: v.PatchID, SourceID: v.SourceID, Binary: v.Binary, Warning: display.Text(book.Warning()),
		Rows: []webRow{}, Source: []string{}, Notes: webNotes(id, book.MatchingView(c, v)),
	}
	if notesOnly {
		return out, nil
	}
	if !c.GeneratedManifest {
		flags, err := a.checklist.flags()
		if err != nil {
			out.FlagWarning = display.Text("Could not load follow-up flags: " + err.Error())
		} else {
			out.Flags = flagsInView(ctx, id, c, v, flags[reviewKey(c.Path)])
		}
	}
	out.CompareURL = insightsCompare(c)
	pkg := a.capabilityPackage(c)
	out.CapabilityPackage = display.Text(pkg)
	if pkg != "" {
		if reports, ready := a.capslock.cachedReport(); ready {
			report := reports.latest("working").forFile(pkg, a.index.Files[id].Path)
			report.markCalls(v.Source)
			out.CapabilityReport = &report
		}
	}
	if v.Patch != "" {
		for _, row := range review.Rows(v.Patch) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out.Rows = append(out.Rows, webRow{Old: row.Old, New: row.New, Text: display.Source(row.Text)})
		}
	}
	if v.Source != "" {
		for line := range strings.SplitSeq(strings.TrimSuffix(v.Source, "\n"), "\n") {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			out.Source = append(out.Source, display.Source(line))
		}
	}
	return out, nil
}

func (a *webAPI) listNotes(ctx context.Context, book *review.Notebook, summary bool) (any, error) {
	result := make(map[string]any)
	if report, ready := a.govulncheck.cachedReport(); ready {
		result["vulnerabilities"] = len(report.Findings)
	}
	redFlags := make(map[string]int)
	countFlag := func(c review.Change, n review.Note) {
		if n.Tool != "" && n.RedFlag && !n.Resolved {
			redFlags[display.Text(c.Module)]++
			result["redFlags"] = redFlags
		}
	}
	if summary {
		count := 0
		err := book.VisitCurrent(ctx, a.review, a.files, func(c review.Change, n review.Note) {
			count++
			countFlag(c, n)
		})
		result["count"] = count
		return result, err
	}
	excerpts := make(map[int]*noteExcerpt)
	list, err := book.ListWithViews(ctx, a.review, a.files, a.module, func(v review.View, indices []review.NoteIndex) {
		noteExcerpts(ctx, excerpts, v, book, indices)
	})
	if err != nil {
		return nil, err
	}
	result["count"] = len(list.Current)
	notes := make([]listedNote, 0, len(list.Current))
	for _, item := range list.Current {
		countFlag(a.files[item.File], book.Notes[item.Note])
		notes = append(notes, listedNote{webNote: displayWebNote(item.File, book.Notes[item.Note]), Excerpt: excerpts[item.Note]})
	}
	other := make([]webOtherDiffNote, 0, len(list.OtherDiffs))
	for _, n := range list.OtherDiffs {
		item := webOtherDiffNote{
			Path: display.Text(review.VendorRelative(n.Path)), webAnnotation: displayAnnotation(n),
		}
		if n.RunID != "" {
			item.ID = noteID(n)
			item.CreatedAt = n.CreatedAt
		}
		other = append(other, item)
	}
	result["otherDiffNotes"] = other
	warning := display.Text(book.Warning())
	if list.ChangedFiles != 0 {
		warning = strings.TrimSpace(warning + fmt.Sprintf(" Skipped changed files: %d. Reopen the review to refresh.", list.ChangedFiles))
	}
	result["notes"], result["warning"] = notes, warning
	return result, nil
}

type webNoteChange struct {
	File     *int   `json:"file"`
	PatchID  string `json:"patchID"`
	SourceID string `json:"sourceID"`
	Action   string `json:"action"`
	ID       string `json:"id"`
	Version  string `json:"version"`
	Range    string `json:"range"`
	Comment  string `json:"comment"`
}

// Validate the complete range field before formatting input for the notebook.
func (req webNoteChange) input() (string, error) {
	if _, err := review.ParseNoteRange(req.Range); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.Comment) == "" {
		return "", review.InvalidNoteError("enter a comment")
	}
	return strings.TrimSpace(req.Range) + ": " + req.Comment, nil
}

type webError struct {
	status int
	err    error
}

func (e webError) Error() string { return e.err.Error() }

func (a *webAPI) changeNote(ctx context.Context, book *review.Notebook, req webNoteChange) (any, error) {
	id := *req.File
	c := a.files[id]
	if (req.PatchID == "") == (req.SourceID == "") {
		return nil, webError{http.StatusBadRequest, errors.New("provide exactly one of patchID or sourceID")}
	}
	if req.PatchID != "" && c.Status == "=" {
		return nil, webError{http.StatusBadRequest, errors.New("open Full file to annotate an unchanged file")}
	}
	v, err := a.review.CachedFile(ctx, c)
	if err != nil {
		return nil, err
	}
	if req.PatchID != "" && req.PatchID != v.PatchID {
		return nil, webError{http.StatusConflict, errors.New("this diff has changed; reopen the review")}
	}
	if req.SourceID != "" && req.SourceID != v.SourceID {
		return nil, webError{http.StatusConflict, errors.New("this file has changed; reopen the review")}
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
		if req.SourceID != "" {
			err = book.AddSource(c, v, input)
		} else {
			err = book.Add(c, v.Patch, input)
		}
	case "edit", "delete", "resolve", "reopen":
		original, ok := currentWebNote(book, c, v, req.ID, req.Version)
		if !ok || original.Source != req.SourceID || original.Patch != req.PatchID {
			return nil, webError{http.StatusConflict, errors.New("the note changed or was removed; refresh before trying again")}
		}
		switch req.Action {
		case "edit":
			if req.SourceID != "" {
				err = book.EditSource(original, c, v, input)
			} else {
				err = book.Edit(original, c, v.Patch, input)
			}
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
		var invalidNote review.InvalidNoteError
		var invalidInput ai.InputError
		var conflict review.NoteConflictError
		switch {
		case errors.As(err, &problem):
			status = problem.status
		case errors.Is(err, review.ErrChanged), errors.As(err, &conflict):
			status = http.StatusConflict
		case errors.As(err, &invalidNote), errors.As(err, &invalidInput):
			status = http.StatusUnprocessableEntity
		}
		w.WriteHeader(status)
		value = map[string]string{"error": display.Text(err.Error())}
	}
	_ = json.NewEncoder(w).Encode(value)
}

func (a *webAPI) respond(w http.ResponseWriter, r *http.Request, fn func(*review.Notebook) (any, error)) {
	value, err := a.withNotebook(r, fn)
	webJSON(w, value, err)
}

func (a *webAPI) withNotebook(r *http.Request, fn func(*review.Notebook) (any, error)) (any, error) {
	// Each request sees changes from other tabs and processes. Note files
	// are published by rename, so readers can open them during an update.
	if r.Method == http.MethodPost {
		a.notesMu.Lock()
		defer a.notesMu.Unlock()
	}
	book, err := review.OpenNotebook(r.Context(), a.review.Dir)
	if err != nil {
		return nil, err
	}
	return fn(book)
}

type moduleLines struct {
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
	// Per-file totals let the cost preview account for oversized diffs without reading them.
	FileLines []int `json:"fileLines"`
}

func (a *webAPI) serveModuleLines(w http.ResponseWriter, r *http.Request) {
	resume := pauseWriteDeadline(w)
	counts, err := a.countModuleLines(r.Context())
	resume()
	webJSON(w, counts, err)
}

func (a *webAPI) countModuleLines(ctx context.Context) (map[string]moduleLines, error) {
	a.linesMu.Lock()
	defer a.linesMu.Unlock()
	if a.lineCounts != nil {
		return a.lineCounts, nil
	}
	var changed []review.Change
	for _, c := range a.files {
		if !c.GeneratedManifest && c.Status != "=" {
			changed = append(changed, c)
		}
	}
	lines, err := a.review.CountLines(ctx, changed)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]moduleLines)
	for i, c := range changed {
		name := display.Text(c.Module)
		n := counts[name]
		n.Added += lines[i].Added
		n.Deleted += lines[i].Deleted
		n.FileLines = append(n.FileLines, lines[i].Added+lines[i].Deleted)
		counts[name] = n
	}
	a.lineCounts = counts
	return counts, nil
}

func (a *webAPI) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/flags", func(w http.ResponseWriter, r *http.Request) {
		resume := pauseWriteDeadline(w)
		result, err := a.listFlags(r.Context())
		resume()
		webJSON(w, result, err)
	})
	mux.HandleFunc("POST /api/flags", a.serveFlag)
	mux.HandleFunc("POST /api/reviewed", a.serveReviewed)
	mux.HandleFunc("POST /api/updates", a.serveUpdates)
	mux.HandleFunc("GET /api/ai-message", a.serveRunMessage)
	mux.HandleFunc("GET /api/ai-runs", a.serveRuns)
	mux.HandleFunc("GET /api/ai-job", a.serveAIJob)
	mux.HandleFunc("POST /api/ai-job/cancel", a.serveAIJob)
	mux.HandleFunc("POST /api/ai-job/continue", a.serveContinueRun)
	mux.HandleFunc("GET /api/ai-models", func(w http.ResponseWriter, r *http.Request) {
		models, err := ai.Models(r.Context(), a.review.RepoRoot(), r.URL.Query().Get("provider"))
		webJSON(w, models, err)
	})
	mux.HandleFunc("GET /api/module-lines", a.serveModuleLines)
	mux.HandleFunc("POST /api/module-why", a.serveModuleWhy)
	mux.HandleFunc("POST /api/module-versions", a.serveModuleVersions)
	mux.HandleFunc("POST /api/ai-estimate", a.serveAIEstimate)
	mux.HandleFunc("POST /api/ai-plan", a.serveAIPlan)
	mux.HandleFunc("GET /api/ai-plan", a.serveAIPlan)
	mux.HandleFunc("POST /api/ai-review", a.serveAIReview)
	mux.HandleFunc("GET /api/capabilities", a.serveCapabilities)
	mux.HandleFunc("POST /api/capabilities", a.serveCapabilities)
	mux.HandleFunc("POST /api/capability-chains", a.serveCapabilityChains)
	mux.HandleFunc("GET /api/capability-locations", a.serveCapabilityLocations)
	mux.HandleFunc("GET /api/vulnerabilities", a.serveVulnerabilities)
	mux.HandleFunc("POST /api/vulnerabilities", a.serveVulnerabilities)
	mux.HandleFunc("GET /api/review", func(w http.ResponseWriter, r *http.Request) {
		var lines map[string]moduleLines
		if r.URL.Query().Get("lines") == "1" {
			resume := pauseWriteDeadline(w)
			// The catalog is still usable if a working file has changed.
			// The separate counts endpoint can report the error and retry.
			lines, _ = a.countModuleLines(r.Context())
			resume()
		}
		a.respond(w, r, func(book *review.Notebook) (any, error) {
			index := a.index
			index.ModuleLines = lines
			index.Warning = display.Text(book.Warning())
			marks, err := a.checklist.load()
			if err != nil {
				index.ChecklistError = display.Text("Could not load review progress: " + err.Error())
			} else if len(marks) != 0 {
				index.Files = slices.Clone(index.Files)
				for id, c := range a.files {
					index.Files[id].Reviewed = !c.GeneratedManifest && marks[c.ComparisonID()]
				}
			}
			return index, nil
		})
	})
	mux.HandleFunc("GET /api/file", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		if err != nil || id < 0 || id >= len(a.files) {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("file not in this review")})
			return
		}
		a.respond(w, r, func(book *review.Notebook) (any, error) {
			return a.file(r.Context(), book, id, r.URL.Query().Get("notes") == "1")
		})
	})
	mux.HandleFunc("GET /api/notes", func(w http.ResponseWriter, r *http.Request) {
		resume := pauseWriteDeadline(w)
		result, err := a.withNotebook(r, func(book *review.Notebook) (any, error) {
			return a.listNotes(r.Context(), book, r.URL.Query().Get("summary") == "1")
		})
		resume()
		webJSON(w, result, err)
	})
	mux.HandleFunc("POST /api/notes", func(w http.ResponseWriter, r *http.Request) {
		var req webNoteChange
		if err := readWebJSON(w, r, 8<<20, &req); err != nil {
			webJSON(w, nil, err)
			return
		}
		if req.File == nil || *req.File < 0 || *req.File >= len(a.files) {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid file ID")})
			return
		}
		a.respond(w, r, func(book *review.Notebook) (any, error) { return a.changeNote(r.Context(), book, req) })
	})
}

func (a *webAPI) serveReviewed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		File     *int  `json:"file"`
		Files    []int `json:"files"`
		Reviewed *bool `json:"reviewed"`
	}
	if err := readWebJSON(w, r, 1<<20, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	if req.Reviewed == nil || (req.File == nil) == (req.Files == nil) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("provide file IDs and a reviewed state")})
		return
	}
	ids := req.Files
	if req.File != nil {
		ids = []int{*req.File}
	}
	for _, id := range ids {
		if id < 0 || id >= len(a.files) || a.files[id].GeneratedManifest {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("file is outside the review checklist")})
			return
		}
	}
	if req.File != nil {
		err := a.setReviewed(*req.File, *req.Reviewed)
		webJSON(w, map[string]bool{"reviewed": *req.Reviewed}, err)
		return
	}
	var result struct {
		Saved []int  `json:"saved"`
		Stale []int  `json:"stale,omitempty"`
		Error string `json:"error,omitempty"`
	}
	resume := pauseWriteDeadline(w)
	for _, id := range ids {
		if r.Context().Err() != nil {
			break
		}
		err := a.setReviewed(id, *req.Reviewed)
		switch {
		case err == nil:
			result.Saved = append(result.Saved, id)
		case errors.Is(err, review.ErrChanged):
			result.Stale = append(result.Stale, id)
		default:
			result.Error = display.Text(fmt.Sprintf("Could not save review progress for %s. %v", a.index.Files[id].Path, err))
		}
		if result.Error != "" {
			break
		}
	}
	resume()
	webJSON(w, result, nil)
}

func (a *webAPI) setReviewed(id int, reviewed bool) error {
	c := a.files[id]
	if err := a.review.Validate(c); err != nil {
		return err
	}
	return a.checklist.set(c.ComparisonID(), reviewed)
}

func readWebJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return webError{http.StatusUnsupportedMediaType, errors.New("expected application/json")}
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return webError{http.StatusRequestEntityTooLarge, err}
		}
		return webError{http.StatusBadRequest, err}
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return webError{http.StatusBadRequest, err}
	}
	return nil
}
