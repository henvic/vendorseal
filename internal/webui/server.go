// Package webui serves a dependency review in a local browser.
package webui

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// webAssets holds the embedded static web UI files served under /_vendorseal/ and /_open.
//
//go:embed static/open.html static/open.js static/style.css static/routes.js static/state.js static/dom.js static/api.js static/models.js static/export.js static/scanners.js static/sidebar.js static/annotations.js static/modules.js static/agents.js static/fileview.js static/findings.js static/app.js static/vendorseal.svg static/favicon.ico
var webAssets embed.FS

// webShell is the HTML shell served directly for UI routes so reviewed files
// named index.html remain valid deep links.
//
//go:embed static/index.html
var webShell string

// webClientGrace is the grace period allowed for HTTP response writes and server
// shutdown draining.
const webClientGrace = 10 * time.Second

// Options configures how Server opens the review and reports its address.
type Options struct {
	Base            string // label shown for the base revision, defaulting to HEAD
	Range           string // Git revision range (<base>..<target> or <base>...<target>)
	Module          string // restrict the file catalog to this dependency module
	Target          string // Go analysis target GOOS/GOARCH (default: remembered per-project or host)
	Port            int    // zero lets the operating system choose an available port
	NoBrowser       bool   // skip launching the browser
	SkipCapslock    bool   // skip Capslock capability analysis
	SkipGovulncheck bool   // skip govulncheck vulnerability scanning

	Env       review.Env        // process environment for Git, Go, and scanner lookups
	GovulnDB  string            // optional GOVULNDB database URL or path passed to govulncheck
	ConfigDir string            // OS user configuration directory; empty disables persistence
	CacheDir  string            // OS user cache directory; empty disables persistence
	AI        *ai.Client        // AI provider client; nil defaults to a zero-value ai.Client
	Transport http.RoundTripper // outbound HTTP transport for release checks; nil defaults to http.DefaultTransport
	Logger    *slog.Logger      // optional structured debug logger; nil discards logs

	Stdout, Stderr io.Writer // default to the corresponding process streams
}

// Server owns a local Vendorseal HTTP review server, its active review
// session, and its background preparation and browser workers.
type Server struct {
	startDir         string
	reviewOpts       review.Options
	opts             Options
	aiClient         *ai.Client
	log              *slog.Logger
	activeRuns       *activeRuns
	project          *review.Project
	initialTarget    review.Target
	supportedTargets []review.Target
	access           *webAccess
	listener         net.Listener
	host             string

	compMu         sync.Mutex // guards lastComparison
	lastComparison review.Comparison

	mu      sync.Mutex // guards lifecycle fields below
	started bool
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewServer validates the reviewed project, resolves the initial analysis
// target, and binds the local loopback listener without starting the server.
func NewServer(ctx context.Context, dir string, opts Options) (*Server, error) {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	aiClient := opts.AI
	if aiClient == nil {
		aiClient = &ai.Client{}
	}
	logger := loggerOrDiscard(opts.Logger)
	startDir, err := tool.PhysicalDir(cmp.Or(dir, "."))
	if err != nil {
		return nil, err
	}
	reviewOpts := review.Options{Base: opts.Base, Range: opts.Range, Env: opts.Env}
	project, err := review.Locate(ctx, startDir, reviewOpts)
	if err != nil {
		return nil, err
	}
	var initialTarget review.Target
	var supportedTargets []review.Target
	if opts.Target != "" {
		initialTarget, supportedTargets, err = project.ValidateTarget(ctx, opts.Target)
		if err != nil {
			return nil, err
		}
	} else {
		supportedTargets, _ = project.SupportedTargets(ctx)
		initialTarget = review.HostTarget()
		checklist := reviewChecklist{userDir: opts.ConfigDir, repo: cmp.Or(project.RepoRoot(), project.Dir), project: project.Dir}
		if saved, ok := checklist.loadTarget(); ok && (len(supportedTargets) == 0 || slices.Contains(supportedTargets, saved)) {
			initialTarget = saved
		}
	}
	name := project.ProjectName(ctx)
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.Port)))
	if err != nil {
		return nil, fmt.Errorf("open local review server: %w", err)
	}
	host := listener.Addr().String()
	access := newWebAccess(display.Text(name))
	access.rangeMode = opts.Range != ""
	return &Server{
		startDir:         startDir,
		reviewOpts:       reviewOpts,
		opts:             opts,
		aiClient:         aiClient,
		log:              logger,
		activeRuns:       &activeRuns{},
		project:          project,
		initialTarget:    initialTarget,
		supportedTargets: supportedTargets,
		access:           access,
		listener:         listener,
		host:             host,
		lastComparison:   project.Comparison(),
		done:             make(chan struct{}),
	}, nil
}

// Addr returns the bound loopback host:port address.
func (s *Server) Addr() string {
	return s.host
}

// URL returns the private browser launch URL for this server.
func (s *Server) URL() string {
	return "http://" + s.host + s.access.launchLink()
}

// Run serves the review until ctx is canceled, Shutdown is called, or the
// HTTP server exits.
func (s *Server) Run(ctx context.Context) (err error) {
	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		cancel()
		return nil
	}
	if s.started {
		s.mu.Unlock()
		cancel()
		return errors.New("review server already started")
	}
	s.started = true
	s.cancel = cancel
	s.mu.Unlock()

	defer func() {
		cancel()
		if closeErr := s.listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			s.log.Debug("listener close failed", slog.String("error", display.Text(closeErr.Error())))
		}
		close(s.done)
	}()

	var session *webSession
	session = newWebSession(func(ctx context.Context) (*webAPI, error) {
		return s.openSnapshot(ctx, session, nil, nil)
	})
	session.log = s.log
	session.setTarget(s.initialTarget)
	session.setSupported(s.supportedTargets)
	// Cancel session tasks before canceling serveWeb's BaseContext so request-
	// attached handlers observe a.tasks.stopping() before r.Context() cancels.
	webCtx, cancelWeb := context.WithCancel(context.WithoutCancel(ctx))
	stopSession := context.AfterFunc(runCtx, func() {
		session.stop()
		cancelWeb()
	})
	handler := webHandler(session, s.host, s.access)
	var workers sync.WaitGroup
	var serverErr error
	defer func() {
		cancel()
		stopSession()
		session.stop()
		cancelWeb()
		workers.Wait()
		closeErr := session.Close()
		err = errors.Join(err, serverErr, closeErr)
		if err != nil {
			s.log.Debug("review server stopped with error", slog.String("error", display.Text(err.Error())))
		} else {
			s.log.Debug("review server stopped", slog.String("addr", s.host))
		}
	}()

	// A manually opened URL remains a signal that the review is ready.
	if s.opts.NoBrowser {
		if err := s.prepare(runCtx, session, s.project); err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			return err
		}
	} else {
		s.access.progress(review.PreparingBase)
	}
	launchURL := s.URL()
	s.log.Debug("review server listening",
		slog.String("addr", s.host),
		slog.String("target", s.initialTarget.String()),
		slog.Bool("no_browser", s.opts.NoBrowser),
	)
	if _, err := fmt.Fprintln(s.opts.Stdout, launchURL); err != nil {
		return err
	}
	if !s.opts.NoBrowser {
		fmt.Fprintln(s.opts.Stderr, "Opening browser…")
	}
	fmt.Fprintln(s.opts.Stderr, "Press Ctrl+C to stop the review server.")
	workers.Go(func() {
		serverErr = serveWeb(webCtx, s.listener, handler, webClientGrace)
		cancel()
	})
	if !s.opts.NoBrowser {
		var stderrMu sync.Mutex
		workers.Go(func() {
			if err := openBrowser(runCtx, s.project.SearchPath(), launchURL); err != nil && runCtx.Err() == nil {
				stderrMu.Lock()
				defer stderrMu.Unlock()
				fmt.Fprintf(s.opts.Stderr, "Could not open a browser (%s). Open the launch URL manually.\n", display.Text(err.Error()))
			}
		})
		for located := s.project; ; located = nil { // Re-discover the project and resolve refs on retry.
			err := s.prepare(runCtx, session, located)
			if err == nil {
				break
			}
			if runCtx.Err() != nil {
				return nil
			}
			s.compMu.Lock()
			comp := s.lastComparison
			s.compMu.Unlock()
			failure := describeFailure(s.access.loading.Load().stage, comp, err)
			stderrMu.Lock()
			fmt.Fprintln(s.opts.Stderr, failure.issue.message())
			stderrMu.Unlock()
			s.access.loading.Store(failure)
			select {
			case <-runCtx.Done():
				return nil
			case <-failure.retry:
			}
		}
	}
	<-runCtx.Done()
	return nil
}

// Shutdown stops the server and waits for Run to finish draining, or until ctx
// is canceled. Calling Shutdown before Run closes the listener cleanly.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		alreadyStopped := s.stopped
		s.stopped = true
		s.mu.Unlock()
		if !alreadyStopped {
			err := s.listener.Close()
			close(s.done)
			return err
		}
		select {
		case <-s.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// openSnapshot locates (if needed) and opens a review.Session snapshot,
// wrapping it in a webAPI configured for the server.
func (s *Server) openSnapshot(ctx context.Context, session *webSession, located *review.Project, progress func(review.Stage)) (*webAPI, error) {
	if located == nil {
		var err error
		located, err = review.Locate(ctx, s.startDir, s.reviewOpts)
		if err != nil {
			return nil, err
		}
	}
	s.compMu.Lock()
	s.lastComparison = located.Comparison()
	s.compMu.Unlock()
	r, err := located.Open(ctx, true, progress)
	if err != nil {
		return nil, err
	}
	supported := session.supported()
	if len(supported) == 0 {
		if list, listErr := r.SupportedTargets(ctx); listErr == nil && len(list) > 0 {
			supported = list
			session.setSupported(supported)
		}
	}
	projectName := located.ProjectName(ctx)
	if err := ctx.Err(); err != nil {
		_ = r.Close()
		return nil, err
	}
	api := openWebAPI(ctx, r, apiConfig{
		project:          projectName,
		base:             s.opts.Base,
		module:           s.opts.Module,
		skipCapslock:     s.opts.SkipCapslock,
		skipGovulncheck:  s.opts.SkipGovulncheck,
		govulnDB:         s.opts.GovulnDB,
		target:           session.target(),
		supportedTargets: supported,
		configDir:        s.opts.ConfigDir,
		cacheDir:         s.opts.CacheDir,
		aiClient:         s.aiClient,
		transport:        s.opts.Transport,
		logger:           s.log,
		activeRuns:       s.activeRuns,
	})
	if err := ctx.Err(); err != nil {
		_ = api.shared.release()
		return nil, err
	}
	return api, nil
}

// prepare loads the initial review snapshot into session, starts background
// scans, and clears the startup loading state.
func (s *Server) prepare(ctx context.Context, session *webSession, located *review.Project) error {
	if err := session.openInitial(ctx, func(ctx context.Context) (*webAPI, error) {
		return s.openSnapshot(ctx, session, located, s.access.progress)
	}); err != nil {
		return err
	}
	session.startBackgroundScans()
	s.access.loading.Store(nil)
	return nil
}

// Run validates the project before launching the browser, then serves the
// comparison until ctx is canceled or the server exits.
func Run(ctx context.Context, dir string, opts Options) error {
	srv, err := NewServer(ctx, dir, opts)
	if err != nil {
		return err
	}
	return srv.Run(ctx)
}

// serveWeb runs an http.Server on listener until ctx is canceled, then drains
// active handlers before returning.
func serveWeb(ctx context.Context, listener net.Listener, handler http.Handler, grace time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	var activeMu sync.Mutex
	var activeClosed bool
	var active sync.WaitGroup
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			activeMu.Lock()
			if activeClosed || ctx.Err() != nil {
				activeMu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			active.Add(1)
			activeMu.Unlock()
			defer active.Done()
			handler.ServeHTTP(w, r)
		}),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       time.Minute,
	}
	stopped := make(chan error, 1)
	go func() {
		<-ctx.Done()
		drain, stop := context.WithTimeout(context.Background(), grace)
		defer stop()
		err := server.Shutdown(drain)
		if errors.Is(err, context.DeadlineExceeded) {
			err = server.Close() // Unblock client reads and writes.
		}
		stopped <- err
	}()
	err := server.Serve(listener)
	cancel()
	shutdownErr := <-stopped
	// Close releases sockets before their handlers finish. Keep the review
	// alive until every handler admitted before cancellation has returned.
	activeMu.Lock()
	activeClosed = true
	activeMu.Unlock()
	active.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return shutdownErr
	}
	return errors.Join(err, shutdownErr)
}

// openBrowser launches the OS default web browser to open url.
func openBrowser(ctx context.Context, path tool.Path, url string) error {
	name, args := "xdg-open", []string{url}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", url}
	}
	cmd, err := path.HelperCommand(ctx, name, args...)
	if err != nil {
		return err
	}
	return cmd.Run()
}

// pauseWriteDeadline clears the HTTP write deadline so slow local work can
// finish, returning a callback that restores a bounded write deadline.
func pauseWriteDeadline(w http.ResponseWriter) func() {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	return func() { _ = controller.SetWriteDeadline(time.Now().Add(webClientGrace)) }
}

// webAccess holds the per-server project route prefix, API bearer token, launch
// ticket, and startup loading progress. Pages capture its bearer once at load
// time so an older tab cannot adopt a newly authorized review that reused the
// same port.
type webAccess struct {
	project, token, ticket string
	rangeMode              bool
	loading                atomic.Pointer[launchProgress]
}

// launchProgress tracks the current startup preparation stage, any recoverable
// launchIssue, and its retry channel.
type launchProgress struct {
	stage review.Stage
	issue *launchIssue
	retry chan struct{}
}

// progress updates the startup loading stage reported to waiting browser tabs.
func (a *webAccess) progress(stage review.Stage) {
	a.loading.Store(&launchProgress{stage: stage})
}

// newWebAccess creates a webAccess with a sanitized URL prefix for project and
// fresh random bearer and launch tokens.
func newWebAccess(project string) *webAccess {
	parts := strings.Split(project, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			project = "project"
			break
		}
	}
	if parts[0] == "_vendorseal" || project == "_open" || project == "favicon.ico" {
		project = "project/" + project
	}
	return &webAccess{project: (&url.URL{Path: "/" + project}).EscapedPath(), token: rand.Text(), ticket: rand.Text()}
}

// launchLink returns the relative browser launch path containing the launch ticket fragment.
func (a *webAccess) launchLink() string {
	return "/_open#" + a.ticket
}

// validLaunch reports whether header matches the server's launch ticket bearer
// token in constant time.
func (a *webAccess) validLaunch(header string) bool {
	return a.ticket != "" && subtle.ConstantTimeCompare([]byte(header), []byte("Bearer "+a.ticket)) == 1
}

// page reports whether path is a valid deep-linked UI page under this server's
// project prefix.
func (a *webAccess) page(path string) bool {
	route, ok := strings.CutPrefix(path, a.project+"/")
	if !ok {
		return false
	}
	panel, _, nested := strings.Cut(route, "/")
	switch panel {
	case "vendor", "files", "modules", "agents":
		return true
	case "findings":
		return !nested
	default:
		return false
	}
}

// webHandler constructs the root HTTP handler enforcing loopback host, origin,
// security headers, bearer auth, static assets, and SPA routing.
func webHandler(apiHandler http.Handler, host string, access *webAccess) http.Handler {
	protected := http.StripPrefix("/_vendorseal", apiHandler)
	mux := http.NewServeMux()
	for route, name := range map[string]string{
		"/_open":                      "open.html",
		"/_vendorseal/open.js":        "open.js",
		"/_vendorseal/style.css":      "style.css",
		"/_vendorseal/routes.js":      "routes.js",
		"/_vendorseal/state.js":       "state.js",
		"/_vendorseal/dom.js":         "dom.js",
		"/_vendorseal/api.js":         "api.js",
		"/_vendorseal/models.js":      "models.js",
		"/_vendorseal/export.js":      "export.js",
		"/_vendorseal/scanners.js":    "scanners.js",
		"/_vendorseal/sidebar.js":     "sidebar.js",
		"/_vendorseal/annotations.js": "annotations.js",
		"/_vendorseal/modules.js":     "modules.js",
		"/_vendorseal/agents.js":      "agents.js",
		"/_vendorseal/fileview.js":    "fileview.js",
		"/_vendorseal/findings.js":    "findings.js",
		"/_vendorseal/app.js":         "app.js",
		"/_vendorseal/favicon.svg":    "vendorseal.svg",
		"/favicon.ico":                "favicon.ico",
	} {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, webAssets, "static/"+name)
		})
	}
	mux.HandleFunc("POST /_vendorseal/open", func(w http.ResponseWriter, r *http.Request) {
		if !access.validLaunch(r.Header.Get("Authorization")) {
			webJSON(w, nil, webError{http.StatusUnauthorized, errors.New("use the launch link printed by the currently running vendorseal web server")})
			return
		}
		pending := access.loading.Load()
		if pending != nil && pending.issue != nil && r.URL.Query().Get("retry") == pending.issue.Retry {
			// Only one tab can restart this attempt. Older buttons simply
			// pick up the latest progress, even after another failure.
			if access.loading.CompareAndSwap(pending, &launchProgress{stage: "locate"}) {
				close(pending.retry)
			}
			pending = access.loading.Load()
		}
		if pending != nil {
			result := map[string]any{"project": access.project, "stage": string(pending.stage)}
			if access.rangeMode {
				result["rangeMode"] = true
			}
			if pending.issue != nil {
				result["issue"] = pending.issue
			}
			webJSON(w, result, nil)
			return
		}
		webJSON(w, map[string]string{"token": access.token, "project": access.project}, nil)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != host {
			http.NotFound(w, r)
			return
		}
		path := r.URL.EscapedPath()
		projectRoot := path == access.project || path == access.project+"/"
		page := access.page(path)
		publicNavigation := r.Method == http.MethodGet && (projectRoot || page || r.URL.Path == "/_open") &&
			r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" && !publicNavigation {
			http.Error(w, "This action must be requested from the local review.", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != "http://"+host {
			http.Error(w, "This action must be requested from the local review.", http.StatusForbidden)
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/_vendorseal/api/"):
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+access.token)) != 1 {
				webJSON(w, nil, webError{http.StatusUnauthorized, errors.New("this tab does not have access to the running review; open its launch link, then reload this tab")})
				return
			}
			if r.URL.Path == "/_vendorseal/api/launch-link" {
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					webJSON(w, nil, webError{http.StatusMethodNotAllowed, errors.New("method not allowed")})
					return
				}
				webJSON(w, map[string]string{"path": access.launchLink()}, nil)
				return
			}
			protected.ServeHTTP(w, r)
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && projectRoot:
			http.Redirect(w, r, access.project+"/modules", http.StatusFound)
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && page:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, webShell)
			}
		default:
			mux.ServeHTTP(w, r)
		}
	})
}
