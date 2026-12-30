package webui

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/display"
)

// aiJobs tracks live progress, cancellation, and checkpoint persistence for the
// AI review worker owned by a web session.
type aiJobs struct {
	mu           sync.Mutex
	log          *slog.Logger
	resume       *runCheckpoint
	store        *os.Root
	summary      runSummary
	events       []runEvent
	draft        []byte
	lastSave     time.Time
	saveErr      error
	latest       webAIJob
	modules      map[string]webAIJob
	cancel       context.CancelFunc
	order        []string
	moduleCancel context.CancelFunc
	skips        []webAISkip
}

// webAIJob is the JSON status representation of an AI review job or one of its
// per-module entries.
type webAIJob struct {
	ID       string `json:"id"`
	Scope    string `json:"scope"`
	Target   string `json:"target,omitempty"`
	Provider string `json:"provider"`
	State    string `json:"state"`
	webAIProgress
}

// jobIDPattern matches lowercase hyphenated UUID strings accepted as AI review
// job and run IDs.
var jobIDPattern = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

// serveAIJob handles GET /api/ai-job and POST /api/ai-job/cancel, optionally
// canceling the active job or a module before returning current job status and
// module coverage.
func (a *webAPI) serveAIJob(w http.ResponseWriter, r *http.Request) {
	j := &a.shared.jobs
	var req struct {
		ID     string `json:"id"`
		Module string `json:"module,omitempty"`
	}
	if r.Method == http.MethodPost {
		if err := readWebJSON(w, r, 1<<16, &req); err != nil {
			webJSON(w, nil, err)
			return
		}
	}
	j.mu.Lock()
	if r.Method == http.MethodPost {
		if err := j.stop(req.ID, req.Module); err != nil {
			j.mu.Unlock()
			webJSON(w, nil, err)
			return
		}
	}
	status := struct {
		AnalyzedModules map[string]bool `json:"analyzedModules,omitempty"`
		CoverageError   string          `json:"coverageError,omitempty"`
		Latest          webAIJob        `json:"latest"`
		Module          webAIJob        `json:"module"`
		Modules         []webAIJob      `json:"modules,omitempty"`
		Skips           []webAISkip     `json:"skips,omitempty"`
	}{Latest: j.latest, Module: j.modules[r.URL.Query().Get("module")]}
	if r.URL.Query().Get("modules") == "1" {
		for _, name := range j.order {
			status.Modules = append(status.Modules, j.modules[name])
		}
		status.Skips = slices.Clone(j.skips)
	}
	j.mu.Unlock()
	if r.URL.Query().Get("coverage") == "1" && (status.Latest.ID == "" || status.Latest.Done) {
		covered, err := a.analyzedModules(r.Context())
		if err != nil {
			status.CoverageError = display.Text("Could not check previous AI reviews: " + err.Error())
		} else {
			status.AnalyzedModules = covered
		}
	}
	webJSON(w, status, nil)
}

// stop cancels the active review job or a single module within it. Callers must
// hold j.mu. A queued module can be removed before its worker exists; an active
// module owns a child cancellation context.
func (j *aiJobs) stop(id, module string) error {
	if id == "" || id != j.latest.ID {
		return conflictError{errors.New("this review is no longer active")}
	}
	if module == "" {
		if j.cancel != nil {
			j.event("Cancel requested.")
			j.latest.State = "canceling"
			j.checkpoint(true)
			j.cancel()
		}
		return nil
	}
	m, ok := j.modules[module]
	if !ok || m.ID != id {
		return conflictError{errors.New("module is outside this review")}
	}
	switch m.State {
	case "queued":
		j.event("Canceled queued module " + module + ".")
		m.State = "canceled"
	case "running":
		j.event("Cancel requested for " + module + ".")
		m.State = "canceling"
		if j.moduleCancel != nil {
			j.moduleCancel()
		}
	}
	j.modules[module] = m
	j.checkpoint(true)
	return nil
}

// reviewModule runs review for module under a per-module cancellation context,
// skipping already-canceled modules and recording its final state and checkpoint.
func (j *aiJobs) reviewModule(ctx context.Context, module string, review func(context.Context) error) error {
	j.mu.Lock()
	m := j.modules[module]
	if m.State == "canceled" {
		j.mu.Unlock()
		return nil
	}
	child, cancel := context.WithCancel(ctx)
	j.moduleCancel = cancel
	m.State = "running"
	j.modules[module] = m
	j.event("Reviewing " + module + ".")
	j.checkpoint(false)
	j.mu.Unlock()

	err := review(child)
	cancel()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.moduleCancel = nil
	m = j.modules[module]
	switch {
	case ctx.Err() != nil:
		// The final run update distinguishes a user cancellation from a
		// server shutdown. Leave this module active until then.
		return ctx.Err()
	case m.State == "canceling":
		m.State = "canceled"
		err = nil
	case err != nil:
		m.State = "failed"
		m.Error = display.Text(err.Error())
	default:
		m.State = "complete"
	}
	j.modules[module] = m
	j.event(module + " · " + m.State + ".")
	j.checkpoint(false)
	return err
}

// update merges progress snapshot p into the active job, module counters,
// resume checkpoint, and event log, finalizing terminal states when p.Done is true.
func (j *aiJobs) update(p webAIProgress, canceledRun, interrupted bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	prev := j.latest
	if j.resume != nil {
		for _, key := range p.finished {
			j.resume.Files[key] = true
		}
	}
	p.finished = nil
	module := p.Module
	if p.Skip != nil {
		module = p.Skip.module
		j.skips = append(j.skips, *p.Skip)
	}
	if module != "" {
		m := j.modules[module]
		m.Reviewed += p.Reviewed - prev.Reviewed
		m.Added += p.Added - prev.Added
		m.Skipped += p.Skipped - prev.Skipped
		m.Findings += p.Findings - prev.Findings
		m.Batches += p.Batches - prev.Batches
		if p.Model != "" {
			m.Model = p.Model
		}
		j.modules[module] = m
	}
	if p.Batches > prev.Batches {
		j.event(fmt.Sprintf("Started batch %d for %s.", p.Batches, p.Module))
	}
	if p.Reviewed > prev.Reviewed {
		j.event(fmt.Sprintf("Reviewed %d of %d files.", p.Reviewed, p.Total-p.Skipped))
	}
	j.latest.webAIProgress = p
	if p.Model == "" {
		j.latest.Model = prev.Model
	}
	if p.Done {
		state := "complete"
		if interrupted && p.Error != "" {
			state = "interrupted"
		} else if p.Error != "" && (canceledRun || prev.State == "canceling") {
			state = "canceled"
		} else if p.Error != "" {
			state = "failed"
		}
		canceled := 0
		for _, module := range j.order {
			m := j.modules[module]
			if m.State == "canceled" {
				canceled++
				continue
			}
			if m.State == "complete" || m.State == "failed" {
				continue
			}
			m.State = state
			if state == "failed" && module != p.Module {
				m.State = "not started"
			}
			m.Error = p.Error
			j.modules[module] = m
		}
		if state == "complete" && canceled > 0 {
			state = "finished"
			if canceled == len(j.order) {
				state = "canceled"
			}
		}
		j.latest.State = state
		j.summary.Ended = time.Now().UTC()
		j.event("Review " + state + ".")
		j.moduleCancel = nil
		j.cancel = nil
	}
	j.checkpoint(p.Done)
}

// runComparison returns the Git comparison metadata recorded for new AI runs,
// or nil when the review has no base or target commit information.
func (a *webAPI) runComparison() *runComparison {
	if a.index.Base == "" && a.index.Target == "" && a.index.BaseCommit == "" && a.index.TargetCommit == "" {
		return nil
	}
	return &runComparison{
		Range:        a.index.Range,
		Base:         a.index.Base,
		Target:       a.index.Target,
		MergeBase:    a.index.MergeBase,
		BaseCommit:   a.index.BaseCommit,
		TargetCommit: a.index.TargetCommit,
	}
}

// serveReviewJob initializes durable run state for req and launches the AI
// review job. Scoped reviews always run asynchronously in the background.
// Single-file reviews with an explicit job ID detach from the HTTP request so
// they can finish if the tab navigates away; without an ID they share the
// request lifetime.
func (a *webAPI) serveReviewJob(w http.ResponseWriter, r *http.Request, req webAIRequest, ids []int, auth string) {
	id := r.Header.Get("X-Vendorseal-Job")
	detached := id != "" || req.File == nil
	if id == "" {
		var b [16]byte
		rand.Read(b[:])
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80
		id = fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	}
	if !jobIDPattern.MatchString(id) {
		<-a.aiBusy
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid review ID")})
		return
	}
	target, scope := req.Module, req.Scope
	if req.File != nil {
		ids = []int{*req.File}
		target, scope = a.index.Files[*req.File].Module, "file"
	}
	store := a.runStore()
	root, err := store.open(true)
	if err != nil {
		<-a.aiBusy
		webJSON(w, nil, err)
		return
	}

	job := webAIJob{ID: id, Scope: scope, Target: target, Provider: req.Provider, State: "running", webAIProgress: webAIProgress{Total: len(ids), Model: req.Model}}
	totals := make(map[string]int)
	for _, id := range ids {
		f := a.index.Files[id]
		totals[f.Module]++
	}
	summary := runSummary{
		webAIJob: job, Started: time.Now().UTC(), PID: os.Getpid(), ModuleCount: len(totals),
		Comparison: a.runComparison(), AnalysisTarget: a.target.String(), Auth: auth,
	}
	if req.File != nil {
		summary.FilePath = a.index.Files[*req.File].Path
	}
	initial := runRecord{Job: summary}
	initial.Checkpoint = &runCheckpoint{Capabilities: req.Capabilities, Model: req.Model, PatchID: req.PatchID, Files: make(map[string]bool, len(ids))}
	for _, i := range ids {
		initial.Checkpoint.Files[a.shared.files[i].ComparisonID()] = false
	}
	initial.Events = []runEvent{{At: summary.Started, Text: "Review started."}}
	order := slices.Sorted(maps.Keys(totals))
	for _, name := range order {
		m := job
		m.Total, m.Target, m.State = totals[name], name, "queued"
		if scope == "file" {
			m.State = "running"
		}
		initial.Modules = append(initial.Modules, m)
	}
	release, err := store.createLive(root, initial)
	if err != nil {
		root.Close()
		<-a.aiBusy
		if errors.Is(err, fs.ErrExist) {
			err = webError{http.StatusConflict, errors.New("review ID already exists")}
		}
		webJSON(w, nil, err)
		return
	}
	var jobCtx context.Context
	var jobCancel context.CancelFunc
	if detached {
		jobCtx, jobCancel = a.tasks.withCancel()
	} else {
		jobCtx, jobCancel = a.tasks.deriveCancel(r.Context())
	}
	exec := a.prepareReviewJob(jobCtx, jobCancel, root, req, ids, initial, release)
	if req.File == nil {
		a.tasks.goFunc(func() { _, _ = exec.run() })
		webJSON(w, exec.job, nil)
		return
	}
	if !detached {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(ai.Timeout + 10*time.Second))
		result, err := exec.run()
		webJSON(w, result, err)
		return
	}
	done := make(chan struct{})
	var fileResult webAIResult
	var fileErr error
	a.tasks.goFunc(func() {
		defer close(done)
		fileResult, fileErr = exec.run()
	})
	resume := pauseWriteDeadline(w)
	defer resume()
	select {
	case <-done:
		resume()
		webJSON(w, fileResult, fileErr)
	case <-r.Context().Done():
	}
}

// reviewExecution pairs the initial webAIJob snapshot with its background
// execution closure.
type reviewExecution struct {
	job webAIJob
	run func() (webAIResult, error)
}

// prepareReviewJob registers the active run state and returns an HTTP-free
// execution closure that runs the review under ctx/cancel, updates durable
// checkpoints, and invokes release (returned by createLive or claimContinuation)
// when finished.
func (a *webAPI) prepareReviewJob(ctx context.Context, cancel context.CancelFunc, root *os.Root, req webAIRequest, ids []int, initial runRecord, release func()) reviewExecution {
	j := &a.shared.jobs
	summary := initial.Job
	job := summary.webAIJob
	id, scope, target := job.ID, job.Scope, job.Target
	j.mu.Lock()
	if j.modules == nil {
		j.modules = make(map[string]webAIJob)
	}
	order := make([]string, 0, len(initial.Modules))
	for _, m := range initial.Modules {
		order = append(order, m.Target)
		j.modules[m.Target] = m
	}
	j.latest, j.summary, j.order, j.events = job, summary, order, initial.Events
	j.store, j.lastSave, j.saveErr, j.skips = root, time.Now(), nil, initial.Skips
	j.draft = nil
	j.resume = initial.Checkpoint
	j.cancel, j.moduleCancel = cancel, nil
	if scope == "file" {
		j.moduleCancel = cancel
	}
	j.mu.Unlock()

	return reviewExecution{
		job: job,
		run: func() (webAIResult, error) {
			defer cancel()
			defer func() {
				j.mu.Lock()
				j.store = nil
				j.mu.Unlock()
				if release != nil {
					release()
				}
				root.Close()
				a.shared.coverage.invalidate()
				<-a.aiBusy
			}()
			run := runActivity{id: id, jobs: j}
			runCtx := withRunActivity(ctx, id, j)
			update := func(p webAIProgress) {
				j.update(p, runCtx.Err() != nil, a.tasks.stopping())
				if p.Done {
					a.shared.coverage.invalidate()
				}
			}
			if req.File == nil {
				a.runAIScope(runCtx, req, ids, run, update)
				return webAIResult{}, nil
			}
			fileResult, fileErr := a.runAIFile(runCtx, req, ai.Options{Provider: req.Provider, Model: req.Model}, run)
			p := webAIProgress{Total: 1, Module: target, Done: true, Findings: job.Findings + fileResult.Findings, Added: job.Added + fileResult.Added, Model: fileResult.Model}
			if fileErr == nil {
				p.Reviewed = 1
				p.finished = []string{a.shared.files[*req.File].ComparisonID()}
			} else {
				p.Error = display.Text(fileErr.Error())
			}
			update(p)
			return fileResult, fileErr
		},
	}
}
