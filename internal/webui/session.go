package webui

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// release decrements the sharedReview reference count and closes the underlying
// review.Session when the last target drains.
func (sr *sharedReview) release() error {
	if sr.refs.Add(-1) == 0 {
		return sr.review.Close()
	}
	return nil
}

// activeSession represents one live review snapshot along with its HTTP mux
// and in-flight request tracker.
type activeSession struct {
	revision   int64
	comparison int64
	api        *webAPI
	mux        *http.ServeMux
	refs       sync.WaitGroup // in-flight HTTP requests dispatched to this snapshot
	closed     chan struct{}
	closeErr   error
}

// setSessionHeaders writes the current snapshot revision and comparison sequence headers to w.
func setSessionHeaders(w http.ResponseWriter, rev, comp int64) {
	w.Header().Set("X-Vendorseal-Revision", strconv.FormatInt(rev, 10))
	w.Header().Set("X-Vendorseal-Comparison", strconv.FormatInt(comp, 10))
}

// webSession serves the active review snapshot and atomically swaps in a fresh
// one on POST /api/reload or POST /api/target while draining in-flight handlers
// and background scans.
type webSession struct {
	open func(ctx context.Context) (*webAPI, error)
	log  *slog.Logger

	reloadMu  sync.Mutex // serializes reloads and target switches; TryLock rejects overlap
	lifecycle taskScope  // stopped on shutdown to cancel in-flight snapshot loads

	mu               sync.RWMutex
	revision         int64
	comparison       int64
	activeTarget     review.Target
	supportedTargets []review.Target
	current          *activeSession
	closing          map[*activeSession]struct{}
	closed           bool
}

// newWebSession creates a webSession that opens review snapshots with open.
func newWebSession(open func(ctx context.Context) (*webAPI, error)) *webSession {
	return &webSession{open: open, activeTarget: review.HostTarget()}
}

// stop cancels any in-flight snapshot loads and stops the active snapshot's
// background tasks so shutdown unblocks promptly before Close drains.
func (s *webSession) stop() {
	s.lifecycle.stop()
	s.mu.RLock()
	cur := s.current
	s.mu.RUnlock()
	if cur != nil {
		cur.api.tasks.stop()
	}
}

// logger returns the session logger, falling back to a discarding logger.
func (s *webSession) logger() *slog.Logger {
	return loggerOrDiscard(s.log)
}

// target returns the normalized active GOOS/GOARCH analysis target.
func (s *webSession) target() review.Target {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeTarget.Normalize()
}

// setTarget stores the normalized active analysis target.
func (s *webSession) setTarget(t review.Target) {
	s.mu.Lock()
	s.activeTarget = t.Normalize()
	s.mu.Unlock()
}

// supported returns a copy of the cached list of supported analysis targets.
func (s *webSession) supported() []review.Target {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.supportedTargets)
}

// setSupported replaces the cached list of supported analysis targets.
func (s *webSession) setSupported(targets []review.Target) {
	s.mu.Lock()
	s.supportedTargets = slices.Clone(targets)
	s.mu.Unlock()
}

// wrap binds api's routes to a new ServeMux and packages it into an activeSession.
func (s *webSession) wrap(api *webAPI) *activeSession {
	mux := http.NewServeMux()
	api.routes(mux)
	return &activeSession{
		api:    api,
		mux:    mux,
		closed: make(chan struct{}),
	}
}

// openInitial loads the first review snapshot without starting background scans yet.
func (s *webSession) openInitial(ctx context.Context, open func(ctx context.Context) (*webAPI, error)) error {
	loadCtx, loadCancel := s.lifecycle.deriveCancel(ctx)
	defer loadCancel()
	api, err := open(loadCtx)
	if err != nil {
		return err
	}
	next := s.wrap(api)
	s.mu.Lock()
	if s.closed || s.lifecycle.stopping() {
		s.mu.Unlock()
		api.tasks.stop()
		api.tasks.wait()
		_ = api.shared.release()
		return context.Canceled
	}
	s.revision++
	s.comparison++
	next.revision = s.revision
	next.comparison = s.comparison
	s.activeTarget = api.target.Normalize()
	s.current = next
	s.mu.Unlock()
	return nil
}

// startBackgroundScans starts background scanners on the currently active snapshot, if any.
func (s *webSession) startBackgroundScans() {
	s.mu.RLock()
	cur := s.current
	if cur != nil {
		cur.refs.Add(1)
	}
	s.mu.RUnlock()
	if cur == nil {
		return
	}
	defer cur.refs.Done()
	cur.api.startBackgroundScans()
}

// ServeHTTP dispatches POST /api/reload, POST /api/target, and all other API
// requests to the active snapshot.
func (s *webSession) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/reload":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			webJSON(w, nil, webError{http.StatusMethodNotAllowed, errors.New("method not allowed")})
			return
		}
		s.serveReload(w, r)
		return
	case "/api/target":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			webJSON(w, nil, webError{http.StatusMethodNotAllowed, errors.New("method not allowed")})
			return
		}
		s.serveTarget(w, r)
		return
	}
	s.serveAPI(w, r)
}

// serveAPI forwards an API request to the active snapshot while holding a
// reference and checking comparison-version preconditions on writes.
func (s *webSession) serveAPI(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cur := s.current
	if cur != nil {
		cur.refs.Add(1)
	}
	s.mu.RUnlock()
	if cur == nil {
		webJSON(w, nil, webError{http.StatusServiceUnavailable, errors.New("review is still loading")})
		return
	}
	defer cur.refs.Done()
	setSessionHeaders(w, cur.revision, cur.comparison)
	if r.Method == http.MethodPost {
		switch r.URL.Path {
		case "/api/reviewed", "/api/notes", "/api/ai-review":
			if expected := r.Header.Get("X-Vendorseal-Comparison"); expected != "" && expected != strconv.FormatInt(cur.comparison, 10) {
				webJSON(w, nil, webError{http.StatusConflict, errors.New("the review comparison changed; reload to continue")})
				return
			}
		}
	}
	cur.mux.ServeHTTP(w, r)
}

// serveReload handles POST /api/reload, opening a fresh comparison snapshot
// and atomically replacing the active one.
func (s *webSession) serveReload(w http.ResponseWriter, r *http.Request) {
	if !s.reloadMu.TryLock() {
		webJSON(w, nil, webError{http.StatusConflict, errors.New("a reload is already in progress")})
		return
	}
	defer s.reloadMu.Unlock()

	s.mu.RLock()
	cur := s.current
	if cur != nil {
		cur.refs.Add(1)
	}
	s.mu.RUnlock()
	if cur == nil {
		webJSON(w, nil, webError{http.StatusServiceUnavailable, errors.New("review is still loading")})
		return
	}

	// Refuse reload while an AI review is active, and prevent a new AI review
	// from starting on the old snapshot while the fresh snapshot is built.
	select {
	case cur.api.aiBusy <- struct{}{}:
		cur.api.reloading.Store(true)
	default:
		cur.refs.Done()
		webJSON(w, nil, webError{http.StatusConflict, errors.New("cancel the running AI review before reloading")})
		return
	}

	resume := pauseWriteDeadline(w)
	defer resume()

	loadCtx, loadCancel := s.lifecycle.deriveCancel(r.Context())
	api, err := s.open(loadCtx)
	loadCancel()
	if err == nil && r.Context().Err() != nil {
		err = r.Context().Err()
		api.tasks.stop()
		api.tasks.wait()
		_ = api.shared.release()
	}
	if err != nil {
		cur.api.reloading.Store(false)
		<-cur.api.aiBusy
		cur.refs.Done()
		resume()
		webJSON(w, nil, err)
		return
	}

	next := s.wrap(api)
	resume()
	if !s.swapAndDrain(w, cur, next, false) {
		return
	}
	webJSON(w, map[string]any{"ok": true, "revision": next.revision, "comparison": next.comparison}, nil)
}

// serveTarget handles POST /api/target, validating the requested GOOS/GOARCH
// target, switching the active snapshot, and saving the preference.
func (s *webSession) serveTarget(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target string `json:"target"`
	}
	if err := readWebJSON(w, r, 4<<10, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	target, err := review.ParseTarget(strings.TrimSpace(req.Target))
	if err != nil {
		webJSON(w, nil, webError{http.StatusBadRequest, err})
		return
	}
	if !s.reloadMu.TryLock() {
		webJSON(w, nil, webError{http.StatusConflict, errors.New("a reload is already in progress")})
		return
	}
	defer s.reloadMu.Unlock()

	s.mu.RLock()
	cur := s.current
	if cur != nil {
		cur.refs.Add(1)
	}
	s.mu.RUnlock()
	if cur == nil {
		webJSON(w, nil, webError{http.StatusServiceUnavailable, errors.New("review is still loading")})
		return
	}

	supported := cur.api.supportedTargets
	if len(supported) > 0 {
		if !slices.Contains(supported, target) {
			cur.refs.Done()
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("unsupported analysis target " + target.String())})
			return
		}
	} else {
		var err error
		if target, supported, err = cur.api.shared.review.ValidateTarget(r.Context(), target.String()); err != nil {
			cur.refs.Done()
			status := http.StatusInternalServerError
			if errors.Is(err, review.ErrInvalidTarget) {
				status = http.StatusBadRequest
			}
			webJSON(w, nil, webError{status, err})
			return
		}
	}

	if cur.api.target.Normalize() == target {
		rev, comp := cur.revision, cur.comparison
		cur.refs.Done()
		setSessionHeaders(w, rev, comp)
		webJSON(w, map[string]any{"ok": true, "revision": rev, "comparison": comp, "target": target.String()}, nil)
		return
	}

	select {
	case cur.api.aiBusy <- struct{}{}:
		cur.api.reloading.Store(true)
	default:
		cur.refs.Done()
		webJSON(w, nil, webError{http.StatusConflict, errors.New("cancel the running AI review before changing the analysis target")})
		return
	}

	api := cur.api.cloneForTarget(target)
	if len(api.supportedTargets) == 0 && len(supported) > 0 {
		s.setSupported(supported)
		api.supportedTargets = supported
		labels := make([]string, 0, len(supported))
		for _, t := range supported {
			labels = append(labels, t.String())
		}
		api.index.SupportedTargets = labels
	}

	next := s.wrap(api)
	if !s.swapAndDrain(w, cur, next, true) {
		return
	}
	result := map[string]any{"ok": true, "revision": next.revision, "comparison": next.comparison, "target": target.String()}
	if err := api.shared.checklist.saveTarget(target); err != nil {
		result["warning"] = "Could not save this target. The change applies only to this session."
	}
	webJSON(w, result, nil)
}

// swapAndDrain atomically installs next as the current snapshot, starts its
// background scans, and asynchronously cancels and drains cur.
func (s *webSession) swapAndDrain(w http.ResponseWriter, cur, next *activeSession, targetSwitch bool) bool {
	s.mu.Lock()
	if s.closed || s.lifecycle.stopping() {
		s.mu.Unlock()
		next.api.tasks.stop()
		next.api.tasks.wait()
		_ = next.api.shared.release()
		cur.api.reloading.Store(false)
		<-cur.api.aiBusy
		cur.refs.Done()
		webJSON(w, nil, webError{http.StatusServiceUnavailable, errors.New("review server is shutting down")})
		return false
	}
	s.revision++
	next.revision = s.revision
	next.refs.Add(1)
	if targetSwitch {
		s.activeTarget = next.api.target.Normalize()
	} else {
		s.comparison++
	}
	next.comparison = s.comparison
	prev := s.current
	s.current = next
	if s.closing == nil {
		s.closing = make(map[*activeSession]struct{})
	}
	s.closing[prev] = struct{}{}
	s.mu.Unlock()

	// Cancel the old snapshot's background scans immediately before launching new ones.
	s.logger().Debug("swapped review snapshot",
		slog.Bool("target_switch", targetSwitch),
		slog.Int64("revision", next.revision),
		slog.Int64("comparison", next.comparison),
		slog.String("target", next.api.target.String()),
	)
	prev.api.tasks.stop()
	prev.refs.Done()
	go func() {
		defer close(prev.closed)
		prev.refs.Wait()
		<-prev.api.aiBusy
		prev.api.tasks.wait()
		prev.closeErr = prev.api.shared.release()
		if prev.closeErr != nil {
			s.logger().Debug("retired snapshot close failed", slog.Int64("revision", prev.revision), slog.String("error", display.Text(prev.closeErr.Error())))
		}
		s.mu.Lock()
		delete(s.closing, prev)
		s.mu.Unlock()
	}()

	next.api.startBackgroundScans()
	next.refs.Done()
	setSessionHeaders(w, next.revision, next.comparison)
	return true
}

// Close cancels the active snapshot and waits for it and any retiring snapshots
// to finish draining and release resources.
func (s *webSession) Close() error {
	s.lifecycle.stop()
	s.mu.Lock()
	s.closed = true
	cur := s.current
	s.current = nil
	var draining []*activeSession
	for old := range s.closing {
		draining = append(draining, old)
	}
	s.mu.Unlock()
	var err error
	if cur != nil {
		cur.api.tasks.stop()
		cur.refs.Wait()
		cur.api.tasks.wait()
		err = errors.Join(err, cur.api.shared.release())
	}
	for _, old := range draining {
		<-old.closed
		err = errors.Join(err, old.closeErr)
	}
	return err
}
