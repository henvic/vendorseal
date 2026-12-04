package webui

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
)

// Claim the canceled snapshot before publishing its new running state. The
// on-disk claim also serializes Continue clicks from separate web servers.
func (a *webAPI) serveContinueRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := readWebJSON(w, r, 1<<16, &body); err != nil {
		webJSON(w, nil, err)
		return
	}
	if !jobIDPattern.MatchString(body.ID) {
		webJSON(w, nil, webError{400, errors.New("invalid run ID")})
		return
	}
	select {
	case a.aiBusy <- struct{}{}:
	default:
		webJSON(w, nil, webError{409, errors.New("an AI review is already running")})
		return
	}
	root, err := a.checklist.open("agent-runs", false)
	if err == nil {
		var rec runRecord
		var req webAIRequest
		var ids []int
		rec, req, ids, err = a.claimContinuation(root, body.ID)
		if err == nil {
			a.startReviewJob(w, r, a.ctx, root, req, ids, rec, true, true)
			return
		}
		root.Close()
	}
	<-a.aiBusy
	if errors.Is(err, fs.ErrNotExist) {
		err = webError{404, errors.New("run not found")}
	}
	webJSON(w, nil, err)
}

func (a *webAPI) claimContinuation(root *os.Root, id string) (runRecord, webAIRequest, []int, error) {
	var rec runRecord
	var req webAIRequest
	lock := id + ".lock"
	f, err := root.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, fs.ErrExist) {
		err = webError{409, errors.New("this run is already being updated")}
	}
	if err != nil {
		return rec, req, nil, err
	}
	defer root.Remove(lock)
	if err = f.Close(); err != nil {
		return rec, req, nil, err
	}
	rec, err = readRun(root, id, true)
	if err != nil {
		return rec, req, nil, err
	}
	if !rec.Job.Done || (rec.Job.State != "canceled" && rec.Job.State != "finished" && rec.Job.State != "failed" && rec.Job.State != "interrupted") {
		return rec, req, nil, webError{409, errors.New("only a canceled, failed, or interrupted review can be continued")}
	}
	if !slices.ContainsFunc(a.index.AIProviders, func(p ai.Provider) bool { return p.ID == rec.Job.Provider && p.Unavailable == "" }) {
		return rec, req, nil, webError{409, errors.New("the original provider is unavailable")}
	}
	ids, req, err := a.remainingReview(&rec)
	if err != nil {
		return rec, req, nil, err
	}
	rec.Job.PID = os.Getpid()
	rec.Job.State, rec.Job.Done, rec.Job.Error = "running", false, ""
	rec.Job.Ended = time.Time{}
	rec.Job.Module, rec.Job.Skip = "", nil
	rec.Events = append(rec.Events, runEvent{At: time.Now().UTC(), Text: "Review continued."})
	return rec, req, ids, writeRun(root, rec)
}

func (a *webAPI) remainingReview(rec *runRecord) ([]int, webAIRequest, error) {
	job := &rec.Job
	req := webAIRequest{Provider: job.Provider, Model: job.Model}
	legacy := rec.Checkpoint == nil
	mismatch := webError{409, errors.New("the original file comparison is unavailable; start a new review from Modules")}
	if legacy {
		rec.Checkpoint = &runCheckpoint{Files: map[string]bool{}, Capabilities: a.index.Capabilities, Model: job.Model}
	}
	saved := rec.Checkpoint
	req.Capabilities = saved.Capabilities
	if saved.Model != "" {
		req.Model = saved.Model
	}
	req.MaxBatches = saved.MaxBatches
	if legacy && job.PlannedBatches > 0 {
		req.MaxBatches = &job.PlannedBatches
		saved.MaxBatches = req.MaxBatches
	}
	if err := (ai.Options{Provider: req.Provider, Model: req.Model}).Validate(); err != nil {
		return nil, req, webError{409, err}
	}
	if job.Scope == "file" {
		if len(rec.Modules) != 1 {
			return nil, req, mismatch
		}
		for i, f := range a.index.Files {
			if f.Path != job.FilePath || f.Module != job.Target {
				continue
			}
			key := a.files[i].ComparisonID()
			if _, ok := saved.Files[key]; !ok && !legacy {
				return nil, req, mismatch
			}
			v, err := a.review.CachedFile(a.ctx, a.files[i])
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
	remaining := []int{}
	totals := map[string]int{}
	pending := map[string]int{}
	completed := map[string]bool{}
	for _, m := range rec.Modules {
		completed[m.Target] = m.State == "complete"
	}
	keptSkips := map[string]bool{}
	for _, i := range ids {
		f := a.index.Files[i]
		key := a.files[i].ComparisonID()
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
	if req.MaxBatches != nil && job.Batches >= *req.MaxBatches && len(remaining) > 0 {
		return nil, req, webError{409, errors.New("the approved batch limit has been reached; start a new review from Modules")}
	}
	return remaining, req, nil
}
