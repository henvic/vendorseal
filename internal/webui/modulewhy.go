package webui

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// moduleDependency describes how a reviewed module is declared in go.mod
// (Direct, Indirect, Unlisted, or Unavailable) and where it appears.
type moduleDependency struct {
	Kind string `json:"kind"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	name string
	base bool
}

// moduleDependencies maps each reviewed module in r.Inventory to its manifest
// requirement metadata.
func moduleDependencies(ctx context.Context, r *review.Session, selected string) map[string]moduleDependency {
	modules := make(map[string]moduleDependency)
	requirements := make(map[bool]map[string]review.Requirement)
	for _, c := range r.Inventory {
		if c.Module == "vendor" || selected != "" && c.Module != selected {
			continue
		}
		key := display.Text(c.Module)
		if _, ok := modules[key]; ok {
			continue
		}
		removed := c.NewVersion == "" && c.OldVersion != ""
		reqs, loaded := requirements[removed]
		if !loaded {
			// A vendor-only revision can lack a readable project manifest.
			reqs, _ = r.Requirements(ctx, removed)
			requirements[removed] = reqs
		}
		dep := moduleDependency{name: c.Module, base: removed, Kind: "Unavailable"}
		if req, ok := reqs[c.Module]; ok {
			dep.Kind = "Direct"
			if req.Indirect {
				dep.Kind = "Indirect"
			}
			dep.File, dep.Line = display.Text(req.File), req.Line
		} else if reqs != nil {
			dep.Kind = "Unlisted"
		}
		modules[key] = dep
	}
	return modules
}

// moduleWhy is the JSON response for POST /api/module-why, describing the
// shortest import chain explaining why a module is required.
type moduleWhy struct {
	Packages []string `json:"packages,omitempty"`
	Tool     bool     `json:"tool,omitempty"`
	Platform string   `json:"platform"`
}

// serveModuleWhy handles POST /api/module-why, resolving why the requested
// module is imported for the active analysis target.
func (a *webAPI) serveModuleWhy(w http.ResponseWriter, r *http.Request) {
	dep, ok := a.index.ModuleDependencies[r.URL.Query().Get("module")]
	if !ok {
		webJSON(w, nil, webError{http.StatusNotFound, errors.New("unknown module")})
		return
	}
	scanner := &a.workingImports
	stage := a.shared.review.StageWorking
	if dep.base {
		scanner = &a.baseImports
		stage = a.shared.review.StageBase
	}
	target := a.target.Normalize()
	resume := pauseWriteDeadline(w)
	defer resume()
	paths, err := scanner.projectReport(a, r, webScanTimeout, func(ctx context.Context, _ string, _ *review.Session) (map[string]review.ImportPath, error) {
		tmp, err := os.MkdirTemp("", "vendorseal-imports-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		p, err := stage(ctx, tmp, target)
		if err != nil {
			return nil, err
		}
		return p.ImportPaths(ctx)
	})
	resume()
	path := paths[dep.name]
	why := moduleWhy{Tool: path.Tool, Platform: target.String()}
	for _, pkg := range path.Packages {
		why.Packages = append(why.Packages, display.Text(pkg))
	}
	webJSON(w, why, err)
}
