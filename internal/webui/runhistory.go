package webui

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/display"
)

// runComparison records the Git revision range and resolved commits associated
// with an AI review run.
type runComparison struct {
	Range        string `json:"range,omitempty"`
	Base         string `json:"base,omitempty"`
	Target       string `json:"target,omitempty"`
	MergeBase    bool   `json:"mergeBase,omitempty"`
	BaseCommit   string `json:"baseCommit,omitempty"`
	TargetCommit string `json:"targetCommit,omitempty"`
}

// runSummary is the first JSON object stored in a run history file, holding run
// metadata and counters so listing runs does not need to decode module lists or
// activity streams.
type runSummary struct {
	webAIJob
	Started        time.Time      `json:"started"`
	Ended          time.Time      `json:"ended,omitzero"`
	FilePath       string         `json:"filePath,omitempty"`
	ModuleCount    int            `json:"moduleCount"`
	PID            int            `json:"pid,omitempty"`
	Comparison     *runComparison `json:"comparison,omitempty"`
	AnalysisTarget string         `json:"analysisTarget,omitempty"`
	MixedTargets   bool           `json:"mixedTargets,omitempty"`
	Auth           string         `json:"auth,omitempty"`
	MixedAuth      bool           `json:"mixedAuth,omitempty"`
}

// runEvent represents a timestamped status update, saved finding, or
// conversation message reference in a run's activity log.
type runEvent struct {
	Role     string    `json:"role,omitempty"`
	Message  string    `json:"message,omitempty"`
	Module   string    `json:"module,omitempty"`
	At       time.Time `json:"at"`
	Text     string    `json:"text,omitempty"`
	Note     string    `json:"note,omitempty"`
	Path     string    `json:"path,omitempty"`
	Location string    `json:"location,omitempty"`
}

// runCheckpoint stores the durable continuation state for an AI review run.
// Files maps each original comparison ID to whether its review or exclusion finished.
type runCheckpoint struct {
	Files        map[string]bool `json:"files"`
	Capabilities bool            `json:"capabilities,omitempty"`
	Model        string          `json:"model,omitempty"`
	PatchID      string          `json:"patchID,omitempty"`
}

// runDetail is the second JSON object stored in a run history file, containing
// checkpoint, per-module status, skip, and event details.
type runDetail struct {
	Checkpoint *runCheckpoint `json:"checkpoint,omitempty"`
	Modules    []webAIJob     `json:"modules"`
	Skips      []webAISkip    `json:"skips,omitempty"`
	Events     []runEvent     `json:"events"`
}

// runRecord combines a run's summary, detailed history, and API response
// metadata returned for a single run.
type runRecord struct {
	Draft        string     `json:"draft,omitempty"`
	RetryModules bool       `json:"retryModules,omitempty"`
	ResumeModel  string     `json:"resumeModel,omitempty"`
	Job          runSummary `json:"job"`
	Warning      string     `json:"warning,omitempty"`
	Offset       int        `json:"offset,omitempty"`
	runDetail
}

// activeRun identifies the agent-runs directory root for an in-process live AI run.
type activeRun struct {
	root *os.Root
	info os.FileInfo
}

// activeRuns tracks AI review runs currently owned by live workers so same-PID
// recovery distinguishes active runs from stale on-disk checkpoints.
type activeRuns struct {
	mu     sync.Mutex
	active map[string][]activeRun // keyed by run ID
}

// mark records run id under root as currently owned by a live worker in this process.
func (r *activeRuns) mark(root *os.Root, id string) {
	if r == nil || root == nil {
		return
	}
	info, _ := root.Stat(".")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = make(map[string][]activeRun)
	}
	for _, entry := range r.active[id] {
		if entry.root == root {
			return
		}
	}
	r.active[id] = append(r.active[id], activeRun{root: root, info: info})
}

// unmark removes the live-worker registration for run id under root.
func (r *activeRuns) unmark(root *os.Root, id string) {
	if r == nil || root == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := r.active[id]
	for i, entry := range entries {
		if entry.root == root {
			entries = slices.Delete(entries, i, i+1)
			if len(entries) == 0 {
				delete(r.active, id)
			} else {
				r.active[id] = entries
			}
			return
		}
	}
}

// has reports whether run id is currently registered as live for the directory
// referenced by root.
func (r *activeRuns) has(root *os.Root, id string) bool {
	if r == nil || root == nil {
		return false
	}
	info, err := root.Stat(".")
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.active[id] {
		if entry.root == root {
			return true
		}
		if err == nil && entry.info != nil {
			if os.SameFile(entry.info, info) {
				return true
			}
		} else if entry.root.Name() == root.Name() {
			return true
		}
	}
	return false
}

// runStore manages durable AI review run snapshots, locks, and conversation
// messages under a project's private agent-runs directory.
type runStore struct {
	checklist reviewChecklist
	live      *activeRuns
}

// open returns the project's private agent-runs directory root, creating it
// when create is true.
func (s runStore) open(create bool) (*os.Root, error) {
	return s.checklist.open("agent-runs", create)
}

// markLive registers run id under root as live in the store's active-run tracker.
func (s runStore) markLive(root *os.Root, id string) {
	s.live.mark(root, id)
}

// unmarkLive clears the live registration for run id under root in the store's
// active-run tracker.
func (s runStore) unmarkLive(root *os.Root, id string) {
	s.live.unmark(root, id)
}

// recoverState marks an unfinished summary as interrupted when no live worker
// owns the run. A second server for this project may still own the worker, so
// recoverState inspects the lock or owning process before declaring it interrupted.
func (s runStore) recoverState(summary *runSummary, root *os.Root, underLock bool) {
	if summary.Done || summary.PID == 0 {
		return
	}
	if runLockKernelManaged {
		if !underLock && isRunFileLocked(root, summary.ID+".lock") {
			return
		}
		summary.State, summary.Done = "interrupted", true
		return
	}
	if summary.PID == os.Getpid() {
		if s.live.has(root, summary.ID) {
			return
		}
	} else if processAlive(summary.PID) {
		return
	}
	summary.State, summary.Done = "interrupted", true
}

// event appends a timestamped status message to the active job's event log.
func (j *aiJobs) event(message string) {
	j.events = append(j.events, runEvent{At: time.Now().UTC(), Text: message})
}

// saveMessage buffers streaming deltas or writes a completed provider
// conversation message for run id to a separate file and records its reference
// in the event log. Keeping large message bodies out of frequently rewritten
// checkpoints ensures references become visible only after their private file
// is closed.
func (j *aiJobs) saveMessage(id, role string, body []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if id != j.latest.ID || j.latest.Done || j.store == nil {
		return
	}
	switch role {
	case "delta":
		j.draft = append(j.draft, body...)
		return
	case "discard":
		j.draft = nil
		return
	case "end":
		if len(j.draft) == 0 {
			return
		}
		role, body = "partial", j.draft
	}
	j.draft = nil
	key := rand.Text()
	name := id + "." + key + ".message"
	f, err := j.store.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		_, err = f.Write(body)
		err = errors.Join(err, f.Close())
		if err != nil {
			j.store.Remove(name)
		}
	}
	event := runEvent{At: time.Now().UTC(), Role: role, Module: j.latest.Module}
	if err != nil {
		loggerOrDiscard(j.log).Debug("save conversation message failed", slog.String("run_id", id), slog.String("error", display.Text(err.Error())))
		event.Text = "Could not save this conversation message."
	} else {
		event.Message = key
	}
	j.events = append(j.events, event)
	j.checkpoint(false)
}

// messageKeyPattern matches the random alphanumeric keys used to address saved
// conversation message files.
var messageKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9]{20,128}$`)

// readMessage reads the persisted conversation message body identified by run
// id and message key.
func (s runStore) readMessage(id, key string) ([]byte, error) {
	root, err := s.open(false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(id + "." + key + ".message")
}

// serveRunMessage handles GET /api/ai-message, returning a sanitized saved
// conversation message for a run.
func (a *webAPI) serveRunMessage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	id, key := query.Get("id"), query.Get("message")
	if !jobIDPattern.MatchString(id) || !messageKeyPattern.MatchString(key) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid conversation message")})
		return
	}
	body, err := a.runStore().readMessage(id, key)
	if errors.Is(err, fs.ErrNotExist) {
		err = webError{http.StatusNotFound, errors.New("conversation message unavailable")}
	}
	w.Header().Set("Cache-Control", "no-store")
	webJSON(w, messageText(string(body)), err)
}

// messageText sanitizes each line of text with display.Source for safe display
// while preserving newlines.
func messageText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = display.Source(line)
	}
	return strings.Join(lines, "\n")
}

// record snapshots the active job's in-memory summary, modules, events, skips,
// and checkpoint as a runRecord.
func (j *aiJobs) record() runRecord {
	r := runRecord{Job: j.summary, runDetail: runDetail{Events: j.events, Skips: j.skips, Checkpoint: j.resume}}
	r.Job.webAIJob = j.latest
	for _, name := range j.order {
		r.Modules = append(r.Modules, j.modules[name])
	}
	return r
}

// checkpoint persists the active run record to disk at most once per second
// unless force is true. Callers must hold j.mu; only this worker owns its run file.
func (j *aiJobs) checkpoint(force bool) {
	if j.store == nil || !force && time.Since(j.lastSave) < time.Second {
		return
	}
	j.lastSave = time.Now()
	j.saveErr = (runStore{}).write(j.store, j.record())
	if j.saveErr != nil {
		loggerOrDiscard(j.log).Debug("save run checkpoint failed", slog.String("run_id", j.latest.ID), slog.String("error", display.Text(j.saveErr.Error())))
	}
}

// lock acquires the per-run lock file for id under root and returns an unlock function.
func (runStore) lock(root *os.Root, id string) (func(), error) {
	return lockRunFile(root, id+".lock")
}

// createLive reserves the ID, publishes the initial snapshot, and returns a
// release function that must be called when the live worker finishes. On
// kernel-locked platforms the OS lock is held for the worker's lifetime.
func (s runStore) createLive(root *os.Root, record runRecord) (func(), error) {
	return s.createRun(root, record, true)
}

// createRun atomically creates a new run snapshot under root and, when claim is
// true, retains live ownership of the run until the returned release function is called.
func (s runStore) createRun(root *os.Root, record runRecord, claim bool) (func(), error) {
	unlock, err := s.lock(root, record.Job.ID)
	if err != nil {
		return nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			unlock()
		}
	}()
	if _, err := root.Lstat(record.Job.ID + ".json"); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return nil, fs.ErrExist
		}
		return nil, err
	}
	if claim && !runLockKernelManaged {
		s.markLive(root, record.Job.ID)
	}
	if err := s.write(root, record); err != nil {
		if claim && !runLockKernelManaged {
			s.unmarkLive(root, record.Job.ID)
		}
		return nil, err
	}
	if !claim {
		return nil, nil
	}
	var once sync.Once
	if runLockKernelManaged {
		keepLock = true
		return func() { once.Do(unlock) }, nil
	}
	return func() { once.Do(func() { s.unmarkLive(root, record.Job.ID) }) }, nil
}

// write atomically persists record to <id>.json under root as two sequential
// JSON objects (summary followed by detail) via a temporary file rename.
func (runStore) write(root *os.Root, record runRecord) error {
	name := record.Job.ID
	tmp := name + "." + rand.Text() + ".tmp"
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	enc := json.NewEncoder(f)
	err = enc.Encode(record.Job)
	if err == nil {
		err = enc.Encode(record.runDetail)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name+".json")
}

// resumeModel reports the model ID that continuing this run will request.
func (r *runRecord) resumeModel() string {
	if r.Checkpoint != nil && r.Checkpoint.Model != "" {
		return r.Checkpoint.Model
	}
	return r.Job.Model
}

// since prepares r for an API response by populating continuation metadata,
// clearing internal checkpoint data, and slicing Events from offset after.
func (r *runRecord) since(after int) {
	r.RetryModules = r.Checkpoint == nil && r.Job.Scope != "file"
	// Continue reuses the requested ID, which can differ from the model
	// reported by the last batch. Keep that attribution in the run history.
	r.ResumeModel = r.resumeModel()
	if r.Job.Model == "" {
		r.Job.Model = r.ResumeModel
	}
	r.Checkpoint = nil
	if after <= len(r.Events) {
		r.Events = r.Events[after:]
		r.Offset = after
	}
}

// read loads run id from root, optionally decoding its detail record, without
// assuming the run lock is held.
func (s runStore) read(root *os.Root, id string, detail bool) (runRecord, error) {
	return s.readRecord(root, id, detail, false)
}

// readUnderLock loads run id from root while the caller already holds its run lock.
func (s runStore) readUnderLock(root *os.Root, id string, detail bool) (runRecord, error) {
	return s.readRecord(root, id, detail, true)
}

// readRecord decodes run id from <id>.json, verifies its embedded ID, recovers
// interrupted status for dead workers, and optionally decodes runDetail.
func (s runStore) readRecord(root *os.Root, id string, detail, underLock bool) (runRecord, error) {
	var r runRecord
	f, err := root.Open(id + ".json")
	if err != nil {
		return r, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	if err = dec.Decode(&r.Job); err != nil {
		return r, err
	}
	if r.Job.ID != id {
		return r, fs.ErrInvalid
	}
	s.recoverState(&r.Job, root, underLock)
	if detail {
		err = dec.Decode(&r.runDetail)
		if r.Job.State == "interrupted" {
			for i, m := range r.Modules {
				if m.State == "running" || m.State == "canceling" || m.State == "queued" {
					r.Modules[i].State = "interrupted"
				}
			}
		}
	}
	return r, err
}

// list returns summaries for all valid run files in root, ordered newest first.
func (s runStore) list(root *os.Root) ([]runSummary, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	runs := []runSummary{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || !jobIDPattern.MatchString(id) {
			continue
		}
		r, readErr := s.read(root, id, false)
		if readErr != nil {
			continue
		}
		runs = append(runs, r.Job)
	}
	slices.SortFunc(runs, func(a, b runSummary) int { return cmp.Or(b.Started.Compare(a.Started), cmp.Compare(a.ID, b.ID)) })
	return runs, err
}

// serveRuns handles GET /api/ai-runs, returning either all saved run summaries
// or the detailed record (live when active, otherwise persisted) for a given id.
func (a *webAPI) serveRuns(w http.ResponseWriter, req *http.Request) {
	id := req.URL.Query().Get("id")
	if id != "" && !jobIDPattern.MatchString(id) {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid run ID")})
		return
	}
	after, err := strconv.Atoi(cmp.Or(req.URL.Query().Get("after"), "0"))
	if err != nil || after < 0 {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("invalid activity offset")})
		return
	}
	store := a.runStore()
	root, err := store.open(false)
	if errors.Is(err, fs.ErrNotExist) {
		if id != "" {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("run not found")})
			return
		}
		webJSON(w, []runSummary{}, nil)
		return
	}
	if err != nil {
		webJSON(w, nil, err)
		return
	}
	defer root.Close()
	if id != "" {
		j := &a.shared.jobs
		j.mu.Lock()
		if id == j.latest.ID && (!j.latest.Done || j.saveErr != nil) {
			// Serialize while holding the lock so subsequent appends cannot
			// race the encoder. Write to the network after releasing the lock.
			record := j.record()
			record.since(after)
			if req.URL.Query().Get("conversation") == "1" {
				record.Draft = messageText(string(j.draft))
			}
			if j.saveErr != nil {
				record.Warning = "Could not save run history: " + j.saveErr.Error()
			}
			body, err := json.Marshal(record)
			j.mu.Unlock()
			webJSON(w, json.RawMessage(body), err)
			return
		}
		j.mu.Unlock()
		r, err := store.read(root, id, true)
		r.since(after)
		if errors.Is(err, fs.ErrNotExist) {
			err = webError{http.StatusNotFound, errors.New("run not found")}
		}
		webJSON(w, r, err)
		return
	}
	runs, err := store.list(root)
	webJSON(w, runs, err)
}
