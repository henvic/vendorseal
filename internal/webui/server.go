// Package webui serves a dependency review in a local browser.
package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

//go:embed static/open.html static/open.js static/style.css static/routes.js static/modules.js static/agents.js static/app.js static/vendorseal.svg static/favicon.ico
var webAssets embed.FS

// Serve the shell directly so reviewed files named index.html remain valid deep links.
//
//go:embed static/index.html
var webShell []byte

const webClientGrace = 10 * time.Second

// Options configures how Run opens the review and reports its address.
type Options struct {
	Base      string // label shown for the base revision, defaulting to HEAD
	Module    string // restrict the file catalog to this dependency module
	Port      int    // zero lets the operating system choose an available port
	NoBrowser bool   // skip launching the browser

	Stdout, Stderr io.Writer // default to the corresponding process streams
}

// Run serves an open session until ctx is canceled or the server exits.
// The caller owns r and can close it after Run returns.
func Run(ctx context.Context, r *review.Session, opts Options) error {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	ctx, cancel := context.WithCancel(ctx)
	api := newWebAPI(ctx, r, opts.Base, opts.Module)
	defer func() {
		cancel()
		api.workers.Wait()
	}()
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.Port)))
	if err != nil {
		return fmt.Errorf("open local review server: %w", err)
	}
	defer listener.Close()
	host := listener.Addr().String()
	access := newWebAccess(api.index.Project)
	url := "http://" + host + access.launchLink()
	if _, err := fmt.Fprintf(opts.Stdout, "Open %s\nPress Ctrl+C to stop the review server.\n", url); err != nil {
		return err
	}
	if !opts.NoBrowser {
		api.workers.Go(func() {
			if err := openBrowser(ctx, tool.SearchPath(r.RepoRoot()), url); err != nil && ctx.Err() == nil {
				fmt.Fprintf(opts.Stderr, "Could not open a browser (%s). Open the URL above.\n", display.Text(err.Error()))
			}
		})
	}
	return serveWeb(ctx, listener, webHandler(api, host, access), webClientGrace)
}

func serveWeb(ctx context.Context, listener net.Listener, handler http.Handler, grace time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.RWMutex
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			active.RLock()
			defer active.RUnlock()
			if ctx.Err() != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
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
	active.Lock()
	active.Unlock()
	if errors.Is(err, http.ErrServerClosed) {
		return shutdownErr
	}
	return errors.Join(err, shutdownErr)
}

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

// Allow slow local work to finish, then bound the response write.
func pauseWriteDeadline(w http.ResponseWriter) func() {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	return func() { _ = controller.SetWriteDeadline(time.Now().Add(webClientGrace)) }
}

// A listener owns one review. Pages capture its bearer once at load time so an
// older tab cannot adopt a newly authorized review that reused the same port.
type webAccess struct {
	project, token, ticket string
}

func newWebAccess(project string) *webAccess {
	parts := strings.Split(project, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			project = "project"
			break
		}
	}
	if parts[0] == "_vendorseal" {
		project = "project/" + project
	}
	return &webAccess{project: (&url.URL{Path: "/" + project}).EscapedPath(), token: rand.Text(), ticket: rand.Text()}
}

func (a *webAccess) launchLink() string {
	return "/_open#" + a.ticket
}

func (a *webAccess) validLaunch(header string) bool {
	return a.ticket != "" && subtle.ConstantTimeCompare([]byte(header), []byte("Bearer "+a.ticket)) == 1
}

func (a *webAccess) page(path string) bool {
	route, ok := strings.CutPrefix(path, a.project+"/")
	if !ok {
		return false
	}
	panel, _, nested := strings.Cut(route, "/")
	switch panel {
	case "files", "modules", "agents":
		return true
	case "findings":
		return !nested
	default:
		return false
	}
}

func webHandler(api *webAPI, host string, access *webAccess) http.Handler {
	apiMux := http.NewServeMux()
	api.routes(apiMux)
	apiMux.HandleFunc("POST /api/launch-link", func(w http.ResponseWriter, r *http.Request) {
		webJSON(w, map[string]string{"path": access.launchLink()}, nil)
	})
	protected := http.StripPrefix("/_vendorseal", apiMux)
	mux := http.NewServeMux()
	for route, name := range map[string]string{
		"/_open":                   "open.html",
		"/_vendorseal/open.js":     "open.js",
		"/_vendorseal/style.css":   "style.css",
		"/_vendorseal/routes.js":   "routes.js",
		"/_vendorseal/app.js":      "app.js",
		"/_vendorseal/modules.js":  "modules.js",
		"/_vendorseal/agents.js":   "agents.js",
		"/_vendorseal/favicon.svg": "vendorseal.svg",
		"/favicon.ico":             "favicon.ico",
	} {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, webAssets, "static/"+name)
		})
	}
	mux.HandleFunc("POST /_vendorseal/open", func(w http.ResponseWriter, r *http.Request) {
		if !access.validLaunch(r.Header.Get("Authorization")) {
			webJSON(w, nil, webError{http.StatusUnauthorized, errors.New("Use the launch link printed by the currently running vendorseal web server.")})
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
		page := access.page(r.URL.EscapedPath())
		publicNavigation := r.Method == http.MethodGet && (page || r.URL.Path == "/_open") &&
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
				webJSON(w, nil, webError{http.StatusUnauthorized, errors.New("This tab does not have access to the running review. Open its launch link, then reload this tab.")})
				return
			}
			protected.ServeHTTP(w, r)
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && page:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodGet {
				_, _ = w.Write(webShell)
			}
		default:
			mux.ServeHTTP(w, r)
		}
	})
}
