package webui

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/buildinfo"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// webFile is a single file entry in the web review index returned by GET /api/review.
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

// webIndex is the top-level review metadata and file catalog returned by GET /api/review.
type webIndex struct {
	Build                  buildinfo.Info              `json:"build"`
	ModuleComparisons      map[string]string           `json:"moduleComparisons,omitempty"`
	ModuleDependencies     map[string]moduleDependency `json:"moduleDependencies,omitempty"`
	AIProviders            []ai.Provider               `json:"aiProviders"`
	Capabilities           bool                        `json:"capabilities,omitempty"`
	CapabilitiesSkipped    bool                        `json:"capabilitiesSkipped,omitempty"`
	Vulnerabilities        bool                        `json:"vulnerabilities,omitempty"`
	VulnerabilitiesSkipped bool                        `json:"vulnerabilitiesSkipped,omitempty"`
	Project                string                      `json:"project"`
	Range                  string                      `json:"range,omitempty"`
	Base                   string                      `json:"base"`
	Target                 string                      `json:"target,omitempty"`
	MergeBase              bool                        `json:"mergeBase,omitempty"`
	BaseCommit             string                      `json:"baseCommit,omitempty"`
	TargetCommit           string                      `json:"targetCommit,omitempty"`
	BaseSource             string                      `json:"baseSource"`
	WorkingSource          string                      `json:"workingSource"`
	AnalysisTarget         string                      `json:"analysisTarget,omitempty"`
	HostTarget             string                      `json:"hostTarget,omitempty"`
	SupportedTargets       []string                    `json:"supportedTargets,omitempty"`
	Files                  []webFile                   `json:"files"`
	Warning                string                      `json:"warning"`
	ChecklistError         string                      `json:"checklistError,omitempty"`
}

// lineCountRun represents an in-flight per-module diff line count shared across waiters.
type lineCountRun struct {
	done   chan struct{}
	counts map[string]moduleLines
	err    error
}

// lineCounter caches per-module diff line totals and deduplicates concurrent
// counting across requests and target switches.
type lineCounter struct {
	mu     sync.Mutex // guards counts and run
	counts map[string]moduleLines
	run    *lineCountRun
}

// count returns cached per-module added and deleted line totals, deduplicating
// concurrent counts and retrying if a retiring target cancels a shared run.
func (c *lineCounter) count(ctx context.Context, tasks *taskScope, session *review.Session, files []review.Change) (map[string]moduleLines, error) {
	for {
		c.mu.Lock()
		if c.counts != nil {
			counts := c.counts
			c.mu.Unlock()
			return counts, nil
		}
		run := c.run
		if run == nil {
			run = &lineCountRun{done: make(chan struct{})}
			c.run = run
			tasks.goRun(func(workCtx context.Context) {
				var changed []review.Change
				for _, ch := range files {
					if !ch.GeneratedManifest && ch.Status != "=" {
						changed = append(changed, ch)
					}
				}
				lines, err := session.CountLines(workCtx, changed)
				if err != nil && workCtx.Err() != nil {
					err = workCtx.Err()
				}
				var counts map[string]moduleLines
				if err == nil {
					counts = make(map[string]moduleLines)
					for i, ch := range changed {
						name := display.Text(ch.Module)
						n := counts[name]
						n.Added += lines[i].Added
						n.Deleted += lines[i].Deleted
						counts[name] = n
					}
				}
				c.mu.Lock()
				run.counts, run.err = counts, err
				if err == nil {
					c.counts = counts
				}
				if c.run == run {
					c.run = nil
				}
				close(run.done)
				c.mu.Unlock()
			})
		}
		c.mu.Unlock()
		select {
		case <-run.done:
			// A retiring target's canceled taskScope can abort a shared count; retry if our scope is still active.
			if run.err != nil && errors.Is(run.err, context.Canceled) && ctx.Err() == nil && !tasks.stopping() {
				continue
			}
			return run.counts, run.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// staleTracker caches working-tree manifest staleness checks for a short TTL.
type staleTracker struct {
	mu    sync.Mutex // guards at and files
	at    time.Time
	files []string
	ttl   time.Duration // zero defaults to defaultStaleCacheTTL
	now   func() time.Time
}

// check returns sanitized names of working-tree manifests that changed since
// the review opened, reusing the cached result within the tracker TTL.
func (t *staleTracker) check(session *review.Session) []string {
	nowFn := t.now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := t.ttl
	if ttl == 0 {
		ttl = defaultStaleCacheTTL
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := nowFn()
	if !t.at.IsZero() && ttl > 0 {
		if elapsed := now.Sub(t.at); elapsed >= 0 && elapsed < ttl {
			return slices.Clone(t.files)
		}
	}
	raw := session.StaleManifests()
	var files []string
	if len(raw) > 0 {
		files = make([]string, len(raw))
		for i, name := range raw {
			files[i] = display.Text(name)
		}
	}
	t.at = now
	t.files = files
	return slices.Clone(files)
}

// sharedReview owns the pinned comparison and target-independent state.
// Requests for a retiring target can still be using these caches and locks.
type sharedReview struct {
	refs         atomic.Int32
	notesMu      sync.Mutex // serialize notebook updates from this server
	review       *review.Session
	module       string // module selected with -module, empty for the full review
	files        []review.Change
	checklist    reviewChecklist
	lines        lineCounter
	stale        staleTracker
	userCacheDir string                     // OS cache directory; empty disables persistence
	govulnDB     string                     // optional GOVULNDB database URL or path
	modules      map[string]map[string]bool // working Go packages by sidebar module
	jobs         aiJobs
	coverage     moduleCoverage
	activeRuns   *activeRuns
	aiClient     *ai.Client
	transport    http.RoundTripper
	log          *slog.Logger
	aiFileRun    func(context.Context, string, ai.Options, review.Change, review.View, []string) ([]review.Note, string, error)
	aiBatchRun   func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error)
}

// webAPI serves the JSON API for a single analysis target of a review comparison.
// Each target has its own scanner lifetime and request gates.
type webAPI struct {
	shared                      *sharedReview
	target                      review.Target
	supportedTargets            []review.Target
	index                       webIndex
	workingImports, baseImports webScanner[map[string]review.ImportPath]
	capslock                    webScanner[analysis.CapabilityScan]
	govulncheck                 webScanner[analysis.VulnReport]
	scan                        chan struct{} // independent of file and note requests
	tasks                       taskScope     // project scans and background AI jobs
	aiBusy                      chan struct{}
	reloading                   atomic.Bool
}

// apiConfig supplies the project metadata, scanner options, and dependencies
// used to construct a webAPI.
type apiConfig struct {
	project          string
	base             string
	module           string
	skipCapslock     bool
	skipGovulncheck  bool
	govulnDB         string
	target           review.Target
	supportedTargets []review.Target
	configDir        string
	cacheDir         string
	aiClient         *ai.Client
	transport        http.RoundTripper
	logger           *slog.Logger
	activeRuns       *activeRuns
}

// loggerOrDiscard returns l if non-nil, or a logger backed by slog.DiscardHandler.
func loggerOrDiscard(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.New(slog.DiscardHandler)
}

// log returns the shared structured logger, falling back to a discarding logger.
func (a *webAPI) log() *slog.Logger {
	if a.shared != nil && a.shared.log != nil {
		return a.shared.log
	}
	return slog.New(slog.DiscardHandler)
}

// aiClient returns the configured AI provider client, falling back to a zero-value client.
func (a *webAPI) aiClient() *ai.Client {
	if a.shared != nil && a.shared.aiClient != nil {
		return a.shared.aiClient
	}
	return &ai.Client{}
}

// runStore returns the store combining persisted checklist state and live AI run tracking.
func (a *webAPI) runStore() runStore {
	if a.shared == nil {
		return runStore{}
	}
	return runStore{checklist: a.shared.checklist, live: a.shared.activeRuns}
}

// sourceLabel formats a review source input kind for display in the web UI.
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

// openWebAPI initializes a webAPI and its sharedReview from an opened review.Session,
// building the file catalog, module package map, and scanner handles.
func openWebAPI(ctx context.Context, r *review.Session, cfg apiConfig) *webAPI {
	target := cfg.target.Normalize()
	comp := r.Comparison()
	baseLabel := cmp.Or(comp.Base, cfg.base, "HEAD")
	baseInput, workingInput := r.SourceInputs()
	workingFiles := "Local files"
	if comp.Target != "" {
		workingFiles = "Checked-in files"
	}
	supportedLabels := make([]string, 0, len(cfg.supportedTargets))
	for _, t := range cfg.supportedTargets {
		supportedLabels = append(supportedLabels, t.String())
	}
	client := cfg.aiClient
	if client == nil {
		client = &ai.Client{}
	}
	active := cfg.activeRuns
	if active == nil {
		active = &activeRuns{}
	}
	logger := loggerOrDiscard(cfg.logger)
	shared := &sharedReview{
		review:       r,
		module:       cfg.module,
		checklist:    reviewChecklist{userDir: cfg.configDir, repo: cmp.Or(r.RepoRoot(), r.Dir), project: r.Dir},
		userCacheDir: cfg.cacheDir,
		govulnDB:     cfg.govulnDB,
		modules:      make(map[string]map[string]bool),
		jobs:         aiJobs{log: logger},
		activeRuns:   active,
		aiClient:     client,
		transport:    cfg.transport,
		log:          logger,
		aiFileRun:    client.ReviewFile,
		aiBatchRun:   client.ReviewBatch,
	}
	shared.refs.Store(1)
	a := &webAPI{shared: shared, target: target, supportedTargets: slices.Clone(cfg.supportedTargets), index: webIndex{
		Build:   buildinfo.Read(),
		Project: display.Text(cfg.project), Range: display.Text(comp.Range),
		Base: display.Text(baseLabel), Target: display.Text(comp.Target),
		MergeBase: comp.MergeBase, BaseCommit: comp.BaseCommit, TargetCommit: comp.TargetCommit,
		Files:      []webFile{},
		BaseSource: sourceLabel(baseInput, "Checked-in files"), WorkingSource: sourceLabel(workingInput, workingFiles),
		AnalysisTarget:         target.String(),
		HostTarget:             review.HostTarget().String(),
		SupportedTargets:       supportedLabels,
		CapabilitiesSkipped:    cfg.skipCapslock,
		VulnerabilitiesSkipped: cfg.skipGovulncheck,
	}}
	tools := r.SearchPath()
	if !cfg.skipCapslock {
		a.capslock = detectScanner[analysis.CapabilityScan](tools, "capslock")
		a.index.Capabilities = a.capslock.binary != ""
	}
	if !cfg.skipGovulncheck {
		a.govulncheck = detectScanner[analysis.VulnReport](tools, "govulncheck")
		a.index.Vulnerabilities = a.govulncheck.binary != ""
	}
	a.index.ModuleComparisons = make(map[string]string)
	a.index.ModuleDependencies = moduleDependencies(ctx, r, cfg.module)
	a.initQueues()
	a.index.AIProviders = client.Providers(r.RepoRoot())
	sourcePackages := make(map[string]bool)
	// The sidebar and notebook use positions in the same filtered file list.
	for _, c := range r.Inventory {
		pkg := a.capabilityPackage(c)
		if pkg != "" {
			sourcePackages[pkg] = true
		}
		if cfg.module != "" && c.Module != cfg.module {
			continue
		}
		name := display.Text(c.Module)
		if !c.GeneratedManifest && a.index.ModuleComparisons[name] == "" {
			if link := insightsCompare(c); link != "" {
				a.index.ModuleComparisons[name] = link
			}
		}
		a.index.Files = append(a.index.Files, webFile{
			ID: len(shared.files), Path: display.Text(review.VendorRelative(c.Path)), Module: name,
			Status: c.Status, OldVersion: display.Text(c.OldVersion), NewVersion: display.Text(c.NewVersion), DocURL: analysis.FileDocURL(c),
			GeneratedManifest: c.GeneratedManifest,
		})
		shared.files = append(shared.files, c)
		if shared.modules[name] == nil {
			shared.modules[name] = make(map[string]bool)
		}
		if pkg != "" {
			shared.modules[name][pkg] = true
		}
	}
	// An entry without any Go files has no sidebar row of its own. Show
	// its scan result under the module that declared it in modules.txt.
	if a.index.Capabilities {
		for owner, pkg := range analysis.VendorPackages(r.VendorManifest) {
			members := shared.modules[display.Text(owner)]
			if members == nil && cfg.module == "" {
				members = shared.modules["vendor"] // the manifest itself
			}
			if members != nil && !sourcePackages[pkg] {
				members[pkg] = true
			}
		}
	}
	return a
}

// cloneForTarget returns a new webAPI for another analysis target sharing the
// pinned comparison, keeping the comparison alive until the last scanner or request drains.
func (a *webAPI) cloneForTarget(target review.Target) *webAPI {
	a.shared.refs.Add(1)
	next := &webAPI{
		shared:           a.shared,
		target:           target.Normalize(),
		supportedTargets: a.supportedTargets,
		index:            a.index,
	}
	next.index.AnalysisTarget = next.target.String()
	next.capslock.binary = a.capslock.binary
	next.govulncheck.binary = a.govulncheck.binary
	next.initQueues()
	return next
}

// initQueues initializes the per-target concurrency channels for scanners,
// import lookups, and AI runs.
func (a *webAPI) initQueues() {
	a.scan = make(chan struct{}, 1)
	a.aiBusy = make(chan struct{}, 1)
	a.capslock.queue = make(chan struct{}, 1)
	a.govulncheck.queue = make(chan struct{}, 1)
	a.workingImports.binary, a.baseImports.binary = "go list", "go list"
	a.workingImports.queue = make(chan struct{}, 1)
	a.baseImports.queue = a.workingImports.queue
}

// webRow is a single rendered line of a unified diff returned in webView.
type webRow struct {
	Old  int    `json:"old"`
	New  int    `json:"new"`
	Text string `json:"text"`
}

// webAnnotation holds the display fields common to current and historical
// review notes in JSON responses.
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

// webNote is a review note attached to the current comparison view, including
// its stable ID, optimistic-locking version, and raw editor text.
type webNote struct {
	webAnnotation
	CreatedAt  time.Time `json:"createdAt,omitzero"`
	PatchID    string    `json:"patchID,omitempty"`
	ID         string    `json:"id"`
	Version    string    `json:"version"`
	File       int       `json:"file"`
	RawComment string    `json:"rawComment"` // only used to populate the editor
}

// webOtherDiffNote is a saved review note from another diff or revision shown
// in the notes drawer.
type webOtherDiffNote struct {
	ID        string    `json:"id,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
	webAnnotation
	Path string `json:"path"`
}

// displayAnnotation converts a review.Note into a sanitized webAnnotation for JSON output.
func displayAnnotation(n review.Note) webAnnotation {
	return webAnnotation{
		Assessment: review.Assessment{RedFlag: n.RedFlag, Evidence: display.Multiline(n.Evidence), Check: display.Multiline(n.Check)},
		RunID:      n.RunID, SourceID: n.Source, Tool: n.Tool, Model: n.Model, Edited: n.Edited, Resolved: n.Resolved,
		Old: n.Old, Start: n.Start, End: n.End, OtherStart: n.OtherStart, OtherEnd: n.OtherEnd,
		Comment: display.Multiline(n.Comment),
	}
}

// noteID returns the SHA-256 hex identifier derived from a note's filename.
func noteID(n review.Note) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(n.Filename())))
}

// noteVersion returns a SHA-256 hex version token for optimistic concurrency
// checks on note edits and deletes.
func noteVersion(n review.Note) string {
	// A deleted and recreated tool finding can have the same filename and text.
	version := n.CreatedAt.UTC().Format(time.RFC3339Nano) + "\x00" + n.DisplayString()
	return fmt.Sprintf("%x", sha256.Sum256([]byte(version)))
}

// currentWebNote looks up the matching note in book for file c and view v by ID and version.
func currentWebNote(book *review.Notebook, c review.Change, v review.View, id, version string) (review.Note, bool) {
	for _, n := range book.MatchingView(c, v) {
		if noteID(n) == id && noteVersion(n) == version {
			return n, true
		}
	}
	return review.Note{}, false
}

// displayWebNote wraps a review.Note as a webNote bound to sidebar file index file.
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

// webNotes converts a slice of review notes for file index file into webNote payloads.
func webNotes(file int, notes []review.Note) []webNote {
	out := make([]webNote, 0, len(notes))
	for _, n := range notes {
		out = append(out, displayWebNote(file, n))
	}
	return out
}

// webView is the file diff, full source, notes, and optional capability report
// returned by GET /api/file.
type webView struct {
	CapabilityReport  *analysis.FileCapabilities `json:"capabilityReport,omitempty"`
	CapabilityPackage string                     `json:"capabilityPackage,omitempty"`
	CompareURL        string                     `json:"compareURL,omitempty"`
	PatchID           string                     `json:"patchID"`
	SourceID          string                     `json:"sourceID,omitempty"`
	Binary            bool                       `json:"binary"`
	Rows              []webRow                   `json:"rows"`
	Source            []string                   `json:"source"`
	Notes             []webNote                  `json:"notes"`
	Warning           string                     `json:"warning"`
}

// insightsCompare returns a deps.dev comparison URL when c changes versions
// within the same Go module, or "" otherwise.
func insightsCompare(c review.Change) string {
	oldModule, oldVersion := analysis.ModuleRelease(c.Module, c.OldVersion)
	newModule, newVersion := analysis.ModuleRelease(c.Module, c.NewVersion)
	if oldModule == "" || oldModule != newModule || oldVersion == newVersion {
		return ""
	}
	return "https://deps.dev/go/" + url.PathEscape(oldModule) + "/" + url.PathEscape(oldVersion) + "/compare?v2=" + url.QueryEscape(newVersion)
}

// file builds the webView payload for file index id, returning only notes and
// metadata when notesOnly is true.
func (a *webAPI) file(ctx context.Context, book *review.Notebook, noteWarning string, id int, notesOnly bool) (any, error) {
	c := a.shared.files[id]
	v, err := a.shared.review.CachedFile(ctx, c)
	if err != nil {
		return nil, err
	}
	warning := book.Warning()
	if noteWarning != "" {
		warning = noteWarning
	}
	out := webView{
		PatchID: v.PatchID, SourceID: v.SourceID, Binary: v.Binary, Warning: display.Text(warning),
		Rows: []webRow{}, Source: []string{}, Notes: webNotes(id, book.MatchingView(c, v)),
	}
	if notesOnly {
		return out, nil
	}
	out.CompareURL = insightsCompare(c)
	pkg := a.capabilityPackage(c)
	out.CapabilityPackage = display.Text(pkg)
	if pkg != "" {
		if reports, ready := a.capslock.cachedReport(); ready {
			report := reports.Latest("working").ForFile(pkg, a.index.Files[id].Path)
			report.MarkCalls(v.Source)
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

// listNotes collects current-comparison notes, red-flag counts, vulnerability
// counts, and optionally line excerpts and other-diff notes for GET /api/notes.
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
		count, open := 0, 0
		err := book.VisitCurrent(ctx, a.shared.review, a.shared.files, func(c review.Change, n review.Note) {
			count++
			if !n.Resolved {
				open++
			}
			countFlag(c, n)
		})
		result["count"] = count
		result["open"] = open
		return result, err
	}
	excerpts := make(map[int]*noteExcerpt)
	list, err := book.ListWithViews(ctx, a.shared.review, a.shared.files, a.shared.module, func(v review.View, indices []review.NoteIndex) {
		noteExcerpts(ctx, excerpts, v, book, indices)
	})
	if err != nil {
		return nil, err
	}
	open := 0
	notes := make([]listedNote, 0, len(list.Current))
	for _, item := range list.Current {
		n := book.Notes[item.Note]
		if !n.Resolved {
			open++
		}
		countFlag(a.shared.files[item.File], n)
		notes = append(notes, listedNote{webNote: displayWebNote(item.File, n), Excerpt: excerpts[item.Note]})
	}
	result["count"] = len(list.Current)
	result["open"] = open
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
		warning = strings.TrimSpace(warning + fmt.Sprintf(" Skipped changed files: %d. Reload the review to refresh.", list.ChangedFiles))
	}
	result["notes"], result["warning"] = notes, warning
	return result, nil
}

// webNoteChange is the JSON request body accepted by POST /api/notes to add,
// edit, delete, resolve, or reopen a note.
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

// webError pairs an HTTP status code with an error for responses written by webJSON.
type webError struct {
	status int
	err    error
}

// Error returns the underlying error message.
func (e webError) Error() string { return e.err.Error() }

// conflictError reports a domain-level state conflict from non-HTTP helpers,
// mapped to HTTP 409 Conflict at the webJSON boundary.
type conflictError struct{ err error }

// Error returns the underlying conflict message.
func (e conflictError) Error() string { return e.err.Error() }

// Unwrap returns the wrapped error.
func (e conflictError) Unwrap() error { return e.err }

// changeNote validates and applies a webNoteChange mutation against book for the target file.
func (a *webAPI) changeNote(ctx context.Context, book *review.Notebook, req webNoteChange) (any, error) {
	id := *req.File
	c := a.shared.files[id]
	if (req.PatchID == "") == (req.SourceID == "") {
		return nil, webError{http.StatusBadRequest, errors.New("provide exactly one of patchID or sourceID")}
	}
	if req.PatchID != "" && c.Status == "=" {
		return nil, webError{http.StatusBadRequest, errors.New("open Full file to annotate an unchanged file")}
	}
	v, err := a.shared.review.CachedFile(ctx, c)
	if err != nil {
		return nil, err
	}
	if req.PatchID != "" && req.PatchID != v.PatchID {
		return nil, webError{http.StatusConflict, errors.New("this diff has changed; reload the review")}
	}
	if req.SourceID != "" && req.SourceID != v.SourceID {
		return nil, webError{http.StatusConflict, errors.New("this file has changed; reload the review")}
	}
	var input review.NoteInput
	if req.Action == "add" || req.Action == "edit" {
		input, err = review.ParseNoteInput(c, req.Range, req.Comment)
		if err != nil {
			return nil, err
		}
		input.FullFile = req.SourceID != ""
	}
	switch req.Action {
	case "add":
		err = book.Add(c, v, input)
	case "edit", "delete", "resolve", "reopen":
		original, ok := currentWebNote(book, c, v, req.ID, req.Version)
		if !ok || original.Source != req.SourceID || original.Patch != req.PatchID {
			return nil, webError{http.StatusConflict, errors.New("the note changed or was removed; refresh before trying again")}
		}
		switch req.Action {
		case "edit":
			err = book.Edit(original, c, v, input)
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

// webJSON writes value as UTF-8 JSON, or maps err to an HTTP error status and
// JSON error payload.
func webJSON(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, review.ErrChanged):
			status = http.StatusConflict
		default:
			if problem, ok := errors.AsType[webError](err); ok {
				status = problem.status
			} else if _, ok := errors.AsType[conflictError](err); ok {
				status = http.StatusConflict
			} else if _, ok := errors.AsType[review.NoteConflictError](err); ok {
				status = http.StatusConflict
			} else if _, ok := errors.AsType[review.InvalidNoteError](err); ok {
				status = http.StatusUnprocessableEntity
			} else if _, ok := errors.AsType[ai.InputError](err); ok {
				status = http.StatusUnprocessableEntity
			}
		}
		w.WriteHeader(status)
		value = map[string]string{"error": display.Text(err.Error())}
	}
	_ = json.NewEncoder(w).Encode(value)
}

// respond runs fn with a freshly opened notebook and writes the JSON response.
func (a *webAPI) respond(w http.ResponseWriter, r *http.Request, fn func(*review.Notebook) (any, error)) {
	value, err := a.withNotebook(r, fn)
	webJSON(w, value, err)
}

// openNotebook opens the review notebook stored for the current project.
func (a *webAPI) openNotebook(ctx context.Context) (*review.Notebook, error) {
	return review.OpenNotebook(ctx, a.shared.checklist.userDir, a.shared.checklist.repo, a.shared.checklist.project)
}

// withNotebook opens a fresh notebook for r, serializing POST requests with notesMu.
func (a *webAPI) withNotebook(r *http.Request, fn func(*review.Notebook) (any, error)) (any, error) {
	// Each request sees changes from other tabs and processes. Note files
	// are published by rename, so readers can open them during an update.
	if r.Method == http.MethodPost {
		a.shared.notesMu.Lock()
		defer a.shared.notesMu.Unlock()
	}
	book, err := a.openNotebook(r.Context())
	if err != nil {
		return nil, err
	}
	return fn(book)
}

// moduleLines holds the total added and deleted diff lines for a single module.
type moduleLines struct {
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
}

// serveModuleLines handles GET /api/module-lines, returning per-module diff line totals.
func (a *webAPI) serveModuleLines(w http.ResponseWriter, r *http.Request) {
	resume := pauseWriteDeadline(w)
	counts, err := a.countModuleLines(r.Context())
	resume()
	webJSON(w, counts, err)
}

// countModuleLines computes or returns cached per-module diff line totals.
func (a *webAPI) countModuleLines(ctx context.Context) (map[string]moduleLines, error) {
	return a.shared.lines.count(ctx, &a.tasks, a.shared.review, a.shared.files)
}

// defaultStaleCacheTTL is the default duration for caching working-tree
// manifest staleness checks.
const defaultStaleCacheTTL = 2 * time.Second

// webStale is the JSON payload returned by GET /api/stale listing modified manifest files.
type webStale struct {
	Files []string `json:"files,omitempty"`
}

// staleManifests returns working-tree manifest files that changed since the
// review comparison was opened.
func (a *webAPI) staleManifests() []string {
	return a.shared.stale.check(a.shared.review)
}

// serveStale handles GET /api/stale, reporting working-tree manifests that have become stale.
func (a *webAPI) serveStale(w http.ResponseWriter, r *http.Request) {
	webJSON(w, webStale{Files: a.staleManifests()}, nil)
}

// routes registers all review API endpoints for this webAPI on mux.
func (a *webAPI) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/stale", a.serveStale)
	mux.HandleFunc("POST /api/reviewed", a.serveReviewed)
	mux.HandleFunc("POST /api/updates", a.serveUpdates)
	mux.HandleFunc("GET /api/ai-message", a.serveRunMessage)
	mux.HandleFunc("GET /api/ai-runs", a.serveRuns)
	mux.HandleFunc("GET /api/ai-job", a.serveAIJob)
	mux.HandleFunc("POST /api/ai-job/cancel", a.serveAIJob)
	mux.HandleFunc("POST /api/ai-job/continue", a.serveContinueRun)
	mux.HandleFunc("GET /api/ai-models", func(w http.ResponseWriter, r *http.Request) {
		provider, ok := a.aiProvider(ai.CanonicalProvider(r.URL.Query().Get("provider")))
		if !ok {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose an available AI provider")})
			return
		}
		models, err := a.aiClient().Models(r.Context(), a.shared.review.RepoRoot(), provider.ID)
		webJSON(w, models, err)
	})
	mux.HandleFunc("GET /api/summary", a.serveSummary)
	mux.HandleFunc("GET /api/module-lines", a.serveModuleLines)
	mux.HandleFunc("POST /api/module-why", a.serveModuleWhy)
	mux.HandleFunc("POST /api/ai-review", a.serveAIReview)
	mux.HandleFunc("GET /api/capabilities", a.serveCapabilities)
	mux.HandleFunc("POST /api/capabilities", a.serveCapabilities)
	mux.HandleFunc("POST /api/capability-chains", a.serveCapabilityChains)
	mux.HandleFunc("GET /api/capability-locations", a.serveCapabilityLocations)
	mux.HandleFunc("GET /api/vulnerabilities", a.serveVulnerabilities)
	mux.HandleFunc("POST /api/vulnerabilities", a.serveVulnerabilities)
	mux.HandleFunc("GET /api/review", func(w http.ResponseWriter, r *http.Request) {
		index := a.index
		if book, err := a.openNotebook(r.Context()); err == nil {
			index.Warning = display.Text(book.Warning())
		} else {
			if r.Context().Err() != nil {
				webJSON(w, nil, err)
				return
			}
			index.Warning = display.Text("Could not load review notes: " + err.Error())
		}
		marks, err := a.shared.checklist.load()
		if err != nil {
			index.ChecklistError = display.Text("Could not load review progress: " + err.Error())
		} else if len(marks) != 0 {
			index.Files = slices.Clone(index.Files)
			for id, c := range a.shared.files {
				index.Files[id].Reviewed = !c.GeneratedManifest && marks[c.ComparisonID()]
			}
		}
		webJSON(w, index, nil)
	})
	mux.HandleFunc("GET /api/file", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		if err != nil || id < 0 || id >= len(a.shared.files) {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("file not in this review")})
			return
		}
		if r.URL.Query().Get("notes") == "1" {
			a.respond(w, r, func(book *review.Notebook) (any, error) {
				return a.file(r.Context(), book, "", id, true)
			})
			return
		}
		book, err := a.openNotebook(r.Context())
		var noteWarning string
		if err != nil {
			if r.Context().Err() != nil {
				webJSON(w, nil, err)
				return
			}
			book = &review.Notebook{}
			noteWarning = "Could not load review notes: " + err.Error()
		}
		value, err := a.file(r.Context(), book, noteWarning, id, false)
		webJSON(w, value, err)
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
		if req.File == nil || *req.File < 0 || *req.File >= len(a.shared.files) {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid file ID")})
			return
		}
		a.respond(w, r, func(book *review.Notebook) (any, error) { return a.changeNote(r.Context(), book, req) })
	})
}

// serveReviewed handles POST /api/reviewed, updating reviewed checklist state
// for one file or a batch of files.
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
		if id < 0 || id >= len(a.shared.files) || a.shared.files[id].GeneratedManifest {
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

// setReviewed validates that file index id has not changed on disk and persists
// its reviewed flag.
func (a *webAPI) setReviewed(id int, reviewed bool) error {
	c := a.shared.files[id]
	if err := a.shared.review.Validate(c); err != nil {
		return err
	}
	return a.shared.checklist.set(c.ComparisonID(), reviewed)
}

// readWebJSON verifies an application/json Content-Type, reads up to limit
// bytes from r.Body, and unmarshals into dst.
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
