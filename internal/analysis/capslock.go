// Package analysis runs Capslock capability and govulncheck vulnerability scans
// against staged dependency snapshots and caches baseline and working results.
package analysis

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unique"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// Capability describes a single Capslock capability and its call sites in a package.
type Capability struct {
	Name      string               `json:"name"`
	Type      string               `json:"type"`
	Locations []CapabilityLocation `json:"locations"`
}

// CapabilityLocation identifies a source call site reported by Capslock.
type CapabilityLocation struct {
	Location
	Column  int    `json:"column,omitempty"` // 1-based byte column reported by Capslock
	DocURL  string `json:"docURL,omitempty"`
	ChainID int    `json:"chainID,omitempty"` // downstream evidence in this scan
	Start   int    `json:"start,omitempty"`
	End     int    `json:"end,omitempty"` // exclusive UTF-16 offsets in the displayed source line
}

// Symbol names a function in a Capslock call chain and its optional documentation URL.
type Symbol struct {
	Function string `json:"function"`
	DocURL   string `json:"docURL,omitempty"`
}

// CapabilityReport summarizes Capslock capabilities and baseline gains for one package.
type CapabilityReport struct {
	Platform              string       `json:"platform"`
	Capabilities          []Capability `json:"capabilities"`
	NewCapabilities       []Capability `json:"newCapabilities,omitempty"`
	ComparisonUnavailable string       `json:"comparisonUnavailable,omitempty"`
	Unavailable           string       `json:"unavailable,omitempty"`
	LocationWarning       string       `json:"locationWarning,omitempty"`
	Excluded              bool         `json:"-"` // excluded by build constraints or no non-test Go files
}

// CapabilityReports maps Go package import paths to their capability reports.
type CapabilityReports map[string]CapabilityReport

// ForPackagePlatform returns the report for pkg, filling in platform when absent
// or returning an unavailable report if pkg was not covered by the scan.
func (reports CapabilityReports) ForPackagePlatform(pkg, platform string) CapabilityReport {
	if report, ok := reports[pkg]; ok {
		if report.Platform == "" {
			report.Platform = platform
		}
		return report
	}
	return CapabilityReport{Platform: platform, Unavailable: "The project scan did not cover this package."}
}

// chainLink is one node in an interned Capslock call chain. A chain ID is a
// 1-based index into CapabilityScan.chains, and identical suffixes share links.
type chainLink struct {
	symbol unique.Handle[Symbol]
	next   int
}

// chainBuilder interns Capslock call-chain suffixes into a deduplicated slice
// of chainLink nodes.
type chainBuilder struct {
	links []chainLink
	ids   map[chainLink]int
}

// intern inserts steps in suffix order into b and returns the 1-based chain ID
// for the head of steps, or 0 if steps is empty.
func (b *chainBuilder) intern(steps []unique.Handle[Symbol]) int {
	id := 0
	for i := len(steps) - 1; i >= 0; i-- {
		link := chainLink{steps[i], id}
		id = b.ids[link]
		if id == 0 {
			b.links = append(b.links, link)
			id = len(b.links)
			b.ids[link] = id
		}
	}
	return id
}

// CapabilityScan holds working capability reports, interned call chains, and an
// optional asynchronous baseline comparison.
type CapabilityScan struct {
	Platform         string
	Packages         CapabilityReports
	chains           []chainLink
	Comparison       *CapabilityComparison // nil when Packages already includes the comparison
	comparisonFailed bool
}

// TargetPlatform returns the scan's GOOS/GOARCH target, defaulting to the host platform.
func (s CapabilityScan) TargetPlatform() string {
	return cmp.Or(s.Platform, review.HostTarget().String())
}

// ComparisonFailed reports whether the baseline comparison completed with an error.
func (s CapabilityScan) ComparisonFailed() bool {
	return s.comparisonFailed
}

// comparisonAttempt represents a single asynchronous baseline comparison run
// whose result becomes readable once done is closed.
type comparisonAttempt struct {
	done   <-chan struct{}
	result func() (CapabilityReports, error)
}

// CapabilityComparison tracks an in-flight baseline comparison while working
// evidence stays immutable. Closing done publishes a new package map sharing
// the working call sites and chain IDs.
type CapabilityComparison struct {
	mu      sync.Mutex
	current comparisonAttempt
	restart func() comparisonAttempt
}

// NewCapabilityComparison wraps an external comparison task that completes when
// done is closed. result is called only after done is closed.
func NewCapabilityComparison(done <-chan struct{}, result func() (CapabilityReports, error)) *CapabilityComparison {
	return &CapabilityComparison{
		current: comparisonAttempt{done: done, result: result},
	}
}

// attempt returns the current comparisonAttempt, starting a new one via
// c.restart when retry is true and the previous attempt finished with an error.
func (c *CapabilityComparison) attempt(retry bool) comparisonAttempt {
	c.mu.Lock()
	defer c.mu.Unlock()
	if retry && c.restart != nil {
		select {
		case <-c.current.done:
			if _, err := c.current.result(); err != nil {
				c.current = c.restart()
			}
		default:
		}
	}
	return c.current
}

// Latest returns a snapshot incorporating a completed baseline comparison when available.
func (s CapabilityScan) Latest(phase string) CapabilityScan {
	if c := s.Comparison; c != nil {
		att := c.attempt(false)
		select {
		case <-att.done:
			reports, err := att.result()
			// A progressive client still needs its working evidence. Its
			// comparison request will receive the failure and offer a retry.
			if phase != "working" || err == nil {
				s.Packages = reports
				s.Comparison = nil
				s.comparisonFailed = err != nil
			}
		default:
		}
	}
	return s
}

// WaitComparison waits for any in-flight baseline comparison when phase is not
// "working". When retry is true and the previous comparison failed, it restarts
// the baseline comparison.
func (s CapabilityScan) WaitComparison(ctx context.Context, phase string, retry bool) (CapabilityScan, error) {
	if c := s.Comparison; c != nil && phase != "working" {
		att := c.attempt(retry)
		select {
		case <-att.done:
			reports, err := att.result()
			if phase == "comparison" && err != nil {
				return CapabilityScan{}, fmt.Errorf("base comparison failed: %w", err)
			}
			s.Packages = reports
			s.Comparison = nil
			s.comparisonFailed = err != nil
		case <-ctx.Done():
			return CapabilityScan{}, ctx.Err()
		}
	}
	return s.Latest(phase), nil
}

// Chain expands a valid one-based ID from the completed scan in
// caller-to-callee order.
func (s CapabilityScan) Chain(id int) ([]Symbol, bool) {
	if id < 1 || id > len(s.chains) {
		return nil, false
	}
	var steps []Symbol
	for id != 0 {
		link := s.chains[id-1]
		steps = append(steps, link.symbol.Value())
		id = link.next
	}
	return steps, true
}

// FileComparison summarizes capabilities gained within a single file.
type FileComparison struct {
	Gained                []string `json:"gained,omitempty"`
	ComparisonUnavailable string   `json:"comparisonUnavailable,omitempty"`
}

// FileCapabilities holds the capability call sites and direct call chains for one file.
type FileCapabilities struct {
	FileComparison
	ComparisonPending bool             `json:"comparisonPending,omitempty"`
	Platform          string           `json:"platform"`
	Capabilities      []Capability     `json:"capabilities"`
	DirectChains      map[int][]Symbol `json:"directChains,omitempty"`
	Unavailable       string           `json:"unavailable,omitempty"`
	LocationWarning   string           `json:"locationWarning,omitempty"`
}

// ForFile returns the capability findings and direct call chains scoped to file in pkg.
func (s CapabilityScan) ForFile(pkg, file string) FileCapabilities {
	report := s.Packages.ForPackagePlatform(pkg, s.TargetPlatform())
	out := FileCapabilities{
		Platform: report.Platform, Capabilities: []Capability{}, FileComparison: report.FileComparison(file),
		ComparisonPending: s.Comparison != nil && report.Unavailable == "",
		DirectChains:      make(map[int][]Symbol), Unavailable: report.Unavailable, LocationWarning: report.LocationWarning,
	}
	for _, c := range report.Capabilities {
		c.Locations = locationsInFile(c.Locations, file)
		if len(c.Locations) == 0 {
			continue
		}
		out.Capabilities = append(out.Capabilities, c)
		// Capslock can label a call direct and still supply a representative path.
		if c.Type == "direct" {
			for _, loc := range c.Locations {
				if loc.ChainID != 0 && out.DirectChains[loc.ChainID] == nil {
					if steps, ok := s.Chain(loc.ChainID); ok {
						out.DirectChains[loc.ChainID] = steps
					}
				}
			}
		}
	}
	return out
}

// FileComparison reports which capabilities in report were gained in file.
func (report CapabilityReport) FileComparison(file string) FileComparison {
	return FileComparison{Gained: report.gainedInFile(file, nil), ComparisonUnavailable: report.ComparisonUnavailable}
}

// locationsInFile returns the contiguous subslice of sorted locations whose
// Path equals file.
func locationsInFile(locations []CapabilityLocation, file string) []CapabilityLocation {
	// Locations are sorted by path, line and function.
	first, ok := slices.BinarySearchFunc(locations, file, func(l CapabilityLocation, path string) int {
		return cmp.Compare(l.Path, path)
	})
	if !ok {
		return nil
	}
	last := first + 1
	for last < len(locations) && locations[last].Path == file {
		last++
	}
	return locations[first:last]
}

// SkippedPackage records a package omitted from Capslock analysis or comparison.
type SkippedPackage struct {
	Package string `json:"package"`
	Reason  string `json:"reason"`
}

// ModuleCapability aggregates a capability across all analyzed packages in a module.
type ModuleCapability struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Count    int      `json:"count"`
	Packages []string `json:"packages,omitempty"` // packages that gained this capability
}

// ModuleComparison summarizes capability gains and comparison skips across a module.
type ModuleComparison struct {
	NewCapabilities   []ModuleCapability `json:"newCapabilities,omitempty"`
	ComparisonSkipped []SkippedPackage   `json:"comparisonSkipped,omitempty"`
}

// ModuleCapabilityReport holds the aggregated capability summary for a module.
type ModuleCapabilityReport struct {
	ModuleComparison
	ComparisonPending bool               `json:"comparisonPending,omitempty"`
	Platform          string             `json:"platform"`
	Capabilities      []ModuleCapability `json:"capabilities"`
	Unavailable       string             `json:"unavailable,omitempty"`
	Analyzed          []string           `json:"analyzed,omitempty"` // coverage of a partially scanned module
	Skipped           []SkippedPackage   `json:"skipped,omitempty"`
	LocationWarnings  []SkippedPackage   `json:"locationWarnings,omitempty"`
}

// moduleSites yields c.Locations deduplicated by file, line, and symbol.
// Because locations are sorted by those fields before column, repeated calls
// on the same line are adjacent.
func (c Capability) moduleSites() iter.Seq[CapabilityLocation] {
	return func(yield func(CapabilityLocation) bool) {
		sites := c.Locations
		for len(sites) > 0 {
			loc := CapabilityLocation{Location: sites[0].Location, DocURL: sites[0].DocURL}
			sites = sites[1:]
			for len(sites) > 0 && sites[0].Location == loc.Location {
				if loc.DocURL == "" {
					loc.DocURL = sites[0].DocURL
				}
				sites = sites[1:]
			}
			if !yield(loc) {
				return
			}
		}
	}
}

// moduleGroups accumulates per-capability call-site counts and gaining packages
// across the packages of a module.
type moduleGroups map[capabilityKey]ModuleCapability

// add folds c's deduplicated call sites into groups and, when gainedBy is
// non-empty, records that package as having gained the capability.
func (groups moduleGroups) add(c Capability, gainedBy string) {
	k := capabilityKey{c.Name, c.Type}
	group := groups[k]
	group.Name, group.Type = c.Name, c.Type
	// Each call site belongs to its caller's package, including transitive calls.
	for range c.moduleSites() {
		group.Count++
	}
	if gainedBy != "" {
		group.Packages = append(group.Packages, display.Text(gainedBy))
	}
	groups[k] = group
}

// sorted returns the accumulated module capabilities ordered by name and type.
func (groups moduleGroups) sorted() []ModuleCapability {
	out := make([]ModuleCapability, 0, len(groups))
	for _, g := range groups {
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b ModuleCapability) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Type, b.Type))
	})
	return out
}

// ForModule aggregates capability findings across the given module packages.
func (s CapabilityScan) ForModule(packages map[string]bool) ModuleCapabilityReport {
	groups := make(moduleGroups)
	platform := s.TargetPlatform()
	report := ModuleCapabilityReport{Platform: platform}
	members := slices.Sorted(maps.Keys(packages))
	for _, pkg := range members {
		p := s.Packages.ForPackagePlatform(pkg, platform)
		if p.Unavailable != "" {
			report.Skipped = append(report.Skipped, SkippedPackage{display.Text(pkg), p.Unavailable})
			continue
		}
		if p.LocationWarning != "" {
			report.LocationWarnings = append(report.LocationWarnings, SkippedPackage{display.Text(pkg), p.LocationWarning})
		}
		for _, c := range p.Capabilities {
			groups.add(c, "")
		}
	}
	report.Capabilities = groups.sorted()
	if len(report.Skipped) > 0 && len(report.Skipped) < len(members) {
		for _, pkg := range members {
			if p, ok := s.Packages[pkg]; ok && p.Unavailable == "" {
				report.Analyzed = append(report.Analyzed, display.Text(pkg))
			}
		}
	}
	switch {
	case len(packages) == 0:
		report.Unavailable = "This module has no Go packages in the working vendor tree."
	case len(packages) == len(report.Skipped):
		report.Unavailable = "Capslock could not analyze any Go packages in this module."
	case s.Comparison != nil:
		report.ComparisonPending = true
	default:
		report.ModuleComparison = s.Packages.ModuleComparison(members)
	}
	return report
}

// ModuleComparison aggregates newly gained capabilities across members.
func (reports CapabilityReports) ModuleComparison(members []string) ModuleComparison {
	gains := make(moduleGroups)
	var result ModuleComparison
	for _, pkg := range members {
		p := reports[pkg]
		if p.ComparisonUnavailable != "" {
			result.ComparisonSkipped = append(result.ComparisonSkipped, SkippedPackage{display.Text(pkg), p.ComparisonUnavailable})
			continue
		}
		for _, c := range p.NewCapabilities {
			gains.add(c, pkg)
		}
	}
	result.NewCapabilities = gains.sorted()
	return result
}

// ModuleLocations collects sorted call sites for a named capability across packages.
func (reports CapabilityReports) ModuleLocations(packages map[string]bool, name, kind string, gained bool) ([]CapabilityLocation, bool) {
	var sites []CapabilityLocation
	for pkg := range packages {
		report := reports[pkg]
		if report.Unavailable != "" || (gained && report.ComparisonUnavailable != "") {
			continue
		}
		caps := report.Capabilities
		if gained {
			caps = report.NewCapabilities
		}
		for _, c := range caps {
			if c.Name != name || c.Type != kind {
				continue
			}
			// A known group can have no reported locations.
			if sites == nil {
				sites = []CapabilityLocation{}
			}
			sites = slices.AppendSeq(sites, c.moduleSites())
		}
	}
	slices.SortFunc(sites, func(a, b CapabilityLocation) int { return CompareLocations(a.Location, b.Location) })
	return sites, sites != nil
}

// CapabilityOptions configures a Capslock capability scan.
type CapabilityOptions struct {
	Binary   string
	Target   review.Target
	CacheDir string
	Logger   *slog.Logger
	// StartBaseline runs the baseline comparison asynchronously under the
	// caller's worker lifecycle, queue, and timeout. It must execute run under
	// that context and then always call finish once with the resulting error.
	// When nil, baseline comparison runs inline on the ScanCapabilities context.
	StartBaseline func(run func(context.Context) error, finish func(error))
}

// loggerOrDiscard returns l if non-nil, or a discarding slog.Logger otherwise.
func loggerOrDiscard(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.New(slog.DiscardHandler)
}

// ScanCapabilities runs Capslock against the staged working tree and compares
// against the base revision synchronously or via opts.StartBaseline.
func ScanCapabilities(ctx context.Context, r *review.Session, opts CapabilityOptions) (CapabilityScan, error) {
	log := loggerOrDiscard(opts.Logger)
	tmp, err := os.MkdirTemp("", "vendorseal-capslock-")
	if err != nil {
		return CapabilityScan{}, err
	}
	// A candidate comparison reads this immutable stage after working results
	// are published. Transfer cleanup to the worker only after a successful scan.
	keepStage := false
	defer func() {
		if !keepStage {
			os.RemoveAll(tmp)
		}
	}()
	p, err := r.StageWorking(ctx, tmp, opts.Target)
	if err != nil {
		return CapabilityScan{}, err
	}
	project, err := prepareCapabilities(ctx, r, p, false)
	if err != nil {
		return CapabilityScan{}, err
	}
	tools := &scanIdentity{binary: opts.Binary}
	inputs := &scanInputs{tools: tools, project: p}
	match := project.baselineCandidate(ctx, inputs, r)
	cache, cacheErr := openCapabilityCache(opts.CacheDir, r.RepoRoot())
	if cacheErr != nil && opts.CacheDir != "" {
		log.Debug("capability cache unavailable", slog.String("error", display.Text(cacheErr.Error())))
	}
	if cache != nil {
		defer cache.Close()
	}
	scan, err := project.workingReport(ctx, inputs, cache, log)
	if err != nil {
		return CapabilityScan{}, err
	}
	work := scan.Packages
	if !r.HasBase() {
		work.compare(nil, nil)
		return scan, nil
	}
	if !work.hasCoverage() {
		return scan, nil
	}
	if opts.StartBaseline == nil {
		base, err := scanCapabilityBaseline(ctx, tools, r, opts.Target, opts.CacheDir, match, log)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CapabilityScan{}, ctxErr
		}
		work.compare(base, err)
		scan.comparisonFailed = err != nil
		return scan, nil
	}
	keepStage = match != nil
	start := func(candidate *capabilityMatch) comparisonAttempt {
		done := make(chan struct{})
		var (
			base    capabilityBaseline
			reports CapabilityReports
			err     error
		)
		opts.StartBaseline(func(baseCtx context.Context) error {
			var scanErr error
			base, scanErr = scanCapabilityBaseline(baseCtx, tools, r, opts.Target, opts.CacheDir, candidate, log)
			return scanErr
		}, func(runErr error) {
			if candidate != nil {
				os.RemoveAll(tmp)
			}
			err = runErr
			reports = maps.Clone(work)
			reports.compare(base, runErr)
			close(done)
		})
		return comparisonAttempt{
			done:   done,
			result: func() (CapabilityReports, error) { return reports, err },
		}
	}
	scan.Comparison = &CapabilityComparison{
		current: start(match),
		restart: func() comparisonAttempt { return start(nil) },
	}
	return scan, nil
}

// hasCoverage reports whether at least one package in reports was analyzed
// without an unavailability error.
func (reports CapabilityReports) hasCoverage() bool {
	for _, report := range reports {
		if report.Unavailable == "" {
			return true
		}
	}
	return false
}

// compare populates NewCapabilities and ComparisonUnavailable on reports by
// comparing (package import path, capability name) pairs against base, matching
// Google's capslock-git-diff -granularity=package. Call paths and
// direct/transitive labels describe working evidence and do not identify a
// capability.
// https://github.com/google/capslock/blob/v0.3.4/cmd/capslock-git-diff/main.go#L224-L253
func (reports CapabilityReports) compare(base capabilityBaseline, baseErr error) {
	var failure string
	if baseErr != nil {
		failure = display.Text(baseErr.Error())
	}
	for pkg, report := range reports {
		if report.Unavailable != "" {
			continue
		}
		old := base[pkg] // An absent package had no capabilities in the reviewed base.
		switch {
		case baseErr != nil:
			report.ComparisonUnavailable = failure
		case old.Unavailable != "":
			report.ComparisonUnavailable = old.Unavailable
		default:
			for _, c := range report.Capabilities {
				if _, present := slices.BinarySearch(old.Names, c.Name); !present && c.Name != "UNANALYZED" {
					report.NewCapabilities = append(report.NewCapabilities, c)
				}
			}
		}
		reports[pkg] = report
	}
}

// capabilityProject holds the staged project, discovered vendored packages,
// buildable Capslock targets, and partial diagnostic reports for one scan stage.
type capabilityProject struct {
	*review.ScanProject
	stage    string
	packages map[string]bool
	goFiles  map[string]string // vendor-relative name to staged filename selected by Go
	targets  []string
	reports  CapabilityReports
	fullScan bool // one successful invocation with every original root
}

// prepareCapabilities discovers vendored packages in p, configures module or
// GOPATH mode, and lists buildable target packages for Capslock analysis.
func prepareCapabilities(ctx context.Context, r *review.Session, p *review.ScanProject, baseline bool) (*capabilityProject, error) {
	stage := filepath.Dir(p.VendorDir())
	packages := make(map[string]bool)
	for _, pkg := range VendorPackages(string(p.Manifest)) {
		packages[pkg] = true
	}
	reports := make(CapabilityReports)
	// A hand-assembled vendor tree can lack module or package metadata.
	if len(packages) == 0 {
		for file := range p.Lines {
			name := path.Base(file)
			if name[0] != '.' && name[0] != '_' && !strings.HasSuffix(name, "_test.go") {
				packages[path.Dir(file)] = true
			}
		}
	} else if err := p.UseModules(ctx); err != nil {
		if _, ok := errors.AsType[review.ScanMetadataError](err); !ok {
			return nil, err
		}
	}
	if baseline {
		// Sources can be present without an entry in an incomplete manifest.
		// A package outside the base scan's coverage cannot establish a gain.
		platform := p.Target().String()
		for _, c := range r.Inventory {
			pkg := CapabilitySourcePackage(review.VendorRelative(c.Path))
			if c.InBase() && pkg != "" && !packages[pkg] {
				reports[pkg] = CapabilityReport{Platform: platform, Unavailable: "Package was outside the base scan."}
			}
		}
	}
	project := &capabilityProject{ScanProject: p, stage: stage, packages: packages, reports: reports}
	if !baseline && len(p.DirectiveFiles) > 0 {
		project.goFiles = make(map[string]string)
	}
	targets, err := project.listTargets(ctx, false)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Even a fully listed vendor tree can predate an edit to go.mod. If Go
	// rejects the parent metadata, load those same reviewed packages directly.
	if p.InModuleMode() && invalidVendorMetadata(err) {
		if err := p.UseGOPATH(); err != nil {
			return nil, err
		}
		clear(project.goFiles)
		targets, err = project.listTargets(ctx, false)
	}
	if err != nil {
		return nil, err
	}
	project.targets = targets
	return project, nil
}

// scan runs Capslock over p.targets, retrying with type-checked buildable
// packages if Capslock aborts due to package load errors. When chains is nil,
// it runs in package-granularity baseline mode without call paths or docs.
func (p *capabilityProject) scan(ctx context.Context, binary string, chains *chainBuilder) (CapabilityReports, error) {
	scanProj, targets, reports := p.ScanProject, p.targets, p.reports
	if len(targets) == 0 {
		return reports, nil
	}
	var docs *capabilityDocs
	var sources callSources
	var flags []string
	if chains == nil {
		// The baseline only needs the set of names for each package.
		flags = []string{"-granularity=package", "-omit_paths"}
	} else {
		var err error
		sources, err = p.callSources(ctx)
		if err != nil {
			return nil, err
		}
		docs = newCapabilityDocs(ctx, scanProj)
	}
	scan := func(targets []string) error {
		return runPackageBatches(targets, func(batch []string) error {
			found, err := runCapslock(ctx, binary, scanProj, batch, sources, docs, chains, flags)
			if err == nil {
				p.fullScan = len(batch) == len(p.targets)
				maps.Copy(reports, found)
			}
			return err
		})
	}
	err := scan(targets)
	if err != nil && strings.HasSuffix(err.Error(), "Some packages had errors. Aborting analysis.") {
		// The ordinary go list pass checks imports and build constraints. Ask
		// the compiler for per-package diagnostics only if Capslock failed
		// while loading the packages' types.
		buildable, listErr := p.listTargets(ctx, true)
		if listErr != nil || len(buildable) == 0 {
			return reports, listErr
		}
		if len(buildable) < len(targets) {
			err = scan(buildable)
		}
	}
	if err != nil {
		return nil, err
	}
	return reports, nil
}

// invalidVendorMetadata reports whether err is a go command failure caused by
// inconsistent vendoring or malformed go.mod/go.work metadata.
func invalidVendorMetadata(err error) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	msg := string(exit.Stderr)
	return strings.Contains(msg, "inconsistent vendoring") ||
		(strings.Contains(msg, "errors parsing") && (strings.Contains(msg, "go.mod") || strings.Contains(msg, "go.work")))
}

// runCapslock invokes the Capslock binary for targets in p and streams its JSON
// output into readCapabilities.
func runCapslock(ctx context.Context, binary string, p *review.ScanProject, targets []string, sources callSources, docs *capabilityDocs, chains *chainBuilder, flags []string) (CapabilityReports, error) {
	args := []string{"-force_local_module", "-packages=" + strings.Join(targets, ","), "-output=json"}
	cmd := p.Command(ctx, binary, append(args, flags...)...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	found, parseErr := readCapabilities(out, targets, sources, docs, chains, p.Target().String())
	out.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if parseErr != nil && !errors.Is(parseErr, io.EOF) && !errors.Is(parseErr, io.ErrUnexpectedEOF) && strings.TrimSpace(stderr.String()) == "" {
			return nil, fmt.Errorf("read Capslock output: %w", parseErr)
		}
		return nil, fmt.Errorf("capslock: %w %s", err, strings.TrimSpace(stderr.String()))
	}
	if parseErr != nil {
		return nil, fmt.Errorf("read Capslock output: %w", parseErr)
	}
	return found, nil
}

// capabilityTargetProblem validates pkg as a literal vendored package directory
// under root, returning a diagnostic reason if it is a Go meta-pattern,
// malformed path, missing directory, or .go file collision in dir.
func capabilityTargetProblem(root *os.Root, dir, pkg string) string {
	switch pkg {
	case ".", "all", "std", "cmd", "tool", "work":
		return "Invalid vendored package path."
	}
	name, err := filepath.Localize(pkg)
	if err != nil || strings.Contains(pkg, "...") || strings.ContainsAny(pkg, ",:\\=@") {
		return "Invalid vendored package path."
	}
	if info, err := root.Stat(name); err != nil || !info.IsDir() {
		return "No package directory at this path in the reviewed vendor tree."
	}
	// Go accepts import paths ending in .go, unless the same argument
	// names a source file in its working directory. Then the entire batch
	// is interpreted as a list of files.
	if strings.HasSuffix(pkg, ".go") {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			return "This import path names a source file in the Go working directory."
		}
	}
	return ""
}

// listTargets runs go list -e across p.packages under the Capslock build
// configuration, recording per-package unavailability reasons and returning
// only buildable vendored import paths. When checkTypes is true, it passes
// -export to detect type-checking failures before retrying Capslock.
func (p *capabilityProject) listTargets(ctx context.Context, checkTypes bool) ([]string, error) {
	scanProj, vendor := p.ScanProject, p.VendorDir()
	packages, reports := p.packages, p.reports
	root, err := os.OpenRoot(vendor)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	platform := scanProj.Target().String()
	var candidates []string
	for pkg := range packages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if reason := capabilityTargetProblem(root, scanProj.CommandDir(), pkg); reason != "" {
			reports[pkg] = CapabilityReport{Platform: platform, Unavailable: reason}
			continue
		}
		candidates = append(candidates, pkg)
		reports[pkg] = CapabilityReport{Platform: platform, Unavailable: "Go did not list this package."}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	slices.Sort(candidates)
	args := []string{"list", "-e", "-json=ImportPath,Dir,GoFiles,Error,DepsErrors"}
	if checkTypes {
		args = append(args, "-export")
	}
	args = append(args, "--")
	var output []io.Reader
	err = runPackageBatches(candidates, func(batch []string) error {
		out, err := tool.Output(scanProj.GoCommand(ctx, append(args, batch...)...))
		if err == nil {
			output = append(output, bytes.NewReader(out))
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list vendored packages: %w", err)
	}
	realVendor, err := filepath.EvalSymlinks(vendor)
	if err != nil {
		return nil, err
	}
	var targets []string
	dec := json.NewDecoder(io.MultiReader(output...))
	for dec.More() {
		type loadError struct{ Err string }
		var item struct {
			ImportPath, Dir string
			GoFiles         []string
			Error           *loadError
			DepsErrors      []loadError
		}
		if err := dec.Decode(&item); err != nil {
			return nil, fmt.Errorf("list vendored packages: %w", err)
		}
		if !packages[item.ImportPath] {
			continue
		}
		want := filepath.FromSlash(item.ImportPath)
		inVendor := item.Dir == filepath.Join(vendor, want) || item.Dir == filepath.Join(realVendor, want)
		var reason string
		var excluded bool
		switch {
		case item.Error != nil:
			reason = item.Error.Err
			if strings.Contains(reason, "build constraints exclude all Go files") {
				reason = "Build constraints exclude this package on " + platform + " (cgo disabled)."
				excluded = true
			}
		case len(item.DepsErrors) != 0:
			reason = item.DepsErrors[0].Err
		case len(item.GoFiles) == 0:
			reason = "No buildable Go source files."
			excluded = true
		case !inVendor:
			reason = "Go resolved this package outside the reviewed vendor tree."
		default:
			targets = append(targets, item.ImportPath)
			if !checkTypes && p.goFiles != nil {
				for _, file := range item.GoFiles {
					p.goFiles[path.Join(item.ImportPath, file)] = filepath.Join(item.Dir, file)
				}
			}
			continue
		}
		reports[item.ImportPath] = CapabilityReport{Platform: platform, Unavailable: display.Text(reason), Excluded: excluded}
	}
	slices.Sort(targets)
	return slices.Compact(targets), nil
}

// runPackageBatches invokes run with all roots at once, recursively splitting
// roots in half if exec fails with the platform command-line length limit.
func runPackageBatches(roots []string, run func([]string) error) error {
	err := run(roots)
	start, ok := errors.AsType[*os.PathError](err)
	if len(roots) < 2 || !ok || start.Op != "fork/exec" || !errors.Is(start.Err, commandArgLimit()) {
		return err
	}
	mid := len(roots) / 2
	if err := runPackageBatches(roots[:mid], run); err != nil {
		return err
	}
	return runPackageBatches(roots[mid:], run)
}

// capabilityInfo mirrors one entry in Capslock's JSON capabilityInfo array.
type capabilityInfo struct {
	PackageDir, CapabilityName, Capability, CapabilityType string
	Path                                                   []struct {
		Package, Name string
		Site          struct {
			Filename string
			Line     int `json:"line,string"`
			Column   int `json:"column,string"`
		}
	}
}

// capabilityKey uniquely identifies a capability group by name and direct or
// transitive kind.
type capabilityKey struct{ name, kind string }

// capabilitySite identifies a resolved Capslock call site including its 1-based
// source column.
type capabilitySite struct {
	Location
	column int
}

// siteEvidence holds the documentation URL and shortest downstream call chain
// collected for a capabilitySite.
type siteEvidence struct {
	docURL string
	via    []unique.Handle[Symbol]
}

// capabilityGroups accumulates deduplicated call sites and evidence for a
// single package while streaming Capslock JSON records.
type capabilityGroups struct {
	sites   map[capabilityKey]map[capabilitySite]siteEvidence
	missing bool // a reported call in this package has no unique physical line
}

// add records one Capslock capabilityInfo finding into groups, resolving its
// call site in the reviewed package and retaining the shortest downstream chain.
func (groups *capabilityGroups) add(info capabilityInfo, sources callSources, docs *capabilityDocs) error {
	name := info.CapabilityName
	if name == "" {
		name = strings.TrimPrefix(info.Capability, "CAPABILITY_")
	}
	if name == "" {
		return errors.New("capslock returned an unnamed capability")
	}
	k := capabilityKey{display.Text(name), display.Text(strings.ToLower(strings.TrimPrefix(info.CapabilityType, "CAPABILITY_TYPE_")))}
	if groups.sites[k] == nil {
		groups.sites[k] = make(map[capabilitySite]siteEvidence)
	}
	if docs == nil {
		return nil
	}
	// The site on a callee is the position of its call in the caller's
	// package. Use the last identifiable call from the reviewed package.
	for i := len(info.Path) - 1; i > 0; i-- {
		callee := info.Path[i]
		if info.Path[i-1].Package != info.PackageDir || callee.Site.Line <= 0 {
			continue
		}
		at, col, ok := sources.resolve(info.PackageDir, callee.Site.Filename, callee.Site.Line, callee.Site.Column)
		if !ok {
			groups.missing = true
			continue
		}
		site := capabilitySite{Location{display.Text(at.file), at.line, display.Text(callee.Name)}, col}
		loc := groups.sites[k][site]
		if loc.docURL == "" {
			loc.docURL = docs.symbolURL(callee.Package, callee.Name)
		}
		// A site can occur on many paths. Keep one shortest downstream
		// explanation and discard the caller prefix as each record arrives.
		tail := info.Path[i+1:]
		if len(tail) > 0 && (len(loc.via) == 0 || len(tail) < len(loc.via)) {
			loc.via = make([]unique.Handle[Symbol], len(tail))
			for j, step := range tail {
				loc.via[j] = unique.Make(Symbol{display.Text(step.Name), docs.symbolURL(step.Package, step.Name)})
			}
		}
		groups.sites[k][site] = loc
		break
	}
	return nil
}

// capabilities converts groups into a sorted slice of Capability values,
// interning downstream call chains into chains.
func (groups *capabilityGroups) capabilities(chains *chainBuilder) []Capability {
	out := make([]Capability, 0, len(groups.sites))
	for k, locations := range groups.sites {
		c := Capability{Name: k.name, Type: k.kind, Locations: make([]CapabilityLocation, 0, len(locations))}
		for site, evidence := range locations {
			loc := CapabilityLocation{Location: site.Location, Column: site.column, DocURL: evidence.docURL}
			if len(evidence.via) > 0 {
				loc.ChainID = chains.intern(evidence.via)
			}
			c.Locations = append(c.Locations, loc)
		}
		slices.SortFunc(c.Locations, func(a, b CapabilityLocation) int {
			return cmp.Or(CompareLocations(a.Location, b.Location), cmp.Compare(a.Column, b.Column))
		})
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Capability) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Type, b.Type)) })
	return out
}

// readCapabilities streams a Capslock JSON report from r and reduces
// function-level records into per-package CapabilityReports as they arrive,
// avoiding buffering full call paths in memory.
func readCapabilities(r io.Reader, roots []string, sources callSources, docs *capabilityDocs, chains *chainBuilder, platform string) (CapabilityReports, error) {
	if platform == "" {
		platform = review.HostTarget().String()
	}
	groups := make(map[string]*capabilityGroups, len(roots))
	for _, pkg := range roots {
		groups[pkg] = &capabilityGroups{sites: make(map[capabilityKey]map[capabilitySite]siteEvidence)}
	}
	loaded := make(map[string]bool)
	dec := json.NewDecoder(r)
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if t != json.Delim('{') {
		return nil, errors.New("expected a Capslock report")
	}
	for dec.More() {
		field, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if field != "capabilityInfo" && field != "packageInfo" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
			continue
		}
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if t != json.Delim('[') {
			return nil, fmt.Errorf("expected an array in %v", field)
		}
		for dec.More() {
			if field == "packageInfo" {
				var p struct{ Path string }
				if err := dec.Decode(&p); err != nil {
					return nil, err
				}
				loaded[p.Path] = true
				continue
			}
			var info capabilityInfo
			if err := dec.Decode(&info); err != nil {
				return nil, err
			}
			g := groups[info.PackageDir]
			if g == nil {
				return nil, fmt.Errorf("unexpected package %q in Capslock findings", info.PackageDir)
			}
			if err := g.add(info, sources, docs); err != nil {
				return nil, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after Capslock report")
	}
	reports := make(CapabilityReports, len(roots))
	for _, pkg := range roots {
		if !loaded[pkg] {
			return nil, fmt.Errorf("capslock did not report package %q", pkg)
		}
		report := CapabilityReport{Platform: platform, Capabilities: groups[pkg].capabilities(chains)}
		if groups[pkg].missing {
			report.LocationWarning = "Some Capslock call sites could not be matched to a unique line in the reviewed source."
		}
		reports[pkg] = report
	}
	return reports, nil
}

// NamesForAI returns newly gained capability names with call sites on added lines of c.
func (report CapabilityReport) NamesForAI(c review.Change, patch string) []string {
	if report.Unavailable != "" || report.ComparisonUnavailable != "" || len(report.NewCapabilities) == 0 || c.Status == "D" {
		return nil
	}
	// Capslock locations refer to the working tree. Only added rows can
	// contain a changed call site, including the new side of a replacement.
	added := make(map[int]bool)
	for row := range review.PatchRows(patch) {
		if row.Old == 0 && row.New > 0 {
			added[row.New] = true
		}
	}
	return report.gainedInFile(display.Text(review.VendorRelative(c.Path)), added)
}

// gainedInFile returns deduplicated names of newly gained capabilities in
// report with call sites in file, restricted to lines when lines is non-nil.
func (report CapabilityReport) gainedInFile(file string, lines map[int]bool) []string {
	var names []string
	for _, c := range report.NewCapabilities {
		for _, site := range locationsInFile(c.Locations, file) {
			if lines == nil || lines[site.Line] {
				names = append(names, c.Name)
				break
			}
		}
	}
	return slices.Compact(names)
}
