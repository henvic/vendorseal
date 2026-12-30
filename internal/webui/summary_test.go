package webui

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/report"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestReviewSummary(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	const file = dep + "/change.go"
	a := scopedAIWeb(t, map[string]string{
		file: "package before\n", dep + "/same.go": "package same\n",
	}, map[string]string{
		file: "package after\n", dep + "/sub/new.go": "package new\n",
	})
	a.shared.aiBatchRun = func(_ context.Context, _ string, _ ai.Options, _ ai.Batch) (map[int][]review.Note, string, error) {
		return nil, "model", nil
	}
	runScopedAI(t, a, webAIRequest{Scope: "module", Module: dep, Provider: "codex"})
	mux := http.NewServeMux()
	a.routes(mux)
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	id := 0
	webRequest(t, mux, "/api/notes", webNoteChange{Action: "add", File: &id, PatchID: view.PatchID, Range: "old 1 → new 1", Comment: "Verify this"}, 200, nil)
	webRequest(t, mux, "/api/reviewed", map[string]any{"file": 0, "reviewed": true}, 200, nil)
	var got report.ReviewReport
	webRequest(t, mux, "/api/summary", nil, 200, &got)
	md := got.Markdown(map[string]bool{"open": true, "vulns": true, "caps": true, "changes": true})
	for _, want := range []string{
		"1 of 2 changed files marked reviewed",
		"1 of 2 changed modules fully analyzed by AI",
		"1 open review note",
		"`" + file + ":old 1 → new 1` · Human",
		"> Verify this",
		"| `" + dep + "` | v1.0.0 | 1/1 |",
		"| `" + dep + "/sub` | v1.0.0 | 0/1 |",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("summary Markdown missing %q:\n%s", want, md)
		}
	}
	if a.capslock.scan != nil || a.govulncheck.scan != nil {
		t.Fatal("reading the summary started an analyzer")
	}

	testrepo.Write(t, a.shared.review.Dir, "vendor/"+file, "package changed\n")
	webRequest(t, mux, "/api/summary", nil, 409, nil)
	r, err := openFixture(t, a.shared.review.Dir, a.index.Base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	filtered := buildWebAPI(t.Context(), r, "project", a.index.Base, dep, true, true)
	filtered.shared.checklist.userDir = a.shared.checklist.userDir
	next, err := filtered.summary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	nextMD := next.Markdown(map[string]bool{"open": true, "vulns": true, "caps": true, "changes": true})
	if next.Module != dep || next.Scans.Capslock != "skipped" || next.Scans.Govulncheck != "skipped" ||
		!strings.Contains(nextMD, "0 of 1 changed file marked reviewed") ||
		!strings.Contains(nextMD, "0 of 1 changed module fully analyzed by AI") ||
		!strings.Contains(nextMD, "0 open review notes") {
		t.Fatalf("unexpected summary after change:\n%s", nextMD)
	}
}

func TestSummaryScans(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	a := &webAPI{shared: &sharedReview{module: dep, modules: map[string]map[string]bool{dep: {dep: true, dep + "/sub": true}}}}
	a.index.Files = []webFile{{Module: dep, NewVersion: "v1.0.0 => replacement.org/dep v1.2.3"}}
	mux := http.NewServeMux()
	a.routes(mux)
	read := func() report.ScanUpdate {
		t.Helper()
		var result report.ScanUpdate
		webRequest(t, mux, "/api/summary?scans=1", nil, 200, &result)
		return result
	}
	if s := read(); s.Capslock != "unavailable" || s.Govulncheck != "unavailable" {
		t.Fatal(s)
	}
	compDone := make(chan struct{})
	var compReport analysis.CapabilityReports
	work := &webScan[analysis.CapabilityScan]{done: make(chan struct{}), report: analysis.CapabilityScan{
		Comparison: analysis.NewCapabilityComparison(compDone, func() (analysis.CapabilityReports, error) { return compReport, nil }),
	}}
	a.capslock.scan = work
	a.govulncheck.failed = true
	if s := read(); s.Capslock != "running" || s.Govulncheck != "failed" || !s.Scanning {
		t.Fatal(s)
	}
	close(work.done)
	if s := read(); s.Capslock != "comparing" || !s.Scanning {
		t.Fatal(s)
	}
	compReport = analysis.CapabilityReports{
		dep:          {NewCapabilities: []analysis.Capability{{Name: "NETWORK"}, {Name: "FILESYSTEM"}, {Name: "NETWORK"}}},
		dep + "/sub": {ComparisonUnavailable: "private failure detail"},
	}
	close(compDone)
	a.govulncheck.scan = &webScan[analysis.VulnReport]{done: make(chan struct{}), report: analysis.VulnReport{
		Unversioned: []string{dep, "other.org/module"},
		Findings:    []analysis.Vulnerability{{Module: "other.org/module"}, {ID: "GO-example", Module: "replacement.org/dep", Locations: []analysis.VulnLocation{{Project: true}}}},
	}}
	close(a.govulncheck.scan.done)
	s := read()
	if s.Capslock != "incomplete" || s.Govulncheck != "incomplete" || s.Scanning || len(s.Sections) != 2 {
		t.Fatalf("unexpected partial results: %+v", s)
	}
	if !strings.Contains(s.CoverageMarkdown, "govulncheck incomplete · 1 vulnerability reported, 1 unversioned module") ||
		!strings.Contains(s.CoverageMarkdown, "Capslock incomplete · 1 module gained capabilities") {
		t.Fatalf("unexpected coverage markdown:\n%s", s.CoverageMarkdown)
	}
	if !slices.EqualFunc(s.Sections[0].Rows, [][]string{{"GO-example", "", "replacement.org/dep", "—", ""}}, slices.Equal) ||
		!slices.EqualFunc(s.Sections[1].Rows, [][]string{{dep, "FILESYSTEM, NETWORK"}}, slices.Equal) {
		t.Fatalf("unexpected scan section rows: %+v", s.Sections)
	}

	// Build-constraint exclusions and line-directive warnings do not mark Capslock incomplete.
	excludedDone := make(chan struct{})
	close(excludedDone)
	excludedReports := analysis.CapabilityReports{
		dep:          {LocationWarning: "line directives", NewCapabilities: []analysis.Capability{{Name: "NETWORK"}}},
		dep + "/sub": {Unavailable: "Build constraints exclude this package.", Excluded: true},
	}
	a.capslock.scan = &webScan[analysis.CapabilityScan]{
		done: make(chan struct{}),
		report: analysis.CapabilityScan{
			Comparison: analysis.NewCapabilityComparison(excludedDone, func() (analysis.CapabilityReports, error) { return excludedReports, nil }),
		},
	}
	close(a.capslock.scan.done)
	if s := read(); s.Capslock != "complete" || len(s.Sections) != 2 {
		t.Fatalf("excluded/locationWarning marked Capslock incomplete: %+v", s)
	}

	// A failed baseline comparison still marks Capslock incomplete even when a.modules is empty.
	failedComp := make(chan struct{})
	close(failedComp)
	emptyMods := &webAPI{shared: &sharedReview{modules: map[string]map[string]bool{}}}
	emptyMods.capslock.scan = &webScan[analysis.CapabilityScan]{
		done: make(chan struct{}),
		report: analysis.CapabilityScan{
			Comparison: analysis.NewCapabilityComparison(failedComp, func() (analysis.CapabilityReports, error) { return nil, context.DeadlineExceeded }),
		},
	}
	close(emptyMods.capslock.scan.done)
	if s := emptyMods.summaryScans(); s.Capslock != "incomplete" {
		t.Fatalf("failed comparison with empty modules = %+v, want capslock=incomplete", s)
	}
}

func TestSummaryCapslockDepsErrorIsIncomplete(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire example.org/dep v1.0.0\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit; go 1.23\nexample.org/dep/excluded\nexample.org/dep/broken\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/excluded/excluded.go", "//go:build ignore\n\npackage excluded\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/broken/broken.go", "package broken\nimport _ \"example.org/dep/excluded\"\n")

	r, err := openFixture(t, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	capScan, err := analysis.ScanCapabilities(t.Context(), r, analysis.CapabilityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	excl := capScan.Packages["example.org/dep/excluded"]
	if !excl.Excluded || !strings.Contains(excl.Unavailable, "Build constraints exclude this package") {
		t.Fatalf("excluded package report = %+v, want Excluded=true", excl)
	}
	broken := capScan.Packages["example.org/dep/broken"]
	if broken.Excluded || broken.Unavailable == "" || strings.Contains(broken.Unavailable, "Build constraints exclude this package") {
		t.Fatalf("package with excluded dependency = %+v, want Excluded=false with dependency error", broken)
	}

	makeScan := func() *webScan[analysis.CapabilityScan] {
		s := &webScan[analysis.CapabilityScan]{done: make(chan struct{}), report: capScan}
		close(s.done)
		return s
	}
	onlyExcluded := &webAPI{shared: &sharedReview{modules: map[string]map[string]bool{"example.org/dep": {"example.org/dep/excluded": true}}}}
	onlyExcluded.capslock.scan = makeScan()
	if s := onlyExcluded.summaryScans(); s.Capslock != "complete" {
		t.Fatalf("only excluded package summary = %+v, want complete", s)
	}
	withBroken := &webAPI{shared: &sharedReview{modules: map[string]map[string]bool{"example.org/dep": {"example.org/dep/excluded": true, "example.org/dep/broken": true}}}}
	withBroken.capslock.scan = makeScan()
	if s := withBroken.summaryScans(); s.Capslock != "incomplete" {
		t.Fatalf("broken dependency package summary = %+v, want incomplete", s)
	}
}
