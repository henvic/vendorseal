package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// optionalGoFile reports whether name is a test or documentation file that can
// be omitted from build-input comparisons when not embedded. In particular,
// vendor/modules.txt is not optional because it determines the scan roots.
func optionalGoFile(name string) bool {
	name = filepath.Base(name)
	if strings.HasSuffix(name, "_test.go") {
		return true
	}
	name = strings.ToLower(name)
	switch filepath.Ext(name) {
	case ".md", ".rst":
		return true
	case ".txt":
		name = strings.TrimSuffix(name, ".txt")
	}
	switch name {
	case "readme", "license", "licence", "copying", "notice", "authors", "changelog":
		return true
	}
	return false
}

// capabilityMatch captures a working scan's settings and project state so a
// baseline scan can reuse working reports when build inputs are identical.
type capabilityMatch struct {
	settings      []byte
	project       *capabilityProject
	vendorChanged bool
}

// baselineCandidate returns a capabilityMatch if r has a base revision and all
// reviewed changes affect only optionalGoFile paths, allowing baseline reuse to
// be checked later against the staged base.
func (p *capabilityProject) baselineCandidate(ctx context.Context, inputs *scanInputs, r *review.Session) *capabilityMatch {
	if !r.HasBase() || len(p.targets) == 0 {
		return nil
	}
	for _, c := range r.Changes {
		if !optionalGoFile(c.Path) {
			return nil
		}
	}
	settings, err := inputs.settings(ctx)
	if err != nil {
		return nil
	}
	return &capabilityMatch{settings: settings, project: p, vendorChanged: len(r.Changes) > 0}
}

// matches reports whether base has the same scan targets, Go tool settings, and
// effective build inputs as the working scan captured in m.
func (m *capabilityMatch) matches(ctx context.Context, inputs *scanInputs, base *capabilityProject) bool {
	work := m.project
	if !work.fullScan || !slices.Equal(work.targets, base.targets) {
		return false
	}
	settings, err := inputs.settings(ctx)
	if err != nil || !bytes.Equal(settings, m.settings) {
		return false
	}
	before, err := base.inputDigest(ctx, m.vendorChanged)
	if err != nil {
		return false
	}
	after, err := work.inputDigest(ctx, m.vendorChanged)
	return err == nil && after == before
}

// inputDigest hashes the staged build inputs for p without compiling packages.
// It omits non-embedded optionalGoFile entries when no native/cgo sources are
// present, and hashes all bytes otherwise because native builds may include
// arbitrary auxiliary files.
func (p *capabilityProject) inputDigest(ctx context.Context, vendorChanged bool) ([sha256.Size]byte, error) {
	const fields = "ImportPath,Standard,Dir,Incomplete,EmbedFiles,CgoFiles,CFiles,CXXFiles,MFiles,HFiles,FFiles,SFiles,SwigFiles,SwigCXXFiles,SysoFiles"
	stage, err := filepath.EvalSymlinks(p.stage)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	seen := make(map[string]bool)
	var embedded []os.FileInfo
	native := false
	err = runPackageBatches(p.targets, func(batch []string) error {
		out, err := tool.Output(p.GoCommand(ctx, append([]string{"list", "-deps", "-json=" + fields, "--"}, batch...)...))
		if err != nil {
			return err
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for dec.More() {
			var pkg struct {
				Standard, Incomplete                               bool
				Dir, ImportPath                                    string
				EmbedFiles                                         []string
				CgoFiles, CFiles, CXXFiles, MFiles, HFiles, FFiles []string
				SFiles, SwigFiles, SwigCXXFiles, SysoFiles         []string
			}
			if err := dec.Decode(&pkg); err != nil {
				return err
			}
			if pkg.Incomplete {
				return errors.New("incomplete Go package graph")
			}
			seen[pkg.ImportPath] = true
			if pkg.Standard {
				continue
			}
			dir, err := filepath.EvalSymlinks(pkg.Dir)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(stage, dir)
			if err != nil || !filepath.IsLocal(rel) {
				return errors.New("package outside the staged project")
			}
			if len(pkg.CgoFiles)+len(pkg.CFiles)+len(pkg.CXXFiles)+len(pkg.MFiles)+len(pkg.HFiles)+len(pkg.FFiles) > 0 ||
				len(pkg.SFiles)+len(pkg.SwigFiles)+len(pkg.SwigCXXFiles)+len(pkg.SysoFiles) > 0 {
				if vendorChanged {
					return errors.New("native build inputs may include a changed file")
				}
				native = true
			}
			for _, name := range pkg.EmbedFiles {
				if !optionalGoFile(strings.ToLower(name)) {
					continue
				}
				info, err := os.Stat(filepath.Join(pkg.Dir, name))
				if err != nil {
					return err
				}
				embedded = append(embedded, info)
			}
		}
		return nil
	})
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	for _, pkg := range p.targets {
		if !seen[pkg] {
			return [sha256.Size]byte{}, errors.New("missing package in Go dependency graph")
		}
	}
	var omit func(string) bool
	if !native {
		omit = func(name string) bool {
			if !optionalGoFile(name) {
				return false
			}
			if len(embedded) == 0 {
				return true
			}
			// Go and the directory walk may spell a name differently on a
			// case-insensitive filesystem. Compare the actual files.
			info, err := os.Stat(name)
			return err == nil && !slices.ContainsFunc(embedded, func(e os.FileInfo) bool { return os.SameFile(info, e) })
		}
	}
	return p.FilteredSourceDigest(ctx, omit)
}
