package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/tool"
)

type VersionUpdate struct {
	Path   string `json:"path"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

// VersionReport contains only newer releases and exceptions. Checked includes
// modules already at the newest version Go would select on their current path.
type VersionReport struct {
	Checked   int             `json:"checked"`
	Newer     []VersionUpdate `json:"newer,omitempty"`
	Unchecked []string        `json:"unchecked,omitempty"`
	Replaced  []string        `json:"replaced,omitempty"`
}

// The inventory may come from a hand-edited vendor/modules.txt. Only put
// single module paths and pinned versions into the temporary requirements.
var versionCheckPath = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._~+/-]*$`)
var versionCheckVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+[-+.a-zA-Z0-9]*$`)

// NewerVersions checks the review's captured versions without copying sources,
// resolving a combined upgrade, or running any package builds.
func (r *Session) NewerVersions(ctx context.Context, files []Change) (VersionReport, error) {
	var report VersionReport
	current := map[string]string{}
	for _, c := range files {
		if c.NewVersion != "" && c.Module != "vendor" {
			current[c.Module] = c.NewVersion
		}
	}
	var queries []VersionUpdate
	for _, path := range slices.Sorted(maps.Keys(current)) {
		version := current[path]
		switch {
		case strings.Contains(version, "=>"):
			report.Replaced = append(report.Replaced, display.Text(path))
		case !versionCheckPath.MatchString(path) || strings.Contains(path, "//") || !versionCheckVersion.MatchString(version):
			report.Unchecked = append(report.Unchecked, display.Text(path))
		default:
			queries = append(queries, VersionUpdate{Path: path, Before: version})
		}
	}
	if len(queries) == 0 {
		return report, nil
	}

	// Go processes explicit @upgrade queries serially. Split the work across
	// a bounded number of Go processes, keeping results in inventory order.
	tools := tool.SearchPath(r.repo).ForGo()
	const parallel = 6
	size := (len(queries) + parallel - 1) / parallel
	var wg sync.WaitGroup
	var firstErr error
	var once sync.Once
	for batch := range slices.Chunk(queries, size) {
		wg.Go(func() {
			if err := checkVersions(ctx, tools, batch); err != nil {
				once.Do(func() { firstErr = err })
			}
		})
	}
	wg.Wait()
	for _, query := range queries {
		if query.After == "" {
			report.Unchecked = append(report.Unchecked, query.Path)
			continue
		}
		report.Checked++
		if query.After != query.Before {
			report.Newer = append(report.Newer, query)
		}
	}
	if report.Checked == 0 && firstErr != nil {
		return report, firstErr
	}
	return report, ctx.Err()
}

func checkVersions(ctx context.Context, tools tool.Path, batch []VersionUpdate) error {
	dir, err := os.MkdirTemp("", "vendorseal-versions-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// Give Go the current versions so @upgrade won't suggest a downgrade
	// from a newer pseudo-version. Keep the project's module files untouched.
	var mod strings.Builder
	mod.WriteString("module vendorseal.invalid/check\n\ngo 1.23\n")
	args := []string{"-e", "-json"}
	for _, query := range batch {
		fmt.Fprintf(&mod, "require %s %s\n", query.Path, query.Before)
		args = append(args, query.Path+"@upgrade")
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod.String()), 0600); err != nil {
		return err
	}
	out, err := snapshotGo(ctx, tools, dir, "off", "list", "-m", args...)
	if err != nil {
		return err
	}
	versions := make(map[string]string, len(batch))
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var m struct {
			Path, Version string
			Error         *struct{}
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if m.Error == nil {
			versions[m.Path] = m.Version
		}
	}
	for i, query := range batch {
		batch[i].After = versions[query.Path]
	}
	return nil
}
