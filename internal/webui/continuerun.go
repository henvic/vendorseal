package webui

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
)

// serveContinueRun handles POST /api/ai-job/continue, claiming a previously
// stopped run snapshot on disk before launching a background worker to resume
// it. The on-disk claim also serializes Continue clicks from separate web servers.
func (a *webAPI) serveContinueRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := readWebJSON(w, r, 1<<16, &body); err != nil {
		webJSON(w, nil, err)
		return
	}
	if !jobIDPattern.MatchString(body.ID) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid run ID")})
		return
	}
	if err := r.Context().Err(); err != nil {
		webJSON(w, nil, err)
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
	store := a.runStore()
	root, err := store.open(false)
	if err == nil {
		var rec runRecord
		var req webAIRequest
		var ids []int
		var release func()
		rec, req, ids, release, err = a.claimContinuation(r.Context(), store, root, body.ID)
		if err == nil {
			jobCtx, jobCancel := a.tasks.withCancel()
			exec := a.prepareReviewJob(jobCtx, jobCancel, root, req, ids, rec, release)
			a.tasks.goFunc(func() { _, _ = exec.run() })
			webJSON(w, exec.job, nil)
			return
		}
		root.Close()
	}
	<-a.aiBusy
	if errors.Is(err, fs.ErrNotExist) {
		err = webError{http.StatusNotFound, errors.New("run not found")}
	}
	webJSON(w, nil, err)
}

// claimContinuation locks run id, validates that its saved snapshot can be
// resumed, updates and persists its running state, and returns the remaining
// work along with a release callback for the run's live ownership.
func (a *webAPI) claimContinuation(ctx context.Context, store runStore, root *os.Root, id string) (runRecord, webAIRequest, []int, func(), error) {
	var rec runRecord
	var req webAIRequest
	if err := ctx.Err(); err != nil {
		return rec, req, nil, nil, err
	}
	unlock, err := store.lock(root, id)
	if errors.Is(err, fs.ErrExist) {
		err = conflictError{errors.New("this run is already being updated")}
	}
	if err != nil {
		return rec, req, nil, nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			unlock()
		}
	}()
	rec, err = store.readUnderLock(root, id, true)
	if err != nil {
		return rec, req, nil, nil, err
	}
	if !rec.Job.Done || (rec.Job.State != "canceled" && rec.Job.State != "finished" && rec.Job.State != "failed" && rec.Job.State != "interrupted") {
		return rec, req, nil, nil, conflictError{errors.New("only a canceled, failed, or interrupted review can be continued")}
	}
	provider, ok := a.aiProvider(rec.Job.Provider)
	if !ok {
		return rec, req, nil, nil, conflictError{errors.New("the original provider is unavailable")}
	}
	ids, req, err := a.remainingReview(ctx, &rec)
	if err != nil {
		return rec, req, nil, nil, err
	}
	if provider.RequiresModel && req.Model == "" {
		return rec, req, nil, nil, conflictError{errors.New("this run has no saved model; choose a model and start a new review")}
	}
	rec.Job.PID = os.Getpid()
	rec.Job.State, rec.Job.Done, rec.Job.Error = "running", false, ""
	rec.Job.Ended = time.Time{}
	rec.Job.Module, rec.Job.Skip = "", nil
	text := "Review continued."
	if provider.Auth != "" {
		if previous := rec.Job.Auth; previous != "" && previous != provider.Auth {
			rec.Job.MixedAuth = true
			text += " Authentication changed from " + previous + " to " + provider.Auth + "."
		}
		rec.Job.Auth = provider.Auth
	}
	if previous := rec.Job.AnalysisTarget; previous != "" && previous != a.target.String() {
		rec.Job.MixedTargets = true
		text += " Analysis target changed from " + previous + " to " + a.target.String() + "."
	}
	rec.Job.AnalysisTarget = a.target.String()
	rec.Events = append(rec.Events, runEvent{At: time.Now().UTC(), Text: text})
	if err := ctx.Err(); err != nil {
		return rec, req, nil, nil, err
	}
	// On kernel-locked platforms keep the OS lock held for the worker's
	// lifetime; on fallback platforms register live ownership before unlocking.
	if !runLockKernelManaged {
		store.markLive(root, id)
	}
	if err := store.write(root, rec); err != nil {
		if !runLockKernelManaged {
			store.unmarkLive(root, id)
		}
		return rec, req, nil, nil, err
	}
	var once sync.Once
	var release func()
	if runLockKernelManaged {
		keepLock = true
		release = func() { once.Do(unlock) }
	} else {
		release = func() { once.Do(func() { store.unmarkLive(root, id) }) }
	}
	return rec, req, ids, release, nil
}

// remainingReview reconciles rec against the current file inventory and
// returns the unfinished file IDs and reconstructed AI request needed to resume
// the run, synthesizing checkpoint state for legacy records without one.
func (a *webAPI) remainingReview(ctx context.Context, rec *runRecord) ([]int, webAIRequest, error) {
	job := &rec.Job
	req := webAIRequest{Provider: job.Provider, Model: rec.resumeModel()}
	legacy := rec.Checkpoint == nil
	mismatch := conflictError{errors.New("the original file comparison is unavailable; start a new review from Modules")}
	if legacy {
		rec.Checkpoint = &runCheckpoint{Files: map[string]bool{}, Capabilities: a.index.Capabilities, Model: job.Model}
	}
	saved := rec.Checkpoint
	req.Capabilities = saved.Capabilities
	if err := (ai.Options{Provider: req.Provider, Model: req.Model}).Validate(); err != nil {
		return nil, req, conflictError{err}
	}
	if job.Scope == "file" {
		if len(rec.Modules) != 1 {
			return nil, req, mismatch
		}
		for i, f := range a.index.Files {
			if f.Path != job.FilePath || f.Module != job.Target {
				continue
			}
			key := a.shared.files[i].ComparisonID()
			if _, ok := saved.Files[key]; !ok && !legacy {
				return nil, req, mismatch
			}
			v, err := a.shared.review.CachedFile(ctx, a.shared.files[i])
			if err != nil {
				return nil, req, err
			}
			if !legacy && v.PatchID != saved.PatchID {
				return nil, req, mismatch
			}
			req.File, req.PatchID = &i, v.PatchID
			saved.Files[key], saved.PatchID = false, v.PatchID
			rec.Modules[0].State, rec.Modules[0].Error = "running", ""
			return []int{i}, req, nil
		}
		return nil, req, mismatch
	}
	req.Scope = "modules"
	for _, m := range rec.Modules {
		req.Modules = append(req.Modules, m.Target)
	}
	req.IncludeUnchangedModules = true
	ids, err := a.scopeFiles(req)
	if err != nil {
		return nil, req, mismatch
	}
	var remaining []int
	totals := map[string]int{}
	pending := map[string]int{}
	completed := map[string]bool{}
	for _, m := range rec.Modules {
		completed[m.Target] = m.State == "complete"
	}
	keptSkips := map[string]bool{}
	for _, i := range ids {
		f := a.index.Files[i]
		key := a.shared.files[i].ComparisonID()
		done, found := saved.Files[key]
		if !legacy && !found {
			return nil, req, mismatch
		}
		totals[f.Module]++
		if legacy {
			done = completed[f.Module]
			saved.Files[key] = done
			keptSkips[f.Path] = done
		}
		if !done {
			remaining = append(remaining, i)
			pending[f.Module]++
		}
	}
	if len(ids) != len(saved.Files) {
		return nil, req, mismatch
	}
	for i := range rec.Modules {
		m := &rec.Modules[i]
		if m.Total != totals[m.Target] {
			return nil, req, mismatch
		}
		if legacy && !completed[m.Target] {
			job.Reviewed -= m.Reviewed
			job.Skipped -= m.Skipped
			m.Reviewed, m.Skipped = 0, 0
		}
		m.State, m.Error = "complete", ""
		if pending[m.Target] > 0 {
			m.State = "queued"
		}
	}
	if legacy {
		rec.Skips = slices.DeleteFunc(rec.Skips, func(s webAISkip) bool { return !keptSkips[s.Path] })
	}
	return remaining, req, nil
}
