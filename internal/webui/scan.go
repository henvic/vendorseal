package webui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// webScanner manages a single on-demand or background analysis scan per target,
// caching its latest result and retry state.
type webScanner[T any] struct {
	binary string
	queue  chan struct{} // nil uses the shared analyzer queue
	mu     sync.Mutex
	scan   *webScan[T]
	failed bool // last attempt failed and can be retried
}

// webScanTimeout bounds the execution duration of a single capslock, govulncheck,
// or import-path scan.
const webScanTimeout = 10 * time.Minute

// webScan holds the completion channel and outcome of one scan invocation.
type webScan[T any] struct {
	done   chan struct{}
	report T
	err    error
}

// detectScanner looks up the external tool binary name on tools and returns a
// webScanner configured with its path if found.
func detectScanner[T any](tools tool.Path, name string) webScanner[T] {
	binary, err := tools.Lookup(name)
	if err != nil {
		return webScanner[T]{}
	}
	return webScanner[T]{binary: binary}
}

// capabilityPackage returns the Go import path analyzed by capslock for file
// change c, or "" if capability analysis does not apply.
func (a *webAPI) capabilityPackage(c review.Change) string {
	if !a.index.Capabilities || !c.RegularWorkingFile() {
		return ""
	}
	return analysis.CapabilitySourcePackage(review.VendorRelative(c.Path))
}

// scanCapabilities runs capslock on the working snapshot and schedules its base
// comparison scan on the scanner queue.
func (a *webAPI) scanCapabilities(ctx context.Context, binary string, r *review.Session) (analysis.CapabilityScan, error) {
	return analysis.ScanCapabilities(ctx, r, analysis.CapabilityOptions{
		Binary:   binary,
		Target:   a.target,
		CacheDir: a.shared.userCacheDir,
		Logger:   a.log(),
		StartBaseline: func(run func(context.Context) error, finish func(error)) {
			a.tasks.goFunc(func() {
				_, err := runWebScan(a, cmp.Or(a.capslock.queue, a.scan), binary, webScanTimeout, func(ctx context.Context, _ string, _ *review.Session) (struct{}, error) {
					return struct{}{}, run(ctx)
				})
				finish(err)
			})
		},
	})
}

// capabilityReport waits for the requested capability scan phase ("", "working",
// or "comparison"), retrying the comparison on POST.
func (a *webAPI) capabilityReport(r *http.Request, phase string) (analysis.CapabilityScan, error) {
	var scan analysis.CapabilityScan
	retry := r.Method == http.MethodPost && phase == "comparison"
	if retry {
		var ready bool
		scan, ready = a.capslock.cachedReport()
		if !ready {
			return analysis.CapabilityScan{}, webError{http.StatusConflict, errors.New("working capabilities are unavailable")}
		}
	} else {
		var err error
		scan, err = a.capslock.projectReport(a, r, webScanTimeout, a.scanCapabilities)
		if err != nil {
			return analysis.CapabilityScan{}, err
		}
	}
	return scan.WaitComparison(r.Context(), phase, retry)
}

// cachedCapabilities returns the latest finished capability scan snapshot if available.
func (a *webAPI) cachedCapabilities() (analysis.CapabilityScan, bool) {
	scan, ok := a.capslock.cachedReport()
	return scan.Latest(""), ok
}

// serveCapabilities handles GET and POST /api/capabilities for a module or single
// file, supporting working and comparison phases.
func (a *webAPI) serveCapabilities(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	phase := q.Get("phase")
	if phase != "" && phase != "working" && phase != "comparison" {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("unknown capability scan phase")})
		return
	}
	if q.Has("module") {
		if q.Has("id") {
			webJSON(w, nil, webError{http.StatusBadRequest, errors.New("choose a module or a file")})
			return
		}
		packages, ok := a.shared.modules[q.Get("module")]
		if !ok || !a.index.Capabilities {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("module capabilities are unavailable")})
			return
		}
		var reports analysis.CapabilityScan
		var err error
		resume := pauseWriteDeadline(w)
		defer resume()
		if len(packages) > 0 {
			reports, err = a.capabilityReport(r, phase)
		} else {
			reports.Platform = a.target.String()
		}
		resume()
		if err != nil {
			webJSON(w, nil, err)
			return
		}
		if phase == "comparison" {
			webJSON(w, reports.Packages.ModuleComparison(slices.Sorted(maps.Keys(packages))), nil)
			return
		}
		webJSON(w, reports.ForModule(packages), nil)
		return
	}
	id, err := strconv.Atoi(q.Get("id"))
	if err != nil || id < 0 || id >= len(a.shared.files) {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("file not in this review")})
		return
	}
	pkg := a.capabilityPackage(a.shared.files[id])
	if pkg == "" {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("analysis is unavailable for this file")})
		return
	}
	resume := pauseWriteDeadline(w)
	defer resume()
	reports, err := a.capabilityReport(r, phase)
	if err != nil {
		resume()
		webJSON(w, nil, err)
		return
	}
	if phase == "comparison" {
		resume()
		webJSON(w, reports.Packages.ForPackagePlatform(pkg, reports.TargetPlatform()).FileComparison(a.index.Files[id].Path), nil)
		return
	}
	report := reports.ForFile(pkg, a.index.Files[id].Path)
	if len(report.Capabilities) > 0 {
		v, err := a.shared.review.CachedFile(r.Context(), a.shared.files[id])
		if err != nil {
			resume()
			webJSON(w, nil, err)
			return
		}
		report.MarkCalls(v.Source)
	}
	resume()
	webJSON(w, report, nil)
}

// serveCapabilityLocations handles GET /api/capability-locations, returning call
// sites for a named capability in a module.
func (a *webAPI) serveCapabilityLocations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	packages, ok := a.shared.modules[q.Get("module")]
	if !ok || !a.index.Capabilities {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("module capabilities are unavailable")})
		return
	}
	scope := q.Get("scope")
	if (scope != "all" && scope != "new") || q.Get("name") == "" {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("expected a capability name and a new or all scope")})
		return
	}
	scan, ready := a.cachedCapabilities()
	if !ready {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("capability scan is unavailable")})
		return
	}
	if scope == "new" && scan.Comparison != nil {
		webJSON(w, nil, webError{http.StatusConflict, errors.New("base comparison is still running")})
		return
	}
	sites, ok := scan.Packages.ModuleLocations(packages, q.Get("name"), q.Get("type"), scope == "new")
	if !ok {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("unknown module capability")})
		return
	}
	webJSON(w, sites, nil)
}

// serveCapabilityChains handles POST /api/capability-chains, looking up call-chain
// evidence from a finished scan. Expanding a call never starts a scan.
func (a *webAPI) serveCapabilityChains(w http.ResponseWriter, r *http.Request) {
	var ids []int
	if err := readWebJSON(w, r, 1<<20, &ids); err != nil {
		webJSON(w, nil, err)
		return
	}
	scan, ready := a.capslock.cachedReport()
	if !ready {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("capability scan is unavailable")})
		return
	}
	paths := make(map[int][]analysis.Symbol)
	for _, id := range ids {
		if paths[id] != nil {
			continue
		}
		steps, ok := scan.Chain(id)
		if !ok {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("unknown capability chain")})
			return
		}
		paths[id] = steps
	}
	webJSON(w, paths, nil)
}

// scanVulnerabilities runs govulncheck against the review session for the active target.
func (a *webAPI) scanVulnerabilities(ctx context.Context, binary string, r *review.Session) (analysis.VulnReport, error) {
	return analysis.ScanVulnerabilities(ctx, r, analysis.VulnOptions{
		Binary: binary,
		Target: a.target,
		DB:     a.shared.govulnDB,
	})
}

// serveVulnerabilities handles GET and POST /api/vulnerabilities, returning the govulncheck report.
func (a *webAPI) serveVulnerabilities(w http.ResponseWriter, r *http.Request) {
	if !a.index.Vulnerabilities {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("govulncheck is unavailable")})
		return
	}
	resume := pauseWriteDeadline(w)
	report, err := a.govulncheck.projectReport(a, r, webScanTimeout, a.scanVulnerabilities)
	resume()
	webJSON(w, report, err)
}

// cachedReport returns the finished scan report if complete, so file navigation
// can use results without starting or waiting for a scan.
func (s *webScanner[T]) cachedReport() (T, bool) {
	report, status := s.snapshot()
	return report, status == "complete"
}

// snapshot returns the completed scan report and scanner status ("complete",
// "running", "failed", "unavailable", or "idle").
func (s *webScanner[T]) snapshot() (T, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var zero T
	if scan := s.scan; scan != nil {
		select {
		case <-scan.done:
			if scan.err != nil {
				return zero, "failed"
			}
			return scan.report, "complete"
		default:
			return zero, "running"
		}
	}
	if s.failed {
		return zero, "failed"
	}
	if s.binary == "" {
		return zero, "unavailable"
	}
	return zero, "idle"
}

// startBackgroundScans eagerly launches available capslock and govulncheck scans for the review.
func (a *webAPI) startBackgroundScans() {
	if a.index.Capabilities {
		for _, pkgs := range a.shared.modules {
			if len(pkgs) > 0 {
				a.capslock.start(a, webScanTimeout, a.scanCapabilities)
				break
			}
		}
	}
	if a.index.Vulnerabilities {
		a.govulncheck.start(a, webScanTimeout, a.scanVulnerabilities)
	}
}

// start ensures a scan is in flight or finished, starting one if none exists yet.
func (s *webScanner[T]) start(a *webAPI, timeout time.Duration, run func(context.Context, string, *review.Session) (T, error)) *webScan[T] {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scan != nil {
		return s.scan
	}
	return s.startLocked(a, timeout, run)
}

// startLocked launches a new scan goroutine on a.tasks while s.mu is held.
func (s *webScanner[T]) startLocked(a *webAPI, timeout time.Duration, run func(context.Context, string, *review.Session) (T, error)) *webScan[T] {
	scan := &webScan[T]{done: make(chan struct{})}
	s.scan = scan
	s.failed = false
	a.tasks.goFunc(func() {
		scan.report, scan.err = runWebScan(a, cmp.Or(s.queue, a.scan), s.binary, timeout, run)
		s.mu.Lock()
		defer s.mu.Unlock()
		if scan.err != nil && s.scan == scan {
			s.failed = true
		}
		close(scan.done)
	})
	return scan
}

// projectReport waits for the review's scan result, starting or retrying it on
// POST requests. Tabs share the in-flight result, and later requests can read it
// even while another analyzer holds the scan semaphore.
func (s *webScanner[T]) projectReport(a *webAPI, r *http.Request, timeout time.Duration, run func(context.Context, string, *review.Session) (T, error)) (T, error) {
	s.mu.Lock()
	scan := s.scan
	if scan != nil && r.Method == http.MethodPost {
		select {
		case <-scan.done:
			if scan.err != nil {
				scan = s.startLocked(a, timeout, run)
			}
		default:
		}
	}
	if scan == nil {
		if r.Method != http.MethodPost {
			s.mu.Unlock()
			var zero T
			return zero, webError{http.StatusConflict, errors.New("no scan is running or available")}
		}
		scan = s.startLocked(a, timeout, run)
	}
	s.mu.Unlock()
	select {
	case <-scan.done:
		return scan.report, scan.err
	case <-r.Context().Done():
		var zero T
		return zero, r.Context().Err()
	}
}

// runWebScan executes run under queue serialization, timeout, and panic recovery.
func runWebScan[T any](a *webAPI, queue chan struct{}, binary string, timeout time.Duration, run func(context.Context, string, *review.Session) (T, error)) (report T, err error) {
	name := filepath.Base(binary)
	defer func() {
		if r := recover(); r != nil {
			a.log().Debug("scanner panicked", slog.String("scanner", display.Text(name)), slog.String("panic", display.Text(fmt.Sprint(r))))
			err = fmt.Errorf("%s analysis failed unexpectedly", name)
		}
	}()
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	case <-a.tasks.done():
		return report, context.Canceled
	}
	ctx, cancel := a.tasks.withTimeout(timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	report, err = run(ctx, binary, a.shared.review)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			err = webError{http.StatusGatewayTimeout, fmt.Errorf("%s analysis timed out", name)}
		}
		if !errors.Is(err, context.Canceled) {
			a.log().Debug("scanner failed", slog.String("scanner", display.Text(name)), slog.String("error", display.Text(err.Error())))
		}
	}
	return report, err
}
