package analysis

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/henvic/vendorseal/internal/display"
)

// VulnReport holds the govulncheck findings for a single target platform.
type VulnReport struct {
	Platform    string          `json:"platform"`
	Findings    []Vulnerability `json:"findings"`
	Unversioned []string        `json:"unversioned,omitempty"`
}

// Vulnerability describes a single govulncheck advisory affecting a reviewed dependency.
type Vulnerability struct {
	ID           string         `json:"id"`
	Summary      string         `json:"summary"`
	Level        string         `json:"level"`
	Module       string         `json:"module"`
	Version      string         `json:"version"`
	FixedVersion string         `json:"fixedVersion"`
	Locations    []VulnLocation `json:"locations"`
}

// VulnLocation identifies a call-stack frame for a vulnerability. Project source
// locations use module-qualified filenames; only vendored locations open in the browser.
type VulnLocation struct {
	Location
	Project bool `json:"project,omitempty"`
}

// vulnFrame decodes a single call-stack frame from a govulncheck JSON finding.
type vulnFrame struct {
	Module, Version, Package, Receiver, Function string
	Position                                     struct {
		Filename string
		Line     int
	}
}

// vulnFinding decodes a govulncheck JSON finding record and its call trace.
type vulnFinding struct {
	OSV   string
	Fixed string `json:"fixed_version"`
	Trace []vulnFrame
}

// location converts f into a validated VulnLocation, resolving local module
// replacements to vendor-relative paths and marking frames belonging to project
// root packages.
func (f vulnFrame) location(projectDir string, roots map[string]bool, lines map[string]int, locals map[string]string) (VulnLocation, bool) {
	filename := f.Position.Filename
	if filename == "" || path.IsAbs(filename) || f.Position.Line <= 0 {
		return VulnLocation{}, false
	}
	// govulncheck positions are relative to the effective module directory,
	// including when the package was loaded from the original module's vendor path.
	file := path.Join(f.Module, filename)
	if _, local := locals[f.Module]; local {
		dir := filepath.FromSlash(f.Module)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(projectDir, dir)
		}
		target := filepath.Join(dir, filepath.FromSlash(filename))
		rel, err := filepath.Rel(filepath.Join(projectDir, "vendor"), target)
		if err != nil {
			return VulnLocation{}, false
		}
		file = filepath.ToSlash(rel)
	}
	project := roots[f.Package]
	if !fs.ValidPath(file) || path.Dir(file) != f.Package || (!project && f.Position.Line > lines[file]) {
		return VulnLocation{}, false
	}
	name := f.Function
	if f.Receiver != "" {
		name = f.Receiver + "." + name
	}
	return VulnLocation{Location{display.Text(file), f.Position.Line, display.Text(name)}, project}, true
}

// readVulnerabilities parses govulncheck's streaming JSON output in data,
// verifies that a symbol-level scan ran, and groups findings by advisory,
// module, and version with deduplicated call locations and unversioned local
// modules.
func readVulnerabilities(data []byte, projectDir string, lines map[string]int, locals map[string]string, platform string) (VulnReport, error) {
	if platform == "" {
		platform = runtime.GOOS + "/" + runtime.GOARCH
	}
	result := VulnReport{Platform: platform, Findings: []Vulnerability{}}
	summaries := make(map[string]string)
	roots := make(map[string]bool)
	var findings []vulnFinding
	var symbolScan bool
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var m struct {
			Config *struct {
				Protocol string `json:"protocol_version"`
				Level    string `json:"scan_level"`
			}
			SBOM *struct {
				Roots   []string
				Modules []struct{ Path, Version string }
			}
			OSV     *struct{ ID, Summary string }
			Finding *vulnFinding
		}
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return result, fmt.Errorf("read govulncheck output: %w", err)
		}
		switch {
		case m.Config != nil:
			symbolScan = m.Config.Protocol == "v1.0.0" && m.Config.Level == "symbol"
		case m.SBOM != nil:
			for _, pkg := range m.SBOM.Roots {
				if pkg != "" {
					roots[pkg] = true
				}
			}
			for _, mod := range m.SBOM.Modules {
				if name := locals[mod.Path]; mod.Version == "" && name != "" {
					result.Unversioned = append(result.Unversioned, display.Text(name))
				}
			}
		case m.OSV != nil:
			summaries[m.OSV.ID] = display.Text(m.OSV.Summary)
		case m.Finding != nil:
			f := m.Finding
			if f.OSV == "" || len(f.Trace) == 0 || f.Trace[0].Module == "" {
				return result, errors.New("invalid finding in govulncheck output")
			}
			findings = append(findings, *f)
		}
	}
	if !symbolScan || len(roots) == 0 {
		return result, errors.New("govulncheck did not confirm a symbol scan of any project packages")
	}

	type key struct{ id, module, version string }
	groups := make(map[key]*Vulnerability)
	for _, f := range findings {
		sink := f.Trace[0]
		k := key{f.OSV, sink.Module, sink.Version}
		v := groups[k]
		if v == nil {
			v = &Vulnerability{
				ID: display.Text(f.OSV), Summary: summaries[f.OSV], Module: display.Text(sink.Module),
				Version: display.Text(sink.Version), Level: "required",
				Locations: []VulnLocation{},
			}
			groups[k] = v
		}
		if v.FixedVersion == "" && f.Fixed != "" {
			v.FixedVersion = display.Text(f.Fixed)
		}
		if sink.Function != "" {
			v.Level = "called"
			for _, frame := range f.Trace {
				if loc, ok := frame.location(projectDir, roots, lines, locals); ok {
					v.Locations = append(v.Locations, loc)
				}
			}
		} else if sink.Package != "" && v.Level == "required" {
			v.Level = "imported"
		}
	}
	for _, v := range groups {
		slices.SortFunc(v.Locations, func(a, b VulnLocation) int { return CompareLocations(a.Location, b.Location) })
		v.Locations = slices.Compact(v.Locations)
		result.Findings = append(result.Findings, *v)
	}
	slices.SortFunc(result.Findings, func(a, b Vulnerability) int {
		return cmp.Or(cmp.Compare(a.Level, b.Level), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Module, b.Module), cmp.Compare(a.Version, b.Version))
	})
	slices.Sort(result.Unversioned)
	result.Unversioned = slices.Compact(result.Unversioned)
	return result, nil
}
