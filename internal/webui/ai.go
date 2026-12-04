package webui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

type runContextKey struct{}

type runActivity struct {
	id   string
	jobs *aiJobs
}

func withRunActivity(ctx context.Context, id string, jobs *aiJobs) context.Context {
	ctx = context.WithValue(ctx, runContextKey{}, runActivity{id, jobs})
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

// Capture only newly saved notes. Matching an earlier finding preserves its
// original run even if a human has since edited or resolved it.
func saveAgentNotes(ctx context.Context, book *review.Notebook, c review.Change, v review.View, notes []review.Note) (int, error) {
	run, _ := ctx.Value(runContextKey{}).(runActivity)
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

type webAIRequest struct {
	SkipAnalyzed            bool     `json:"skipAnalyzed,omitempty"`
	Scope                   string   `json:"scope"`
	Module                  string   `json:"module"`
	Modules                 []string `json:"modules,omitempty"`
	IncludeUnchangedModules bool     `json:"includeUnchangedModules,omitempty"`
	MaxBatches              *int     `json:"maxBatches"`
	Capabilities            bool     `json:"capabilities"`
	Model                   string   `json:"model"`
	File                    *int     `json:"file"`
	PatchID                 string   `json:"patchID"`
	Provider                string   `json:"provider"`
}

type webAIResult struct {
	Findings int       `json:"findings"`
	Added    int       `json:"added"`
	Model    string    `json:"model,omitempty"`
	Notes    []webNote `json:"notes"`
}

func (a *webAPI) serveAIReview(w http.ResponseWriter, r *http.Request) {
	var req webAIRequest
	if err := readWebJSON(w, r, 1<<20, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	var ids []int
	if req.Scope == "" {
		if req.SkipAnalyzed || req.Module != "" || len(req.Modules) > 0 || req.IncludeUnchangedModules || req.MaxBatches != nil || req.File == nil || *req.File < 0 || *req.File >= len(a.files) {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid file review")})
			return
		}
	} else {
		if req.File != nil || req.PatchID != "" {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose a file or a module scope")})
			return
		}
		// The Modules page starts a background job directly from the file inventory.
		// It discovers eligible batches as it runs. Clients with an exact plan
		// can still pin the maximum number of provider calls.
		detached := r.Header.Get("X-Vendorseal-Job") != "" && r.Header.Get("Prefer") == "respond-async"
		if (req.MaxBatches == nil && !detached) || (req.MaxBatches != nil && *req.MaxBatches < 0) {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("scoped AI review requires a batch limit from the review plan")})
			return
		}
		var err error
		ids, err = a.scopeFiles(req)
		if err != nil {
			webJSON(w, nil, err)
			return
		}
	}
	if !slices.ContainsFunc(a.index.AIProviders, func(p ai.Provider) bool { return p.ID == req.Provider && p.Unavailable == "" }) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose an available AI provider")})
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
		webJSON(w, nil, webError{http.StatusConflict, errors.New("an AI review is already running")})
		return
	}
	// Check again after claiming the worker: another run may have completed
	// since the launcher displayed its estimate.
	if req.SkipAnalyzed {
		covered, err := a.analyzedModules(r.Context())
		if err != nil {
			<-a.aiBusy
			webJSON(w, nil, err)
			return
		}
		ids = slices.DeleteFunc(ids, func(id int) bool { return covered[a.index.Files[id].Module] })
		if len(ids) == 0 {
			<-a.aiBusy
			webJSON(w, nil, webError{http.StatusConflict, errors.New("no modules left to review; include previously analyzed modules to review them again")})
			return
		}
	}
	a.serveReviewJob(w, r, req, ids)
}

func (a *webAPI) runAIFile(ctx context.Context, req webAIRequest, opts ai.Options) (webAIResult, error) {
	id := *req.File
	c := a.files[id]
	v, err := a.review.CachedFile(ctx, c)
	if err == nil && (req.PatchID == "" || req.PatchID != v.PatchID) {
		err = webError{http.StatusConflict, errors.New("this diff has changed; reopen the review")}
	}
	if err != nil {
		return webAIResult{}, err
	}

	var caps []string
	if req.Capabilities {
		if reports, ready := a.cachedCapabilities(); ready {
			if report, ok := reports.packages[a.capabilityPackage(c)]; ok {
				caps = report.namesForAI(c, v.Patch)
			}
		}
	}

	findings, used, err := a.aiFileRun(ctx, a.review.RepoRoot(), opts, c, v, caps)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%s review timed out after %s", req.Provider, ai.Timeout)
		}
		return webAIResult{}, err
	}
	if used != "" && !review.ValidModel(used) {
		used = ""
	}
	a.notesMu.Lock()
	defer a.notesMu.Unlock()
	book, err := review.OpenNotebook(ctx, a.review.Dir)
	if err != nil {
		return webAIResult{}, err
	}
	// File revalidates the live working tree before returning its cached
	// diff. Reload the notebook under the same lock as ordinary edits.
	current, err := a.review.CachedFile(ctx, c)
	if err != nil {
		return webAIResult{}, err
	}
	if current.PatchID != req.PatchID {
		return webAIResult{}, webError{http.StatusConflict, errors.New("the diff changed during AI review")}
	}
	if err := ctx.Err(); err != nil {
		return webAIResult{}, err
	}
	added, err := saveAgentNotes(ctx, book, c, current, findings)
	if err != nil {
		if added > 0 {
			err = fmt.Errorf("saved %d AI note(s) before the write failed: %w", added, err)
		}
		return webAIResult{Added: added, Findings: len(findings), Model: used}, err
	}
	return webAIResult{Findings: len(findings), Added: added, Model: used, Notes: webNotes(id, book.MatchingView(c, current))}, nil
}

type webAISkip struct {
	key    string
	module string
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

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

func (a *webAPI) scopeFiles(req webAIRequest) ([]int, error) {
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
		if _, known := a.modules[name]; !known || name == "" {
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

type webAIPlan struct {
	PromptTokens []int `json:"promptTokens"`
	Total        int   `json:"total"`
	Eligible     int   `json:"eligible"`
	Skipped      int   `json:"skipped"`
	Batches      int   `json:"batches"`
	Bytes        int64 `json:"bytes"`
	Capabilities bool  `json:"capabilities"`
}

func (a *webAPI) serveAIPlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// Older plan requests omitted capabilities and included any cached hints.
	req := webAIRequest{Scope: q.Get("scope"), Module: q.Get("module"), Capabilities: true}
	if r.Method == http.MethodPost {
		if err := readWebJSON(w, r, 1<<20, &req); err != nil {
			webJSON(w, nil, err)
			return
		}
	}
	ids, err := a.scopeFiles(req)
	if err != nil {
		webJSON(w, nil, err)
		return
	}
	// No network writes while computing a large local plan. Check the
	// browser's context between files and restore a bounded deadline to reply.
	resume := pauseWriteDeadline(w)
	plan := webAIPlan{Total: len(ids)}
	var reports capabilityScan
	if req.Capabilities {
		reports, _ = a.cachedCapabilities()
	}
	err = a.walkAIBatches(r.Context(), ids, reports.packages, func(batch ai.Batch) error {
		plan.Batches++
		plan.PromptTokens = append(plan.PromptTokens, batch.EstimatedInputTokens())
		plan.Eligible += batch.Len()
		plan.Bytes += int64(batch.PromptBytes())
		for i := range batch.Len() {
			f := batch.File(i)
			plan.Capabilities = plan.Capabilities || f.HasCapabilities
		}
		return nil
	}, func(webAISkip) error {
		plan.Skipped++
		return nil
	})
	resume()
	webJSON(w, plan, err)
}

// The browser retains the selection's planned token counts so changing models
// only needs a price lookup, even for comparisons with thousands of files.
func (a *webAPI) serveAIEstimate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider     string `json:"provider"`
		Model        string `json:"model"`
		PromptTokens []int  `json:"promptTokens"`
	}
	if err := readWebJSON(w, r, 1<<20, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	opts := ai.Options{Provider: req.Provider, Model: req.Model}
	if err := opts.Validate(); err != nil {
		webJSON(w, nil, err)
		return
	}
	if len(req.PromptTokens) > len(a.index.Files) || slices.ContainsFunc(req.PromptTokens, func(n int) bool { return n <= 0 || n > 1<<20 }) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid planned token counts")})
		return
	}
	webJSON(w, ai.ReviewEstimate(r.Context(), opts, req.PromptTokens), nil)
}

func aiStreamWriter(w http.ResponseWriter) func(webAIProgress) error {
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	controller := http.NewResponseController(w)
	encoder := json.NewEncoder(w)
	return func(p webAIProgress) error {
		_ = controller.SetWriteDeadline(time.Now().Add(webClientGrace))
		if err := encoder.Encode(p); err != nil {
			return err
		}
		if err := controller.Flush(); err != nil {
			return err
		}
		if !p.Done {
			_ = controller.SetWriteDeadline(time.Time{})
		}
		return nil
	}
}

func (a *webAPI) runAIScope(ctx context.Context, req webAIRequest, ids []int, jobs *aiJobs, emit func(webAIProgress) error) {
	progress := webAIProgress{Total: len(ids)}
	if jobs != nil {
		jobs.mu.Lock()
		progress = jobs.latest.webAIProgress
		jobs.mu.Unlock()
	}
	var writeErr error
	send := func() error { writeErr = emit(progress); progress.finished = nil; return writeErr }
	if send() != nil {
		return
	}
	var reports capabilityScan
	if req.Capabilities {
		reports, _ = a.cachedCapabilities()
	}
	reviewModule := func(moduleCtx context.Context, files []int) error {
		return a.walkAIBatches(moduleCtx, files, reports.packages, func(batch ai.Batch) error {
			if req.MaxBatches != nil && progress.Batches >= *req.MaxBatches {
				return errors.New("review stopped at the approved batch limit; refresh the plan before starting another review")
			}
			progress.Batches++
			progress.Module = a.index.Files[batch.File(0).ID].Module
			progress.Model = req.Model
			if err := send(); err != nil {
				return err
			}
			before := progress.Reviewed
			err := a.reviewBatch(moduleCtx, ai.Options{Provider: req.Provider, Model: req.Model}, batch, &progress)
			for i := 0; i < progress.Reviewed-before; i++ {
				progress.finished = append(progress.finished, batch.File(i).Change.ComparisonID())
			}
			if err != nil {
				if writeErr := send(); writeErr != nil {
					return writeErr
				}
				return err
			}
			return send()
		}, func(skip webAISkip) error {
			progress.Skipped++
			progress.Module = ""
			progress.Model = ""
			progress.finished = []string{skip.key}
			progress.Skip = &skip
			err := send()
			progress.Skip = nil
			return err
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
		if jobs == nil {
			err = reviewModule(ctx, files)
		} else {
			err = jobs.reviewModule(ctx, module, func(child context.Context) error { return reviewModule(child, files) })
		}
		if err != nil || writeErr != nil {
			break
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if writeErr != nil {
		return
	}
	if err != nil {
		progress.Error = display.Text(err.Error())
	}
	progress.Done = true
	_ = send()
}

func (a *webAPI) walkAIBatches(ctx context.Context, ids []int, reports capabilityReports, visit func(ai.Batch) error, skip func(webAISkip) error) error {
	// A project scan can touch thousands of files. Keep only the current
	// batch's input; browsing has its own cache and can continue concurrently.
	var batch ai.Batch
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := a.files[id]
		view, err := a.review.File(ctx, c)
		if err != nil {
			return err
		}
		var caps []string
		if report, ok := reports[a.capabilityPackage(c)]; ok {
			caps = report.namesForAI(c, view.Patch)
		}
		full, err := batch.Append(id, c, view, caps)
		if _, ok := errors.AsType[ai.InputError](err); ok {
			if err := skip(webAISkip{key: c.ComparisonID(), module: a.index.Files[id].Module, Path: a.index.Files[id].Path, Reason: display.Text(err.Error())}); err != nil {
				return err
			}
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

func (a *webAPI) reviewBatch(ctx context.Context, opts ai.Options, batch ai.Batch, progress *webAIProgress) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	findings, used, err := a.aiBatchRun(ctx, a.review.RepoRoot(), opts, batch)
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
		if err := a.review.Validate(f.Change); err != nil {
			return err
		}
	}
	if len(findings) == 0 {
		progress.Reviewed += batch.Len()
		return nil
	}
	a.notesMu.Lock()
	defer a.notesMu.Unlock()
	book, err := review.OpenNotebook(ctx, a.review.Dir)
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
			added, err := saveAgentNotes(ctx, book, f.Change, f.View, notes)
			progress.Added += added
			if err != nil {
				return err
			}
		}
		progress.Reviewed++
	}
	return nil
}
