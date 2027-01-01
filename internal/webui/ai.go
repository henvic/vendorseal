package webui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// runActivity binds an AI review run ID to the session's live job tracker.
type runActivity struct {
	id   string
	jobs *aiJobs
}

// withRunActivity returns a context that records provider conversation messages
// and activity updates for run id in jobs.
func withRunActivity(ctx context.Context, id string, jobs *aiJobs) context.Context {
	ctx = ai.WithConversation(ctx, func(role string, body []byte) {
		jobs.saveMessage(id, role, body)
	})
	return ai.WithActivity(ctx, func(message string) {
		jobs.mu.Lock()
		defer jobs.mu.Unlock()
		if jobs.latest.ID == id && !jobs.latest.Done {
			jobs.event(message)
			jobs.checkpoint(false)
		}
	})
}

// saveAgentNotes stamps notes with run.id, adds them to book for view v, and
// records newly added notes in the active job's event log and checkpoint.
// Matching an earlier finding preserves its original run even if a human has
// since edited or resolved it.
func saveAgentNotes(run runActivity, book *review.Notebook, c review.Change, v review.View, notes []review.Note) (int, error) {
	for i := range notes {
		notes[i].RunID = run.id
	}
	start := len(book.Notes)
	added, err := book.AddToolNotesForView(c, v, notes)
	if added > 0 && run.jobs != nil {
		j := run.jobs
		j.mu.Lock()
		defer j.mu.Unlock()
		name := display.Text(c.Module)
		module := j.modules[name]
		module.Added += added
		j.modules[name] = module
		j.latest.Added += added
		for _, n := range book.Notes[start:] {
			j.events = append(j.events, runEvent{
				At: time.Now().UTC(), Note: noteID(n),
				Path: display.Text(review.VendorRelative(c.Path)), Location: n.Location(),
			})
		}
		j.checkpoint(true)
	}
	return added, err
}

// webAIRequest is the JSON request payload for starting a single-file or scoped
// AI review.
type webAIRequest struct {
	SkipAnalyzed            bool     `json:"skipAnalyzed,omitempty"`
	Scope                   string   `json:"scope"`
	Module                  string   `json:"module"`
	Modules                 []string `json:"modules,omitempty"`
	IncludeUnchangedModules bool     `json:"includeUnchangedModules,omitempty"`
	Capabilities            bool     `json:"capabilities"`
	Model                   string   `json:"model"`
	File                    *int     `json:"file"`
	PatchID                 string   `json:"patchID"`
	Provider                string   `json:"provider"`
}

// webAIResult is the JSON response payload returned when a single-file AI
// review finishes.
type webAIResult struct {
	Findings int       `json:"findings"`
	Added    int       `json:"added"`
	Model    string    `json:"model,omitempty"`
	Notes    []webNote `json:"notes"`
}

// aiProvider returns the available AI provider with the given ID.
func (a *webAPI) aiProvider(id string) (ai.Provider, bool) {
	for _, p := range a.index.AIProviders {
		if p.ID == id && p.Unavailable == "" {
			return p, true
		}
	}
	return ai.Provider{}, false
}

// serveAIReview handles POST /api/ai-review, validating the target and provider
// options before claiming the AI worker slot and starting the job.
func (a *webAPI) serveAIReview(w http.ResponseWriter, r *http.Request) {
	var req webAIRequest
	if err := readWebJSON(w, r, 1<<20, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	var ids []int
	if req.Scope == "" {
		if req.SkipAnalyzed || req.Module != "" || len(req.Modules) > 0 || req.IncludeUnchangedModules || req.File == nil || *req.File < 0 || *req.File >= len(a.shared.files) {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid file review")})
			return
		}
	} else {
		var err error
		ids, err = a.scopeFiles(req)
		if err != nil {
			webJSON(w, nil, err)
			return
		}
	}
	provider, ok := a.aiProvider(req.Provider)
	if !ok {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose an available AI provider")})
		return
	}
	if provider.RequiresModel && req.Model == "" {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose a model before starting the review")})
		return
	}
	opts := ai.Options{Provider: req.Provider, Model: req.Model}
	if err := opts.Validate(); err != nil {
		webJSON(w, nil, webError{http.StatusBadRequest, err})
		return
	}
	select {
	case a.aiBusy <- struct{}{}:
	default:
		msg := "an AI review is already running"
		if a.reloading.Load() {
			msg = "a review reload is in progress"
		}
		webJSON(w, nil, webError{http.StatusConflict, errors.New(msg)})
		return
	}
	// Check coverage after claiming the worker. Another run may have
	// completed since the selection was displayed or previewed.
	if req.SkipAnalyzed {
		var err error
		ids, err = a.skipAnalyzed(r.Context(), ids)
		if err != nil {
			<-a.aiBusy
			webJSON(w, nil, err)
			return
		}
	}
	a.serveReviewJob(w, r, req, ids, provider.Auth)
}

// runAIFile runs an AI review for a single file, verifies that its diff did not
// change during execution, saves new findings to the notebook, and returns the
// resulting notes for the file view.
func (a *webAPI) runAIFile(ctx context.Context, req webAIRequest, opts ai.Options, run runActivity) (webAIResult, error) {
	id := *req.File
	c := a.shared.files[id]
	v, err := a.shared.review.CachedFile(ctx, c)
	if err == nil && (req.PatchID == "" || req.PatchID != v.PatchID) {
		err = conflictError{errors.New("this diff has changed; reload the review")}
	}
	if err != nil {
		return webAIResult{}, err
	}

	var caps []string
	if req.Capabilities {
		if reports, ready := a.cachedCapabilities(); ready {
			if report, ok := reports.Packages[a.capabilityPackage(c)]; ok {
				caps = report.NamesForAI(c, v.Patch)
			}
		}
	}

	findings, used, err := a.shared.aiFileRun(ctx, a.shared.review.RepoRoot(), opts, c, v, caps)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%s review timed out after %s", req.Provider, ai.Timeout)
		}
		return webAIResult{}, err
	}
	if used != "" && !review.ValidModel(used) {
		used = ""
	}
	a.shared.notesMu.Lock()
	defer a.shared.notesMu.Unlock()
	book, err := a.openNotebook(ctx)
	if err != nil {
		return webAIResult{}, err
	}
	// File revalidates the live working tree before returning its cached
	// diff. Reload the notebook under the same lock as ordinary edits.
	current, err := a.shared.review.CachedFile(ctx, c)
	if err != nil {
		return webAIResult{}, err
	}
	if current.PatchID != req.PatchID {
		return webAIResult{}, conflictError{errors.New("the diff changed during AI review")}
	}
	if err := ctx.Err(); err != nil {
		return webAIResult{}, err
	}
	added, err := saveAgentNotes(run, book, c, current, findings)
	if err != nil {
		if added > 0 {
			err = fmt.Errorf("saved %d AI note(s) before the write failed: %w", added, err)
		}
		return webAIResult{Added: added, Findings: len(findings), Model: used}, err
	}
	return webAIResult{Findings: len(findings), Added: added, Model: used, Notes: webNotes(id, book.MatchingView(c, current))}, nil
}

// webAISkip describes a file skipped during a scoped AI review and the reason
// it was excluded.
type webAISkip struct {
	key    string
	module string
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// webAIProgress tracks cumulative file, batch, skip, and finding counters for
// an AI review job.
type webAIProgress struct {
	finished []string
	Total    int        `json:"total"`
	Reviewed int        `json:"reviewed"`
	Skipped  int        `json:"skipped"`
	Findings int        `json:"findings"`
	Added    int        `json:"added"`
	Batches  int        `json:"batches"`
	Module   string     `json:"module,omitempty"`
	Model    string     `json:"model,omitempty"`
	Skip     *webAISkip `json:"skip,omitempty"`
	Done     bool       `json:"done,omitempty"`
	Error    string     `json:"error,omitempty"`
}

// scopeFiles validates a scoped AI review request and returns the matching file
// IDs grouped stably by module, excluding generated manifests.
func (a *webAPI) scopeFiles(req webAIRequest) ([]int, error) {
	if req.File != nil || req.PatchID != "" {
		return nil, webError{http.StatusBadRequest, errors.New("choose a file or a module scope")}
	}
	invalid := webError{http.StatusBadRequest, errors.New("invalid AI review scope or module")}
	selected := req.Modules
	switch req.Scope {
	case "all":
		if req.Module != "" || len(selected) != 0 || req.IncludeUnchangedModules {
			return nil, invalid
		}
	case "module":
		if req.Module == "" || len(selected) != 0 {
			return nil, invalid
		}
		selected = []string{req.Module}
	case "modules":
		if req.Module != "" || len(selected) == 0 {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	include := make(map[string]bool, len(selected))
	for _, name := range selected {
		if _, known := a.shared.modules[name]; !known || name == "" {
			return nil, invalid
		}
		include[name] = true
	}
	// Only modules without changed files in the inventory use full source.
	// Changed modules keep their usual diff scope in a mixed selection.
	var hasChanges map[string]bool
	if req.IncludeUnchangedModules {
		hasChanges = make(map[string]bool)
		for _, f := range a.index.Files {
			if !f.GeneratedManifest && f.Status != "=" {
				hasChanges[f.Module] = true
			}
		}
	}
	var ids []int
	for _, f := range a.index.Files {
		if f.GeneratedManifest || (req.Scope != "all" && !include[f.Module]) {
			continue
		}
		if f.Status != "=" || (req.IncludeUnchangedModules && !hasChanges[f.Module]) {
			ids = append(ids, f.ID)
		}
	}
	// A nested module may sit between two paths of its parent in the file
	// inventory. Keep each module together, preserving its file order.
	slices.SortStableFunc(ids, func(i, j int) int {
		return cmp.Compare(a.index.Files[i].Module, a.index.Files[j].Module)
	})
	return ids, nil
}

// skipAnalyzed removes files whose modules already have complete AI coverage
// and returns a conflict error if no files remain.
func (a *webAPI) skipAnalyzed(ctx context.Context, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return ids, nil
	}
	covered, err := a.analyzedModules(ctx)
	if err != nil {
		return nil, err
	}
	ids = slices.DeleteFunc(ids, func(id int) bool { return covered[a.index.Files[id].Module] })
	if len(ids) == 0 {
		return nil, conflictError{errors.New("no modules left to review; include previously analyzed modules to review them again")}
	}
	return ids, nil
}

// runAIScope executes a scoped AI review module by module, streaming batched
// progress updates and a final completion snapshot to emit.
func (a *webAPI) runAIScope(ctx context.Context, req webAIRequest, ids []int, run runActivity, emit func(webAIProgress)) {
	jobs := run.jobs
	jobs.mu.Lock()
	progress := jobs.latest.webAIProgress
	jobs.mu.Unlock()
	send := func() { emit(progress); progress.finished = nil }
	send()
	var reports analysis.CapabilityScan
	if req.Capabilities {
		reports, _ = a.cachedCapabilities()
	}
	reviewModule := func(moduleCtx context.Context, files []int) error {
		return a.walkAIBatches(moduleCtx, req.Provider, files, reports.Packages, func(batch ai.Batch) error {
			progress.Batches++
			progress.Module = a.index.Files[batch.File(0).ID].Module
			progress.Model = req.Model
			send()
			before := progress.Reviewed
			err := a.reviewBatch(moduleCtx, ai.Options{Provider: req.Provider, Model: req.Model}, batch, &progress, run)
			for i := 0; i < progress.Reviewed-before; i++ {
				progress.finished = append(progress.finished, batch.File(i).Change.ComparisonID())
			}
			send()
			return err
		}, func(skip webAISkip) {
			progress.Skipped++
			progress.Module = ""
			progress.Model = ""
			progress.finished = []string{skip.key}
			progress.Skip = &skip
			send()
			progress.Skip = nil
		})
	}
	var err error
	for len(ids) > 0 && ctx.Err() == nil {
		module := a.index.Files[ids[0]].Module
		end := 1
		for end < len(ids) && a.index.Files[ids[end]].Module == module {
			end++
		}
		files := ids[:end]
		ids = ids[end:]
		err = jobs.reviewModule(ctx, module, func(child context.Context) error { return reviewModule(child, files) })
		if err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		progress.Error = display.Text(err.Error())
	}
	progress.Done = true
	send()
}

// walkAIBatches loads diffs and optional capability hints for ids, groups them
// into AI prompt batches passed to visit, and reports unreviewable files to skip.
func (a *webAPI) walkAIBatches(ctx context.Context, provider string, ids []int, reports analysis.CapabilityReports, visit func(ai.Batch) error, skip func(webAISkip)) error {
	// A project scan can touch thousands of files. Keep only the current
	// batch's input; browsing has its own cache and can continue concurrently.
	batch := a.aiClient().NewBatch(provider)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := a.shared.files[id]
		view, err := a.shared.review.File(ctx, c)
		if err != nil {
			return err
		}
		var caps []string
		if report, ok := reports[a.capabilityPackage(c)]; ok {
			caps = report.NamesForAI(c, view.Patch)
		}
		full, err := batch.Append(id, c, view, caps)
		if _, ok := errors.AsType[ai.InputError](err); ok {
			skip(webAISkip{key: c.ComparisonID(), module: a.index.Files[id].Module, Path: a.index.Files[id].Path, Reason: display.Text(err.Error())})
			continue
		}
		if err != nil {
			return err
		}
		if full.Len() > 0 {
			if err := visit(full); err != nil {
				return err
			}
		}
	}
	if batch.Len() == 0 {
		return nil
	}
	return visit(batch)
}

// reviewBatch submits batch to the AI provider, verifies that all batch inputs
// remain unchanged on disk, saves any findings to the notebook, and updates progress.
func (a *webAPI) reviewBatch(ctx context.Context, opts ai.Options, batch ai.Batch, progress *webAIProgress, run runActivity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	findings, used, err := a.shared.aiBatchRun(ctx, a.shared.review.RepoRoot(), opts, batch)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s review batch timed out after %s", opts.Provider, ai.Timeout)
	}
	if err != nil {
		return err
	}
	if used != "" && review.ValidModel(used) {
		progress.Model = used
	}
	// A finding can depend on another diff in the same prompt. Discard
	// this batch if any of its inputs changed, even a file with no findings.
	for i := range batch.Len() {
		f := batch.File(i)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.shared.review.Validate(f.Change); err != nil {
			return err
		}
	}
	if len(findings) == 0 {
		progress.Reviewed += batch.Len()
		return nil
	}
	a.shared.notesMu.Lock()
	defer a.shared.notesMu.Unlock()
	book, err := a.openNotebook(ctx)
	if err != nil {
		return err
	}
	for i := range batch.Len() {
		f := batch.File(i)
		if err := ctx.Err(); err != nil {
			return err
		}
		notes := findings[f.ID]
		progress.Findings += len(notes)
		if len(notes) > 0 {
			added, err := saveAgentNotes(run, book, f.Change, f.View, notes)
			progress.Added += added
			if err != nil {
				return err
			}
		}
		progress.Reviewed++
	}
	return nil
}
