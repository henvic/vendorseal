package webui

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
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

// The first JSON record is a small summary. Listing runs never needs to
// decode their module lists or activity streams.
type runSummary struct {
	webAIJob
	Started     time.Time `json:"started"`
	Ended       time.Time `json:"ended,omitzero"`
	FilePath    string    `json:"filePath,omitempty"`
	ModuleCount int       `json:"moduleCount"`
	PID         int       `json:"pid,omitempty"`
}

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

// Files maps each original comparison to whether its review or exclusion finished.
type runCheckpoint struct {
	MaxBatches   *int            `json:"maxBatches,omitempty"`
	Files        map[string]bool `json:"files"`
	Capabilities bool            `json:"capabilities,omitempty"`
	Model        string          `json:"model,omitempty"`
	PatchID      string          `json:"patchID,omitempty"`
}

type runDetail struct {
	Checkpoint *runCheckpoint `json:"checkpoint,omitempty"`
	Modules    []webAIJob     `json:"modules"`
	Skips      []webAISkip    `json:"skips,omitempty"`
	Events     []runEvent     `json:"events"`
}

type runRecord struct {
	Draft        string     `json:"draft,omitempty"`
	RetryModules bool       `json:"retryModules,omitempty"`
	Job          runSummary `json:"job"`
	Warning      string     `json:"warning,omitempty"`
	Offset       int        `json:"offset,omitempty"`
	runDetail
}

var runningHere sync.Map // IDs owned by live workers in this process.

// A second server for this project may still own the worker. Inspect the
// owner before presenting an unfinished checkpoint as an interrupted run.
func (s *runSummary) recoverState(root *os.Root) {
	if s.Done || s.PID == 0 {
		return
	}
	if s.PID == os.Getpid() {
		if _, live := runningHere.Load(root.Name() + "/" + s.ID); live {
			return
		}
	} else if processAlive(s.PID) {
		return
	}
	s.State, s.Done = "interrupted", true
}

func (j *aiJobs) event(message string) {
	j.events = append(j.events, runEvent{At: time.Now().UTC(), Text: message})
}

// Keep large message bodies out of the frequently rewritten checkpoints. A
// reference becomes visible to readers only after its private file is closed.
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
		event.Text = "Could not save this conversation message."
	} else {
		event.Message = key
	}
	j.events = append(j.events, event)
	j.checkpoint(false)
}

var messageKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9]{20,128}$`)

func (a *webAPI) serveRunMessage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	id, key := query.Get("id"), query.Get("message")
	if !jobIDPattern.MatchString(id) || !messageKeyPattern.MatchString(key) {
		webJSON(w, nil, webError{400, errors.New("invalid conversation message")})
		return
	}
	root, err := a.checklist.open("agent-runs", false)
	var body []byte
	if err == nil {
		defer root.Close()
		body, err = root.ReadFile(id + "." + key + ".message")
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = webError{404, errors.New("conversation message unavailable")}
	}
	w.Header().Set("Cache-Control", "no-store")
	webJSON(w, messageText(string(body)), err)
}

func messageText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = display.Source(line)
	}
	return strings.Join(lines, "\n")
}

func (j *aiJobs) record() runRecord {
	r := runRecord{Job: j.summary, runDetail: runDetail{Events: j.events, Skips: j.skips, Checkpoint: j.resume}}
	r.Job.webAIJob = j.latest
	for _, name := range j.order {
		r.Modules = append(r.Modules, j.modules[name])
	}
	return r
}

// All writer calls hold the job lock. Only this worker owns its run file.
func (j *aiJobs) checkpoint(force bool) {
	if j.store == nil || !force && time.Since(j.lastSave) < time.Second {
		return
	}
	j.lastSave = time.Now()
	j.saveErr = writeRun(j.store, j.record())
}

// Initial publication reserves the ID across web sessions. Once the first
// snapshot exists it also prevents a retry from overwriting an earlier run.
func createRun(root *os.Root, record runRecord) error {
	lock := record.Job.ID + ".lock"
	f, err := root.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(lock)
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := root.Lstat(record.Job.ID + ".json"); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return fs.ErrExist
		}
		return err
	}
	return writeRun(root, record)
}

func writeRun(root *os.Root, record runRecord) error {
	name := record.Job.ID
	tmp := name + ".tmp"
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

func (r *runRecord) since(after int) {
	r.RetryModules = r.Checkpoint == nil && r.Job.Scope != "file"
	r.Checkpoint = nil
	if after <= len(r.Events) {
		r.Events = r.Events[after:]
		r.Offset = after
	}
}

func readRun(root *os.Root, id string, detail bool) (runRecord, error) {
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
	r.Job.recoverState(root)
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

func (a *webAPI) serveRuns(w http.ResponseWriter, req *http.Request) {
	id := req.URL.Query().Get("id")
	if id != "" && !jobIDPattern.MatchString(id) {
		webJSON(w, nil, webError{400, errors.New("invalid run ID")})
		return
	}
	after, err := strconv.Atoi(cmp.Or(req.URL.Query().Get("after"), "0"))
	if err != nil || after < 0 {
		webJSON(w, nil, webError{400, errors.New("invalid activity offset")})
		return
	}
	root, err := a.checklist.open("agent-runs", false)
	if errors.Is(err, fs.ErrNotExist) {
		if id != "" {
			webJSON(w, nil, webError{404, errors.New("run not found")})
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
		j := &a.jobs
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
		r, err := readRun(root, id, true)
		r.since(after)
		if errors.Is(err, fs.ErrNotExist) {
			err = webError{404, errors.New("run not found")}
		}
		webJSON(w, r, err)
		return
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	runs := []runSummary{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || !jobIDPattern.MatchString(id) {
			continue
		}
		r, readErr := readRun(root, id, false)
		if readErr != nil {
			continue
		}
		runs = append(runs, r.Job)
	}
	slices.SortFunc(runs, func(a, b runSummary) int { return cmp.Or(b.Started.Compare(a.Started), cmp.Compare(a.ID, b.ID)) })
	webJSON(w, runs, err)
}
