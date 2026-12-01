package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

type webCapability struct {
	Name      string                  `json:"name"`
	Type      string                  `json:"type"`
	Locations []webCapabilityLocation `json:"locations"`
	Packages  []string                `json:"packages,omitempty"` // packages that gained this capability in a module report
}

type webCapabilityLocation struct {
	webLocation
	DocURL string `json:"docURL,omitempty"`
}

type webCapabilityReport struct {
	Platform              string          `json:"platform"`
	Capabilities          []webCapability `json:"capabilities"`
	NewCapabilities       []webCapability `json:"newCapabilities,omitempty"`
	ComparisonUnavailable string          `json:"comparisonUnavailable,omitempty"`
	Unavailable           string          `json:"unavailable,omitempty"`
}

type capabilityReports map[string]webCapabilityReport

const capabilityPlatform = runtime.GOOS + "/" + runtime.GOARCH

func (reports capabilityReports) forPackage(pkg string) webCapabilityReport {
	if report, ok := reports[pkg]; ok {
		return report
	}
	return webCapabilityReport{Platform: capabilityPlatform, Unavailable: "The project scan did not cover this package."}
}

func (reports capabilityReports) forFile(pkg, file string) webCapabilityReport {
	report := reports.forPackage(pkg)
	report.Capabilities = fileCapabilities(report.Capabilities, file)
	report.NewCapabilities = fileCapabilities(report.NewCapabilities, file)
	return report
}

func fileCapabilities(capabilities []webCapability, file string) []webCapability {
	filtered := make([]webCapability, 0)
	for _, c := range capabilities {
		// Locations are sorted by path, line and function.
		first, ok := slices.BinarySearchFunc(c.Locations, file, func(l webCapabilityLocation, path string) int {
			return cmp.Compare(l.Path, path)
		})
		if !ok {
			continue
		}
		last := first + 1
		for last < len(c.Locations) && c.Locations[last].Path == file {
			last++
		}
		c.Locations = c.Locations[first:last]
		filtered = append(filtered, c)
	}
	return filtered
}

type webSkippedPackage struct {
	Package string `json:"package"`
	Reason  string `json:"reason"`
}

type webModuleCapabilityReport struct {
	webCapabilityReport
	Skipped           []webSkippedPackage `json:"skipped,omitempty"`
	ComparisonSkipped []webSkippedPackage `json:"comparisonSkipped,omitempty"`
}

func (reports capabilityReports) forModule(packages map[string]bool) webModuleCapabilityReport {
	groups := make(capabilityGroups)
	gains := make(capabilityGroups)
	gainedBy := make(map[capabilityKey][]string)
	var skipped, comparisonSkipped []webSkippedPackage
	for _, pkg := range slices.Sorted(maps.Keys(packages)) {
		report := reports.forPackage(pkg)
		if report.Unavailable != "" {
			skipped = append(skipped, webSkippedPackage{safeText(pkg), report.Unavailable})
			continue
		}
		for _, c := range report.Capabilities {
			groups.merge(c)
		}
		if report.ComparisonUnavailable != "" {
			comparisonSkipped = append(comparisonSkipped, webSkippedPackage{safeText(pkg), report.ComparisonUnavailable})
		}
		for _, c := range report.NewCapabilities {
			key := gains.merge(c)
			gainedBy[key] = append(gainedBy[key], safeText(pkg))
		}
	}
	report := webCapabilityReport{Platform: capabilityPlatform, Capabilities: groups.capabilities(), NewCapabilities: gains.capabilities()}
	for i, c := range report.NewCapabilities {
		report.NewCapabilities[i].Packages = gainedBy[capabilityKey{c.Name, c.Type}]
	}
	switch {
	case len(packages) == 0:
		report.Unavailable = "This module has no Go packages in the working vendor tree."
	case len(packages) == len(skipped):
		report.Unavailable = "Capslock could not analyze any Go packages in this module."
	}
	return webModuleCapabilityReport{report, skipped, comparisonSkipped}
}

func scanCapabilities(ctx context.Context, binary string, r *review) (capabilityReports, error) {
	work, err := scanCapabilitySnapshot(ctx, binary, r, false)
	if err != nil {
		return nil, err
	}
	var base capabilityReports
	if r.base != emptySource && len(work) > 0 {
		base, err = scanCapabilitySnapshot(ctx, binary, r, true)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	work.compare(base, err)
	return work, nil
}

// Compare the same (package import path, capability name) pairs as Google's
// capslock-git-diff -granularity=package. Call paths and direct/transitive
// labels describe the working evidence and do not identify a capability.
// https://github.com/google/capslock/blob/v0.3.4/cmd/capslock-git-diff/main.go#L224-L253
func (work capabilityReports) compare(base capabilityReports, baseErr error) {
	var failure string
	if baseErr != nil {
		failure = safeText(baseErr.Error())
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
			seen := make(map[string]bool, len(old.Capabilities))
			for _, c := range old.Capabilities {
				seen[c.Name] = true
			}
			for _, c := range report.Capabilities {
				if !seen[c.Name] && c.Name != "UNANALYZED" {
					report.NewCapabilities = append(report.NewCapabilities, c)
				}
			}
		}
		work[pkg] = report
	}
}

func scanCapabilitySnapshot(ctx context.Context, binary string, r *review, baseline bool) (capabilityReports, error) {
	ctx, cancel := context.WithTimeout(ctx, webScanTimeout)
	defer cancel()
	tmp, err := os.MkdirTemp("", "vendorseal-capslock-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	stage := stageScanProject
	if baseline {
		stage = stageBaseScanProject
	}
	p, err := stage(ctx, r, tmp)
	if err != nil {
		return nil, err
	}
	vendor := p.dir
	packages := make(map[string]bool)
	for line := range strings.SplitSeq(string(p.manifest), "\n") {
		if pkg := strings.TrimSpace(line); pkg != "" && pkg[0] != '#' {
			packages[pkg] = true
		}
	}
	reports := make(capabilityReports)
	// A hand-assembled vendor tree can lack module or package metadata.
	if len(packages) == 0 {
		for file := range p.lines {
			name := path.Base(file)
			if name[0] != '.' && name[0] != '_' && !strings.HasSuffix(name, "_test.go") {
				packages[path.Dir(file)] = true
			}
		}
	} else if err := p.useModules(ctx); err == nil {
		vendor = filepath.Join(p.project, "vendor")
	} else {
		var metadata scanMetadataError
		if !errors.As(err, &metadata) {
			return nil, err
		}
	}
	if baseline {
		// Sources can be present without an entry in an incomplete manifest.
		// A package outside the base scan's coverage cannot establish a gain.
		for _, c := range r.allFiles {
			pkg := capabilitySourcePackage(vendorRelative(c.Path))
			if c.before.id != "" && pkg != "" && !packages[pkg] {
				reports[pkg] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: "Package was outside the base scan."}
			}
		}
	}
	targets, err := capabilityTargets(ctx, p, vendor, packages, reports, false)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Even a fully listed vendor tree can predate an edit to go.mod. If Go
	// rejects the parent metadata, load those same reviewed packages directly.
	if p.gopath == "" && invalidVendorMetadata(err) {
		p.dir, p.gopath = filepath.Join(tmp, "src"), tmp
		if err := os.Rename(vendor, p.dir); err != nil {
			return nil, err
		}
		vendor = p.dir
		targets, err = capabilityTargets(ctx, p, vendor, packages, reports, false)
	}
	if err != nil || len(targets) == 0 {
		return reports, err
	}
	var docs *capabilityDocs
	var flags []string
	if baseline {
		// The baseline only needs the set of names for each package.
		flags = []string{"-granularity=package", "-omit_paths"}
	} else {
		docs = newCapabilityDocs(ctx, p)
	}
	scan := func(targets []string) error {
		return runPackageBatches(targets, func(batch []string) error {
			found, err := runCapslock(ctx, binary, p, batch, docs, flags)
			if err == nil {
				maps.Copy(reports, found)
			}
			return err
		})
	}
	err = scan(targets)
	if err != nil && strings.HasSuffix(err.Error(), "Some packages had errors. Aborting analysis.") {
		// The ordinary go list pass checks imports and build constraints. Ask
		// the compiler for per-package diagnostics only if Capslock failed
		// while loading the packages' types.
		buildable, listErr := capabilityTargets(ctx, p, vendor, packages, reports, true)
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
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	msg := string(exit.Stderr)
	return strings.Contains(msg, "inconsistent vendoring") ||
		(strings.Contains(msg, "errors parsing") && (strings.Contains(msg, "go.mod") || strings.Contains(msg, "go.work")))
}

func runCapslock(ctx context.Context, binary string, p *scanProject, targets []string, docs *capabilityDocs, flags []string) (capabilityReports, error) {
	args := []string{"-force_local_module", "-packages=" + strings.Join(targets, ","), "-output=json"}
	cmd := p.command(ctx, binary, append(args, flags...)...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	found, parseErr := readCapabilities(out, targets, p.lines, docs)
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

// Check each root under the same build configuration as Capslock. A single
// unloadable root would otherwise abort the scan for every vendored module.
func capabilityTargets(ctx context.Context, p *scanProject, vendor string, packages map[string]bool, reports capabilityReports, checkTypes bool) ([]string, error) {
	var candidates []string
	for pkg := range packages {
		// Both tools accept Go package patterns, and Capslock separates its
		// targets with commas. Only literal vendored import paths belong here.
		if !fs.ValidPath(pkg) || pkg == "." || strings.Contains(pkg, "...") || strings.ContainsAny(pkg, ",:\\") ||
			pkg == "all" || pkg == "std" || pkg == "cmd" {
			reports[pkg] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: "Invalid vendored package path."}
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
	err := runPackageBatches(candidates, func(batch []string) error {
		out, err := commandOutput(p.command(ctx, "go", append(args, batch...)...))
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
			continue
		}
		if strings.Contains(reason, "build constraints exclude all Go files") {
			reason = "Build constraints exclude this package on " + capabilityPlatform + " (cgo disabled)."
		}
		reports[item.ImportPath] = webCapabilityReport{Platform: capabilityPlatform, Unavailable: safeText(reason)}
	}
	slices.Sort(targets)
	return targets, nil
}

// Keep all roots in one invocation whenever the operating system can start it.
// A rejected command has done no work, so its roots can be split safely.
func runPackageBatches(roots []string, run func([]string) error) error {
	err := run(roots)
	var start *os.PathError
	if len(roots) < 2 || !errors.As(err, &start) || start.Op != "fork/exec" || !errors.Is(start.Err, commandArgLimit()) {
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
		}
	}
}

type capabilityKey struct{ name, kind string }
type capabilityGroups map[capabilityKey]map[webLocation]string

func (groups capabilityGroups) merge(c webCapability) capabilityKey {
	k := capabilityKey{c.Name, c.Type}
	if groups[k] == nil {
		groups[k] = make(map[webLocation]string)
	}
	for _, loc := range c.Locations {
		groups[k][loc.webLocation] = loc.DocURL
	}
	return k
}

func (groups capabilityGroups) add(info capabilityInfo, lines map[string]int, docs *capabilityDocs) error {
	name := info.CapabilityName
	if name == "" {
		name = strings.TrimPrefix(info.Capability, "CAPABILITY_")
	}
	if name == "" {
		return errors.New("Capslock returned an unnamed capability")
	}
	k := capabilityKey{safeText(name), safeText(strings.ToLower(strings.TrimPrefix(info.CapabilityType, "CAPABILITY_TYPE_")))}
	if groups[k] == nil {
		groups[k] = make(map[webLocation]string)
	}
	if docs == nil {
		return nil
	}
	// The site on a callee is the position of its call in the caller's
	// package. Use the last identifiable call from the reviewed package.
	for i := len(info.Path) - 1; i > 0; i-- {
		callee := info.Path[i]
		if info.Path[i-1].Package != info.PackageDir || callee.Site.Filename != path.Base(callee.Site.Filename) {
			continue
		}
		file := path.Join(info.PackageDir, callee.Site.Filename)
		if n := callee.Site.Line; n > 0 && n <= lines[file] {
			loc := webLocation{safeText(file), n, safeText(callee.Name)}
			if groups[k][loc] == "" {
				groups[k][loc] = docs.symbolURL(callee.Package, callee.Name)
			}
			break
		}
	}
	return nil
}

func (groups capabilityGroups) capabilities() []webCapability {
	out := make([]webCapability, 0, len(groups))
	for k, locations := range groups {
		c := webCapability{Name: k.name, Type: k.kind, Locations: make([]webCapabilityLocation, 0, len(locations))}
		for loc, doc := range locations {
			c.Locations = append(c.Locations, webCapabilityLocation{loc, doc})
		}
		slices.SortFunc(c.Locations, func(a, b webCapabilityLocation) int {
			return compareLocations(a.webLocation, b.webLocation)
		})
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b webCapability) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Type, b.Type)) })
	return out
}

// Reduce function-level records as they arrive. The call paths in the full
// report can be hundreds of megabytes for a single vendor tree.
func readCapabilities(r io.Reader, roots []string, lines map[string]int, docs *capabilityDocs) (capabilityReports, error) {
	groups := make(map[string]capabilityGroups, len(roots))
	for _, pkg := range roots {
		groups[pkg] = make(capabilityGroups)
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
			if err := g.add(info, lines, docs); err != nil {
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
		reports[pkg] = webCapabilityReport{Platform: capabilityPlatform, Capabilities: groups[pkg].capabilities()}
	}
	return reports, nil
}
