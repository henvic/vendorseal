package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

type webAIRequest struct {
	Scope        string `json:"scope"`
	Module       string `json:"module"`
	MaxBatches   *int   `json:"maxBatches"`
	Capabilities bool   `json:"capabilities"`
	Model        string `json:"model"`
	File         *int   `json:"file"`
	PatchID      string `json:"patchID"`
	Provider     string `json:"provider"`
}

type webAIResult struct {
	Findings int       `json:"findings"`
	Added    int       `json:"added"`
	Notes    []webNote `json:"notes"`
}

func (a *webAPI) serveAIReview(w http.ResponseWriter, r *http.Request) {
	var req webAIRequest
	if err := readWebJSON(w, r, 4096, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	var ids []int
	if req.Scope == "" {
		if req.Module != "" || req.MaxBatches != nil || req.Capabilities || req.Model != "" || req.File == nil || *req.File < 0 || *req.File >= len(a.review.Files) {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid file review")})
			return
		}
	} else {
		if req.File != nil || req.PatchID != "" || req.MaxBatches == nil || *req.MaxBatches < 0 {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("scoped AI review requires a batch limit from the review plan")})
			return
		}
		var err error
		ids, err = a.scopeFiles(req.Scope, req.Module)
		if err != nil {
			webJSON(w, nil, err)
			return
		}
	}
	if !slices.ContainsFunc(a.index.AIProviders, func(p aiProvider) bool { return p.ID == req.Provider && p.Unavailable == "" }) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose an available AI provider")})
		return
	}
	if err := validateAIModel(req.Provider, req.Model); err != nil {
		webJSON(w, nil, webError{http.StatusBadRequest, err})
		return
	}
	select {
	case a.aiBusy <- struct{}{}:
		defer func() { <-a.aiBusy }()
	default:
		webJSON(w, nil, webError{http.StatusConflict, errors.New("an AI review is already running")})
		return
	}
	if req.Scope != "" {
		a.streamAIReview(w, r.Context(), req, ids)
		return
	}
	id := *req.File
	c := a.review.Files[id]
	a.mu.Lock()
	v, err := a.review.File(c)
	a.mu.Unlock()
	if err == nil && (req.PatchID == "" || req.PatchID != v.PatchID) {
		err = webError{http.StatusConflict, errors.New("this diff has changed; reopen the review")}
	}
	if err != nil {
		webJSON(w, nil, err)
		return
	}

	// Browsing and editing other notes can continue while the CLI runs. The
	// browser aborts the request when the user cancels or leaves the file.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(aiReviewTimeout + 10*time.Second))
	findings, err := a.aiRun(r.Context(), a.review.dir, req.Provider, c, v)
	if err != nil {
		webJSON(w, nil, err)
		return
	}
	a.respond(w, func(book *notebook) (any, error) {
		// File revalidates the live working tree before returning its cached
		// diff. Reload the notebook under the same lock as ordinary edits.
		current, err := a.review.File(c)
		if err != nil {
			return nil, err
		}
		if current.PatchID != req.PatchID {
			return nil, webError{http.StatusConflict, errors.New("the diff changed during AI review")}
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		added, err := book.AddToolNotes(c, current.Patch, findings)
		if err != nil {
			if added > 0 {
				err = fmt.Errorf("saved %d AI note(s) before the write failed: %w", added, err)
			}
			return nil, err
		}
		return webAIResult{Findings: len(findings), Added: added, Notes: webNotes(id, book.matching(c.Path, current.PatchID))}, nil
	})
}

type webAISkip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type webAIProgress struct {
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

func (a *webAPI) scopeFiles(scope, module string) ([]int, error) {
	_, known := a.modules[module]
	if !(scope == "all" && module == "" || scope == "module" && known) {
		return nil, webError{http.StatusBadRequest, errors.New("invalid AI review scope or module")}
	}
	var ids []int
	for _, f := range a.index.Files {
		if f.Status != "=" && (scope == "all" || f.Module == module) {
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
	Total        int   `json:"total"`
	Eligible     int   `json:"eligible"`
	Skipped      int   `json:"skipped"`
	Batches      int   `json:"batches"`
	Bytes        int64 `json:"bytes"`
	Capabilities bool  `json:"capabilities"`
}

func (a *webAPI) serveAIPlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ids, err := a.scopeFiles(q.Get("scope"), q.Get("module"))
	if err != nil {
		webJSON(w, nil, err)
		return
	}
	// No network writes while computing a large local plan. Check the
	// browser's context between files and restore a bounded deadline to reply.
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	plan := webAIPlan{Total: len(ids)}
	reports, _ := a.capslock.cachedReport()
	err = a.walkAIBatches(r.Context(), ids, reports, func(batch aiBatch) error {
		plan.Batches++
		plan.Eligible += len(batch.files)
		plan.Bytes += int64(batch.promptBytes())
		for _, f := range batch.files {
			plan.Capabilities = plan.Capabilities || f.hasCapabilities
		}
		return nil
	}, func(webAISkip) error {
		plan.Skipped++
		return nil
	})
	_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	webJSON(w, plan, err)
}

func (a *webAPI) streamAIReview(w http.ResponseWriter, ctx context.Context, req webAIRequest, ids []int) {
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	controller := http.NewResponseController(w)
	encoder := json.NewEncoder(w)
	progress := webAIProgress{Total: len(ids)}
	send := func() error {
		// The HTTP server's ordinary write timeout is shorter than one model
		// turn. Bound each write, then release the deadline during analysis.
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := encoder.Encode(progress); err != nil {
			return err
		}
		if err := controller.Flush(); err != nil {
			return err
		}
		_ = controller.SetWriteDeadline(time.Time{})
		return nil
	}
	if err := send(); err != nil {
		return
	}
	var reports capabilityReports
	if req.Capabilities {
		reports, _ = a.capslock.cachedReport()
	}
	err := a.walkAIBatches(ctx, ids, reports, func(batch aiBatch) error {
		if progress.Batches >= *req.MaxBatches {
			return errors.New("review stopped at the approved batch limit; refresh the plan before starting another review")
		}
		progress.Batches++
		progress.Module = a.index.Files[batch.files[0].id].Module
		progress.Model = req.Model
		if err := send(); err != nil {
			return err
		}
		if err := a.reviewBatch(ctx, req.Provider, req.Model, batch, &progress); err != nil {
			return err
		}
		return send()
	}, func(skip webAISkip) error {
		progress.Skipped++
		progress.Module = ""
		progress.Model = ""
		progress.Skip = &skip
		err := send()
		progress.Skip = nil
		return err
	})
	if err != nil {
		progress.Error = safeText(err.Error())
	}
	progress.Done = true
	_ = send()
}

func (a *webAPI) walkAIBatches(ctx context.Context, ids []int, reports capabilityReports, visit func(aiBatch) error, skip func(webAISkip) error) error {
	// A project scan can touch thousands of files. Keep only the current
	// batch's input; browsing has its own cache and can continue concurrently.
	snapshot := a.review
	snapshot.views = nil
	var batch aiBatch
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := snapshot.Files[id]
		view, err := snapshot.File(c)
		if err != nil {
			return err
		}
		var caps *webCapabilityReport
		if report, ok := reports[a.capabilityPackage(c)]; ok {
			caps = &report
		}
		f, err := makeAIBatchFile(id, c, view, caps)
		var invalid invalidNote
		if errors.As(err, &invalid) {
			if err := skip(webAISkip{Path: a.index.Files[id].Path, Reason: safeText(err.Error())}); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !batch.add(f) {
			if err := visit(batch); err != nil {
				return err
			}
			batch = aiBatch{}
			batch.add(f) // every eligible file fits in an empty batch
		}
	}
	if len(batch.files) == 0 {
		return nil
	}
	return visit(batch)
}

func (a *webAPI) reviewBatch(ctx context.Context, provider, model string, batch aiBatch, progress *webAIProgress) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	findings, used, err := a.aiBatchRun(ctx, a.review.dir, provider, model, batch)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s review batch timed out after %s", provider, aiReviewTimeout)
	}
	if err != nil {
		return err
	}
	if used != "" && validateAIModel(provider, used) == nil {
		progress.Model = used
	}
	// A finding can depend on another diff in the same prompt. Discard
	// this batch if any of its inputs changed, even a file with no findings.
	for _, f := range batch.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.review.work != generatedSource {
			if _, err := a.review.working(f.change); err != nil {
				return err
			}
		}
	}
	if len(findings) == 0 {
		progress.Reviewed += len(batch.files)
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	book, err := openNotebook(a.review.dir)
	if err != nil {
		return err
	}
	for _, f := range batch.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		notes := findings[f.id]
		progress.Findings += len(notes)
		if len(notes) > 0 {
			added, err := book.AddToolNotes(f.change, f.patch, notes)
			progress.Added += added
			if err != nil {
				return err
			}
		}
		progress.Reviewed++
	}
	return nil
}
