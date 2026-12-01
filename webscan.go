package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type webLocation struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Function string `json:"function"`
}

func compareLocations(a, b webLocation) int {
	return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Function, b.Function))
}

type webScanner[T any] struct {
	binary string
	mu     sync.Mutex
	scan   *webScan[T]
}

const webScanTimeout = 10 * time.Minute

type webScan[T any] struct {
	done   chan struct{}
	report T
	err    error
}

func detectScanner[T any](name string) webScanner[T] {
	binary, err := exec.LookPath(name)
	if err != nil {
		return webScanner[T]{}
	}
	return webScanner[T]{binary: binary}
}

func (a *webAPI) capabilityPackage(c change) string {
	if !a.index.Capabilities || c.after.id == "" || c.after.mode == "120000" {
		return ""
	}
	return capabilitySourcePackage(vendorRelative(c.Path))
}

func capabilitySourcePackage(file string) string {
	dir, name := path.Split(file)
	if dir == "" || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name[0] == '.' || name[0] == '_' {
		return ""
	}
	return strings.TrimSuffix(dir, "/")
}

func (a *webAPI) serveCapabilities(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("module") {
		if q.Has("id") {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose a module or a file")})
			return
		}
		packages, ok := a.modules[q.Get("module")]
		if !ok || !a.index.Capabilities {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("module capabilities are unavailable")})
			return
		}
		var reports capabilityReports
		var err error
		if len(packages) > 0 {
			reports, err = a.capslock.projectReport(a, w, r, 2*webScanTimeout, scanCapabilities)
		}
		if err != nil {
			webJSON(w, nil, err)
			return
		}
		webJSON(w, reports.forModule(packages), nil)
		return
	}
	id, err := strconv.Atoi(q.Get("id"))
	if err != nil || id < 0 || id >= len(a.review.Files) {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("file not in this review")})
		return
	}
	pkg := a.capabilityPackage(a.review.Files[id])
	if pkg == "" {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("analysis is unavailable for this file")})
		return
	}
	reports, err := a.capslock.projectReport(a, w, r, 2*webScanTimeout, scanCapabilities)
	webJSON(w, reports.forFile(pkg, a.index.Files[id].Path), err)
}

func (a *webAPI) serveVulnerabilities(w http.ResponseWriter, r *http.Request) {
	if !a.index.Vulnerabilities {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("govulncheck is unavailable")})
		return
	}
	report, err := a.govulncheck.projectReport(a, w, r, webScanTimeout, scanVulnerabilities)
	webJSON(w, report, err)
}

// File navigation can use a finished scan without starting one or waiting for it.
func (s *webScanner[T]) cachedReport() (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if scan := s.scan; scan != nil {
		select {
		case <-scan.done:
			return scan.report, scan.err == nil
		default:
		}
	}
	var zero T
	return zero, false
}

// A scan belongs to the review. Tabs share the in-flight result, and later
// requests can read it even while the other analyzer holds the scan semaphore.
func (s *webScanner[T]) projectReport(a *webAPI, w http.ResponseWriter, r *http.Request, timeout time.Duration, run func(context.Context, string, *review) (T, error)) (T, error) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	s.mu.Lock()
	if scan := s.scan; scan != nil {
		s.mu.Unlock()
		select {
		case <-scan.done:
			return scan.report, scan.err
		case <-r.Context().Done():
			var zero T
			return zero, r.Context().Err()
		}
	}
	scan := &webScan[T]{done: make(chan struct{})}
	s.scan = scan
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(a.ctx, timeout)
	defer cancel()
	select {
	case a.scan <- struct{}{}:
		scan.report, scan.err = run(ctx, s.binary, &a.review)
		<-a.scan
	case <-ctx.Done():
		scan.err = ctx.Err()
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(scan.err, context.DeadlineExceeded) {
		scan.err = webError{http.StatusGatewayTimeout, fmt.Errorf("%s analysis timed out", filepath.Base(s.binary))}
	}
	s.mu.Lock()
	if scan.err != nil {
		s.scan = nil // a later request can retry
	}
	close(scan.done)
	s.mu.Unlock()
	return scan.report, scan.err
}

// Both analyzers load review snapshots for the host, using only
// vendored packages.
func scanEnv(cmd *exec.Cmd) []string {
	return append(cmd.Environ(),
		"GOFLAGS=", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off",
		"GOTOOLCHAIN=local", "GOPACKAGESDRIVER=off", "GOCACHEPROG=", "GOENV=off",
		"GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0",
	)
}

// Copy from the full inventory since imports can belong to other modules.
// Install links last, then resolve them within the finished, private tree
// before giving the Go toolchain access to it.
func prepareScanSources(ctx context.Context, r *review, src string) (map[string]int, error) {
	return writeScanSources(ctx, r, src, false, r.working)
}

func writeScanSources(ctx context.Context, r *review, src string, base bool, read func(change) ([]byte, error)) (map[string]int, error) {
	if err := os.Mkdir(src, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	lines := make(map[string]int)
	links := make(map[string]string)
	for _, c := range r.allFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b := c.after
		if base {
			b = c.before
		}
		if b.id == "" {
			continue
		}
		name := vendorRelative(c.Path)
		local, err := filepath.Localize(name)
		if err != nil {
			return nil, err
		}
		data, err := read(c)
		if err != nil {
			return nil, err
		}
		if err := root.MkdirAll(filepath.Dir(local), 0700); err != nil {
			return nil, err
		}
		if b.mode == "120000" {
			links[local] = string(data)
			continue
		}
		if err := root.WriteFile(local, data, 0600); err != nil {
			return nil, err
		}
		if strings.HasSuffix(name, ".go") && len(data) != 0 {
			lines[name] = bytes.Count(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) + 1
		}
	}
	for name, target := range links {
		if err := root.Symlink(target, name); err != nil {
			return nil, err
		}
	}
	for name := range links {
		if _, err := root.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("cannot analyze vendored link %q: %w", name, err)
		}
	}
	return lines, nil
}
