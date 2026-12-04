package webui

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

type webVulnReport struct {
	Platform    string             `json:"platform"`
	Findings    []webVulnerability `json:"findings"`
	Unversioned []string           `json:"unversioned,omitempty"`
}

type webVulnerability struct {
	ID           string            `json:"id"`
	Summary      string            `json:"summary"`
	Level        string            `json:"level"`
	Module       string            `json:"module"`
	Version      string            `json:"version"`
	FixedVersion string            `json:"fixedVersion"`
	Locations    []webVulnLocation `json:"locations"`
}

// Project source locations use module-qualified filenames. Only vendored
// locations can be opened in Vendorseal's file browser.
type webVulnLocation struct {
	webLocation
	Project bool `json:"project,omitempty"`
}

type vulnFrame struct {
	Module, Version, Package, Receiver, Function string
	Position                                     struct {
		Filename string
		Line     int
	}
}

type vulnFinding struct {
	OSV   string
	Fixed string `json:"fixed_version"`
	Trace []vulnFrame
}

func (f vulnFrame) location(projectDir string, roots map[string]bool, lines map[string]int, locals map[string]string) (webVulnLocation, bool) {
	filename := f.Position.Filename
	if filename == "" || path.IsAbs(filename) || f.Position.Line <= 0 {
		return webVulnLocation{}, false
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
			return webVulnLocation{}, false
		}
		file = filepath.ToSlash(rel)
	}
	project := roots[f.Package]
	if !fs.ValidPath(file) || path.Dir(file) != f.Package || (!project && f.Position.Line > lines[file]) {
		return webVulnLocation{}, false
	}
	name := f.Function
	if f.Receiver != "" {
		name = f.Receiver + "." + name
	}
	return webVulnLocation{webLocation{display.Text(file), f.Position.Line, display.Text(name)}, project}, true
}

func readVulnerabilities(data []byte, projectDir string, lines map[string]int, locals map[string]string) (webVulnReport, error) {
	result := webVulnReport{Platform: runtime.GOOS + "/" + runtime.GOARCH, Findings: []webVulnerability{}}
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
		if err == io.EOF {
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
	groups := make(map[key]*webVulnerability)
	for _, f := range findings {
		sink := f.Trace[0]
		k := key{f.OSV, sink.Module, sink.Version}
		v := groups[k]
		if v == nil {
			v = &webVulnerability{
				ID: display.Text(f.OSV), Summary: summaries[f.OSV], Module: display.Text(sink.Module),
				Version: display.Text(sink.Version), Level: "required",
				Locations: []webVulnLocation{},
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
		slices.SortFunc(v.Locations, func(a, b webVulnLocation) int { return compareLocations(a.webLocation, b.webLocation) })
		v.Locations = slices.Compact(v.Locations)
		result.Findings = append(result.Findings, *v)
	}
	slices.SortFunc(result.Findings, func(a, b webVulnerability) int {
		return cmp.Or(cmp.Compare(a.Level, b.Level), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Module, b.Module), cmp.Compare(a.Version, b.Version))
	})
	slices.Sort(result.Unversioned)
	result.Unversioned = slices.Compact(result.Unversioned)
	return result, nil
}
