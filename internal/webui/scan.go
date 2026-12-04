package webui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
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
	queue  chan struct{} // nil uses the shared analyzer queue
	mu     sync.Mutex
	scan   *webScan[T]
}

const webScanTimeout = 10 * time.Minute

type webScan[T any] struct {
	done   chan struct{}
	report T
	err    error
}

func detectScanner[T any](repo, name string) webScanner[T] {
	binary, err := tool.LookPath(repo, name)
	if err != nil {
		return webScanner[T]{}
	}
	return webScanner[T]{binary: binary}
}

func (a *webAPI) capabilityPackage(c review.Change) string {
	if !a.index.Capabilities || !c.RegularWorkingFile() {
		return ""
	}
	return capabilitySourcePackage(review.VendorRelative(c.Path))
}

func capabilitySourcePackage(file string) string {
	dir, name := path.Split(file)
	if dir == "" || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name[0] == '.' || name[0] == '_' {
		return ""
	}
	return strings.TrimSuffix(dir, "/")
}

func (a *webAPI) capabilityReport(w http.ResponseWriter, r *http.Request, phase string) (capabilityScan, error) {
	defer pauseWriteDeadline(w)()
	var scan capabilityScan
	retry := r.Method == http.MethodPost && phase == "comparison"
	if retry {
		var ready bool
		scan, ready = a.capslock.cachedReport()
		if !ready {
			return capabilityScan{}, webError{http.StatusConflict, errors.New("working capabilities are unavailable")}
		}
	} else {
		var err error
		scan, err = a.capslock.projectReport(a, r, webScanTimeout, a.scanCapabilities)
		if err != nil {
			return capabilityScan{}, err
		}
	}
	if c := scan.comparison; c != nil && phase != "working" {
		result := c.attempt(retry)
		select {
		case <-result.done:
			if phase == "comparison" && result.err != nil {
				return capabilityScan{}, fmt.Errorf("base comparison failed: %w", result.err)
			}
			scan.packages, scan.comparison = result.report, nil
		case <-r.Context().Done():
			return capabilityScan{}, r.Context().Err()
		}
	}
	return scan.latest(phase), nil
}

func (a *webAPI) cachedCapabilities() (capabilityScan, bool) {
	scan, ok := a.capslock.cachedReport()
	return scan.latest(""), ok
}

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
		packages, ok := a.modules[q.Get("module")]
		if !ok || !a.index.Capabilities {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("module capabilities are unavailable")})
			return
		}
		var reports capabilityScan
		var err error
		if len(packages) > 0 {
			reports, err = a.capabilityReport(w, r, phase)
		}
		if err != nil {
			webJSON(w, nil, err)
			return
		}
		if phase == "comparison" {
			webJSON(w, reports.packages.moduleComparison(slices.Sorted(maps.Keys(packages))), nil)
			return
		}
		webJSON(w, reports.forModule(packages), nil)
		return
	}
	id, err := strconv.Atoi(q.Get("id"))
	if err != nil || id < 0 || id >= len(a.files) {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("file not in this review")})
		return
	}
	pkg := a.capabilityPackage(a.files[id])
	if pkg == "" {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("analysis is unavailable for this file")})
		return
	}
	reports, err := a.capabilityReport(w, r, phase)
	if err != nil {
		webJSON(w, nil, err)
		return
	}
	if phase == "comparison" {
		webJSON(w, reports.packages.forPackage(pkg).fileComparison(a.index.Files[id].Path), nil)
		return
	}
	report := reports.forFile(pkg, a.index.Files[id].Path)
	if len(report.Capabilities) > 0 {
		v, err := a.review.CachedFile(r.Context(), a.files[id])
		if err != nil {
			webJSON(w, nil, err)
			return
		}
		report.markCalls(v.Source)
	}
	webJSON(w, report, nil)
}

func (a *webAPI) serveCapabilityLocations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	packages, ok := a.modules[q.Get("module")]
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
	if scope == "new" && scan.comparison != nil {
		webJSON(w, nil, webError{http.StatusConflict, errors.New("base comparison is still running")})
		return
	}
	sites, ok := scan.packages.moduleLocations(packages, capabilityKey{q.Get("name"), q.Get("type")}, scope == "new")
	if !ok {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("unknown module capability")})
		return
	}
	webJSON(w, sites, nil)
}

// Evidence lookups only read a finished scan. Expanding a call never starts one.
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
	paths := make(map[int][]webSymbol)
	for _, id := range ids {
		if id < 1 || id > len(scan.chains) {
			webJSON(w, nil, webError{http.StatusNotFound, errors.New("unknown capability chain")})
			return
		}
		if paths[id] == nil {
			paths[id] = scan.chain(id)
		}
	}
	webJSON(w, paths, nil)
}

func (a *webAPI) serveVulnerabilities(w http.ResponseWriter, r *http.Request) {
	if !a.index.Vulnerabilities {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("govulncheck is unavailable")})
		return
	}
	resume := pauseWriteDeadline(w)
	report, err := a.govulncheck.projectReport(a, r, webScanTimeout, scanVulnerabilities)
	resume()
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
func (s *webScanner[T]) projectReport(a *webAPI, r *http.Request, timeout time.Duration, run func(context.Context, string, *review.Session) (T, error)) (T, error) {
	s.mu.Lock()
	scan := s.scan
	if scan == nil {
		if r.Method != http.MethodPost {
			s.mu.Unlock()
			var zero T
			return zero, webError{http.StatusConflict, errors.New("no scan is running or available")}
		}
		scan = &webScan[T]{done: make(chan struct{})}
		s.scan = scan
		a.workers.Go(func() {
			scan.report, scan.err = runWebScan(a, cmp.Or(s.queue, a.scan), s.binary, timeout, run)
			s.mu.Lock()
			defer s.mu.Unlock()
			if scan.err != nil && s.scan == scan {
				s.scan = nil
			}
			close(scan.done)
		})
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

func runWebScan[T any](a *webAPI, queue chan struct{}, binary string, timeout time.Duration, run func(context.Context, string, *review.Session) (T, error)) (report T, err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("%s analysis failed unexpectedly", filepath.Base(binary))
		}
	}()
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	case <-a.ctx.Done():
		return report, a.ctx.Err()
	}
	ctx, cancel := context.WithTimeout(a.ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	report, err = run(ctx, binary, a.review)
	if err != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)) {
		err = webError{http.StatusGatewayTimeout, fmt.Errorf("%s analysis timed out", filepath.Base(binary))}
	}
	return report, err
}
