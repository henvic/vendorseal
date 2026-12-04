package webui

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unique"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

type webCapability struct {
	Name      string                  `json:"name"`
	Type      string                  `json:"type"`
	Locations []webCapabilityLocation `json:"locations"`
}

type webCapabilityLocation struct {
	webLocation
	Column  int    `json:"column,omitempty"` // 1-based byte column reported by Capslock
	DocURL  string `json:"docURL,omitempty"`
	ChainID int    `json:"chainID,omitempty"` // downstream evidence in this scan
	Start   int    `json:"start,omitempty"`
	End     int    `json:"end,omitempty"` // exclusive UTF-16 offsets in the displayed source line
}

type webSymbol struct {
	Function string `json:"function"`
	DocURL   string `json:"docURL,omitempty"`
}

type webCapabilityReport struct {
	Platform              string          `json:"platform"`
	Capabilities          []webCapability `json:"capabilities"`
	NewCapabilities       []webCapability `json:"newCapabilities,omitempty"`
	ComparisonUnavailable string          `json:"comparisonUnavailable,omitempty"`
	Unavailable           string          `json:"unavailable,omitempty"`
	LocationWarning       string          `json:"locationWarning,omitempty"`
}

type capabilityReports map[string]webCapabilityReport

const capabilityPlatform = runtime.GOOS + "/" + runtime.GOARCH

func (reports capabilityReports) forPackage(pkg string) webCapabilityReport {
	if report, ok := reports[pkg]; ok {
		return report
	}
	return webCapabilityReport{Platform: capabilityPlatform, Unavailable: "The project scan did not cover this package."}
}

// A chain ID is a one-based index. Identical suffixes share the same link.
type chainLink struct {
	symbol unique.Handle[webSymbol]
	next   int
}

type chainBuilder struct {
	links []chainLink
	ids   map[chainLink]int
}

func (b *chainBuilder) intern(steps []unique.Handle[webSymbol]) int {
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

type capabilityScan struct {
	packages   capabilityReports
	chains     []chainLink
	comparison *capabilityComparison // nil when packages already includes the comparison
}

// Working evidence stays immutable while the baseline runs. Closing done
// publishes a new package map that shares the working call sites and chain IDs.
type capabilityComparison struct {
	mu      sync.Mutex
	result  *webScan[capabilityReports]
	restart func() *webScan[capabilityReports]
}

func (c *capabilityComparison) attempt(retry bool) *webScan[capabilityReports] {
	c.mu.Lock()
	defer c.mu.Unlock()
	if retry {
		select {
		case <-c.result.done:
			if c.result.err != nil {
				c.result = c.restart()
			}
		default:
		}
	}
	return c.result
}

func (s capabilityScan) latest(phase string) capabilityScan {
	if c := s.comparison; c != nil {
		result := c.attempt(false)
		select {
		case <-result.done:
			// A progressive client still needs its working evidence. Its
			// comparison request will receive the failure and offer a retry.
			if phase != "working" || result.err == nil {
				s.packages = result.report
				s.comparison = nil
			}
		default:
		}
	}
	return s
}

// chain expands a valid ID from the completed scan in caller-to-callee order.
func (s capabilityScan) chain(id int) []webSymbol {
	var steps []webSymbol
	for id != 0 {
		link := s.chains[id-1]
		steps = append(steps, link.symbol.Value())
		id = link.next
	}
	return steps
}

type webFileComparison struct {
	Gained                []string `json:"gained,omitempty"`
	ComparisonUnavailable string   `json:"comparisonUnavailable,omitempty"`
}

type webFileCapabilities struct {
	webFileComparison
	ComparisonPending bool                `json:"comparisonPending,omitempty"`
	Platform          string              `json:"platform"`
	Capabilities      []webCapability     `json:"capabilities"`
	DirectChains      map[int][]webSymbol `json:"directChains,omitempty"`
	Unavailable       string              `json:"unavailable,omitempty"`
	LocationWarning   string              `json:"locationWarning,omitempty"`
}

func (s capabilityScan) forFile(pkg, file string) webFileCapabilities {
	report := s.packages.forPackage(pkg)
	out := webFileCapabilities{
		Platform: report.Platform, Capabilities: []webCapability{}, webFileComparison: report.fileComparison(file),
		ComparisonPending: s.comparison != nil && report.Unavailable == "",
		DirectChains:      make(map[int][]webSymbol), Unavailable: report.Unavailable, LocationWarning: report.LocationWarning,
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
					out.DirectChains[loc.ChainID] = s.chain(loc.ChainID)
				}
			}
		}
	}
	return out
}

func (report webCapabilityReport) fileComparison(file string) webFileComparison {
	return webFileComparison{Gained: report.gainedInFile(file, nil), ComparisonUnavailable: report.ComparisonUnavailable}
}

func locationsInFile(locations []webCapabilityLocation, file string) []webCapabilityLocation {
	// Locations are sorted by path, line and function.
	first, ok := slices.BinarySearchFunc(locations, file, func(l webCapabilityLocation, path string) int {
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

type webSkippedPackage struct {
	Package string `json:"package"`
	Reason  string `json:"reason"`
}

type webModuleCapability struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Count    int      `json:"count"`
	Packages []string `json:"packages,omitempty"` // packages that gained this capability
}

type webModuleComparison struct {
	NewCapabilities   []webModuleCapability `json:"newCapabilities,omitempty"`
	ComparisonSkipped []webSkippedPackage   `json:"comparisonSkipped,omitempty"`
}

type webModuleCapabilityReport struct {
	webModuleComparison
	ComparisonPending bool                  `json:"comparisonPending,omitempty"`
	Platform          string                `json:"platform"`
	Capabilities      []webModuleCapability `json:"capabilities"`
	Unavailable       string                `json:"unavailable,omitempty"`
	Analyzed          []string              `json:"analyzed,omitempty"` // coverage of a partially scanned module
	Skipped           []webSkippedPackage   `json:"skipped,omitempty"`
	LocationWarnings  []webSkippedPackage   `json:"locationWarnings,omitempty"`
}

// Module links identify a call by file, line and symbol. The scan sorts those
// fields before the column, so repeated calls on one line are adjacent.
func (c webCapability) moduleSites() iter.Seq[webCapabilityLocation] {
	return func(yield func(webCapabilityLocation) bool) {
		sites := c.Locations
		for len(sites) > 0 {
			loc := webCapabilityLocation{webLocation: sites[0].webLocation, DocURL: sites[0].DocURL}
			sites = sites[1:]
			for len(sites) > 0 && sites[0].webLocation == loc.webLocation {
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

type moduleGroups map[capabilityKey]webModuleCapability

func (groups moduleGroups) add(c webCapability, gainedBy string) {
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

func (groups moduleGroups) sorted() []webModuleCapability {
	out := make([]webModuleCapability, 0, len(groups))
	for _, g := range groups {
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b webModuleCapability) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Type, b.Type))
	})
	return out
}

func (s capabilityScan) forModule(packages map[string]bool) webModuleCapabilityReport {
	groups := make(moduleGroups)
	report := webModuleCapabilityReport{Platform: capabilityPlatform}
	members := slices.Sorted(maps.Keys(packages))
	for _, pkg := range members {
		p := s.packages.forPackage(pkg)
		if p.Unavailable != "" {
			report.Skipped = append(report.Skipped, webSkippedPackage{display.Text(pkg), p.Unavailable})
			continue
		}
		if p.LocationWarning != "" {
			report.LocationWarnings = append(report.LocationWarnings, webSkippedPackage{display.Text(pkg), p.LocationWarning})
		}
		for _, c := range p.Capabilities {
			groups.add(c, "")
		}
	}
	report.Capabilities = groups.sorted()
	if len(report.Skipped) > 0 && len(report.Skipped) < len(members) {
		for _, pkg := range members {
			if p, ok := s.packages[pkg]; ok && p.Unavailable == "" {
				report.Analyzed = append(report.Analyzed, display.Text(pkg))
			}
		}
	}
	switch {
	case len(packages) == 0:
		report.Unavailable = "This module has no Go packages in the working vendor tree."
	case len(packages) == len(report.Skipped):
		report.Unavailable = "Capslock could not analyze any Go packages in this module."
	case s.comparison != nil:
		report.ComparisonPending = true
	default:
		report.webModuleComparison = s.packages.moduleComparison(members)
	}
	return report
}

func (reports capabilityReports) moduleComparison(members []string) webModuleComparison {
	gains := make(moduleGroups)
	var result webModuleComparison
	for _, pkg := range members {
		p := reports[pkg]
		if p.ComparisonUnavailable != "" {
			result.ComparisonSkipped = append(result.ComparisonSkipped, webSkippedPackage{display.Text(pkg), p.ComparisonUnavailable})
			continue
		}
		for _, c := range p.NewCapabilities {
			gains.add(c, pkg)
		}
	}
	result.NewCapabilities = gains.sorted()
	return result
}

func (reports capabilityReports) moduleLocations(packages map[string]bool, key capabilityKey, gained bool) ([]webCapabilityLocation, bool) {
	var sites []webCapabilityLocation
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
			if c.Name != key.name || c.Type != key.kind {
				continue
			}
			// A known group can have no reported locations.
			if sites == nil {
				sites = []webCapabilityLocation{}
			}
			sites = slices.AppendSeq(sites, c.moduleSites())
		}
	}
	slices.SortFunc(sites, func(a, b webCapabilityLocation) int { return compareLocations(a.webLocation, b.webLocation) })
	return sites, sites != nil
}

func (a *webAPI) scanCapabilities(ctx context.Context, binary string, r *review.Session) (capabilityScan, error) {
	tmp, err := os.MkdirTemp("", "vendorseal-capslock-")
	if err != nil {
		return capabilityScan{}, err
	}
	// A candidate comparison reads this immutable stage after working results
	// are published. Transfer cleanup to the worker only after a successful scan.
	keepStage := false
	defer func() {
		if !keepStage {
			os.RemoveAll(tmp)
		}
	}()
	p, err := r.StageWorking(ctx, tmp)
	if err != nil {
		return capabilityScan{}, err
	}
	project, err := prepareCapabilities(ctx, r, p, false)
	if err != nil {
		return capabilityScan{}, err
	}
	tools := &scanIdentity{binary: binary}
	inputs := &scanInputs{tools: tools, project: p}
	match := project.baselineCandidate(ctx, inputs, r)
	cache := openCapabilityCache(a.userCacheDir, r.RepoRoot())
	if cache != nil {
		defer cache.Close()
	}
	scan, err := project.workingReport(ctx, inputs, cache)
	if err != nil {
		return capabilityScan{}, err
	}
	work := scan.packages
	if !r.HasBase() {
		work.compare(nil, nil)
		return scan, nil
	}
	if !work.hasCoverage() {
		return scan, nil
	}
	keepStage = match != nil
	start := func(candidate *capabilityMatch) *webScan[capabilityReports] {
		result := &webScan[capabilityReports]{done: make(chan struct{})}
		a.workers.Go(func() {
			defer close(result.done)
			if candidate != nil {
				defer os.RemoveAll(tmp)
			}
			base, err := runWebScan(a, a.scan, binary, webScanTimeout, func(ctx context.Context, binary string, r *review.Session) (capabilityBaseline, error) {
				return a.scanCapabilityBaseline(ctx, tools, r, candidate)
			})
			result.err = err
			result.report = maps.Clone(work)
			result.report.compare(base, err)
		})
		return result
	}
	scan.comparison = &capabilityComparison{result: start(match), restart: func() *webScan[capabilityReports] { return start(nil) }}
	return scan, nil
}

func (reports capabilityReports) hasCoverage() bool {
	for _, report := range reports {
		if report.Unavailable == "" {
			return true
		}
	}
	return false
}

// Compare the same (package import path, capability name) pairs as Google's
// capslock-git-diff -granularity=package. Call paths and direct/transitive
// labels describe the working evidence and do not identify a capability.
// https://github.com/google/capslock/blob/v0.3.4/cmd/capslock-git-diff/main.go#L224-L253
func (work capabilityReports) compare(base capabilityBaseline, baseErr error) {
	var failure string
	if baseErr != nil {
		failure = display.Text(baseErr.Error())
	}
	for pkg, report := range work {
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
		work[pkg] = report
	}
}

type capabilityProject struct {
	*review.ScanProject
	stage    string
	packages map[string]bool
	goFiles  map[string]string // vendor-relative name to staged filename selected by Go
	targets  []string
	reports  capabilityReports
	fullScan bool // one successful invocation with every original root
}

// vendorPackages yields the declaring module and the literal text of each
// package entry, including malformed entries that need a coverage diagnostic.
func vendorPackages(manifest string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		module := "vendor"
		for line := range strings.SplitSeq(manifest, "\n") {
			line = strings.TrimSpace(line)
			if header, ok := strings.CutPrefix(line, "# "); ok {
				module = "vendor"
				if fields := strings.Fields(header); len(fields) >= 2 {
					module = fields[0]
				}
			} else if line != "" && line[0] != '#' && !yield(module, line) {
				return
			}
		}
	}
}

func prepareCapabilities(ctx context.Context, r *review.Session, p *review.ScanProject, baseline bool) (*capabilityProject, error) {
	vendor := p.VendorDir()
	stage := filepath.Dir(vendor)
	packages := make(map[string]bool)
	for _, pkg := range vendorPackages(string(p.Manifest)) {
		packages[pkg] = true
	}
	reports := make(capabilityReports)
	// A hand-assembled vendor tree can lack module or package metadata.
	if len(packages) == 0 {
		for file := range p.Lines {
			name := path.Base(file)
			if name[0] != '.' && name[0] != '_' && !strings.HasSuffix(name, "_test.go") {
				packages[path.Dir(file)] = true
			}
		}
	} else if err := p.UseModules(ctx); err == nil {
		vendor = p.VendorDir()
	} else if _, ok := errors.AsType[review.ScanMetadataError](err); !ok {
		return nil, err
	}
	if baseline {
		// Sources can be present without an entry in an incomplete manifest.
		// A package outside the base scan's coverage cannot establish a gain.
		for _, c := range r.Inventory {
			pkg := capabilitySourcePackage(review.VendorRelative(c.Path))
			if c.InBase() && pkg != "" && !packages[pkg] {
				reports[pkg] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: "Package was outside the base scan."}
			}
		}
	}
	var goFiles map[string]string
	if !baseline && len(p.DirectiveFiles) > 0 {
		goFiles = make(map[string]string)
	}
	targets, err := capabilityTargets(ctx, p, vendor, packages, reports, goFiles, false)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Even a fully listed vendor tree can predate an edit to go.mod. If Go
	// rejects the parent metadata, load those same reviewed packages directly.
	if p.InModuleMode() && invalidVendorMetadata(err) {
		if err := p.UseGOPATH(); err != nil {
			return nil, err
		}
		vendor = p.VendorDir()
		clear(goFiles)
		targets, err = capabilityTargets(ctx, p, vendor, packages, reports, goFiles, false)
	}
	if err != nil {
		return nil, err
	}
	return &capabilityProject{ScanProject: p, stage: stage, packages: packages, goFiles: goFiles, targets: targets, reports: reports}, nil
}

func (project *capabilityProject) scan(ctx context.Context, binary string, chains *chainBuilder) (capabilityReports, error) {
	p, targets, reports := project.ScanProject, project.targets, project.reports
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
		sources, err = project.callSources(ctx)
		if err != nil {
			return nil, err
		}
		docs = newCapabilityDocs(ctx, p)
	}
	scan := func(targets []string) error {
		return runPackageBatches(targets, func(batch []string) error {
			found, err := runCapslock(ctx, binary, p, batch, sources, docs, chains, flags)
			if err == nil {
				project.fullScan = len(batch) == len(project.targets)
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
		buildable, listErr := capabilityTargets(ctx, p, p.VendorDir(), project.packages, reports, nil, true)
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

func invalidVendorMetadata(err error) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	msg := string(exit.Stderr)
	return strings.Contains(msg, "inconsistent vendoring") ||
		(strings.Contains(msg, "errors parsing") && (strings.Contains(msg, "go.mod") || strings.Contains(msg, "go.work")))
}

func runCapslock(ctx context.Context, binary string, p *review.ScanProject, targets []string, sources callSources, docs *capabilityDocs, chains *chainBuilder, flags []string) (capabilityReports, error) {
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
	found, parseErr := readCapabilities(out, targets, sources, docs, chains)
	out.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("Capslock: %w %s", err, strings.TrimSpace(stderr.String()))
	}
	if parseErr != nil {
		return nil, fmt.Errorf("read Capslock output: %w", parseErr)
	}
	return found, nil
}

// Both tools accept Go package patterns, and Capslock separates roots with
// commas. Only literal package directories belong in the shared invocation.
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

// Check each root under the same build configuration as Capslock. A single
// unloadable root would otherwise abort the scan for every vendored module.
func capabilityTargets(ctx context.Context, p *review.ScanProject, vendor string, packages map[string]bool, reports capabilityReports, goFiles map[string]string, checkTypes bool) ([]string, error) {
	root, err := os.OpenRoot(vendor)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var candidates []string
	for pkg := range packages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if reason := capabilityTargetProblem(root, p.CommandDir(), pkg); reason != "" {
			reports[pkg] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: reason}
			continue
		}
		candidates = append(candidates, pkg)
		reports[pkg] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: "Go did not list this package."}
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
		out, err := tool.Output(p.GoCommand(ctx, append(args, batch...)...))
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
		var reason string
		switch {
		case item.Error != nil:
			reason = item.Error.Err
		case len(item.DepsErrors) != 0:
			reason = item.DepsErrors[0].Err
		case len(item.GoFiles) == 0:
			reason = "No buildable Go source files."
		case item.Dir != filepath.Join(vendor, want) && item.Dir != filepath.Join(realVendor, want):
			reason = "Go resolved this package outside the reviewed vendor tree."
		default:
			targets = append(targets, item.ImportPath)
			if goFiles != nil {
				for _, file := range item.GoFiles {
					goFiles[path.Join(item.ImportPath, file)] = filepath.Join(item.Dir, file)
				}
			}
			continue
		}
		if strings.Contains(reason, "build constraints exclude all Go files") {
			reason = "Build constraints exclude this package on " + capabilityPlatform + " (cgo disabled)."
		}
		reports[item.ImportPath] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: display.Text(reason)}
	}
	slices.Sort(targets)
	return slices.Compact(targets), nil
}

// Keep all roots in one invocation whenever the operating system can start it.
// A rejected command has done no work, so its roots can be split safely.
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

type capabilityKey struct{ name, kind string }
type capabilitySite struct {
	webLocation
	column int
}
type siteEvidence struct {
	docURL string
	via    []unique.Handle[webSymbol]
}
type capabilityGroups struct {
	sites   map[capabilityKey]map[capabilitySite]siteEvidence
	missing bool // a reported call in this package has no unique physical line
}

func (groups *capabilityGroups) add(info capabilityInfo, sources callSources, docs *capabilityDocs) error {
	name := info.CapabilityName
	if name == "" {
		name = strings.TrimPrefix(info.Capability, "CAPABILITY_")
	}
	if name == "" {
		return errors.New("Capslock returned an unnamed capability")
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
		site := capabilitySite{webLocation{display.Text(at.file), at.line, display.Text(callee.Name)}, col}
		loc := groups.sites[k][site]
		if loc.docURL == "" {
			loc.docURL = docs.symbolURL(callee.Package, callee.Name)
		}
		// A site can occur on many paths. Keep one shortest downstream
		// explanation and discard the caller prefix as each record arrives.
		tail := info.Path[i+1:]
		if len(tail) > 0 && (len(loc.via) == 0 || len(tail) < len(loc.via)) {
			loc.via = make([]unique.Handle[webSymbol], len(tail))
			for j, step := range tail {
				loc.via[j] = unique.Make(webSymbol{display.Text(step.Name), docs.symbolURL(step.Package, step.Name)})
			}
		}
		groups.sites[k][site] = loc
		break
	}
	return nil
}

func (groups *capabilityGroups) capabilities(chains *chainBuilder) []webCapability {
	out := make([]webCapability, 0, len(groups.sites))
	for k, locations := range groups.sites {
		c := webCapability{Name: k.name, Type: k.kind, Locations: make([]webCapabilityLocation, 0, len(locations))}
		for site, evidence := range locations {
			loc := webCapabilityLocation{webLocation: site.webLocation, Column: site.column, DocURL: evidence.docURL}
			if len(evidence.via) > 0 {
				loc.ChainID = chains.intern(evidence.via)
			}
			c.Locations = append(c.Locations, loc)
		}
		slices.SortFunc(c.Locations, func(a, b webCapabilityLocation) int {
			return cmp.Or(compareLocations(a.webLocation, b.webLocation), cmp.Compare(a.Column, b.Column))
		})
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b webCapability) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Type, b.Type)) })
	return out
}

// Reduce function-level records as they arrive. The call paths in the full
// report can be hundreds of megabytes for a single vendor tree.
func readCapabilities(r io.Reader, roots []string, sources callSources, docs *capabilityDocs, chains *chainBuilder) (capabilityReports, error) {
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
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after Capslock report")
	}
	reports := make(capabilityReports, len(roots))
	for _, pkg := range roots {
		if !loaded[pkg] {
			return nil, fmt.Errorf("Capslock did not report package %q", pkg)
		}
		report := webCapabilityReport{Platform: capabilityPlatform, Capabilities: groups[pkg].capabilities(chains)}
		if groups[pkg].missing {
			report.LocationWarning = "Some Capslock call sites could not be matched to a unique line in the reviewed source."
		}
		reports[pkg] = report
	}
	return reports, nil
}

func (report webCapabilityReport) namesForAI(c review.Change, patch string) []string {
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

// A nil line filter includes all matched call sites in the file.
func (report webCapabilityReport) gainedInFile(file string, lines map[int]bool) []string {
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
