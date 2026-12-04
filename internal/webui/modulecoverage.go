package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// The inventory is pinned for the lifetime of the server. Run records are
// published by rename, so their directory changes whenever a checkpoint does.
type moduleCoverage struct {
	mu      sync.Mutex
	updated time.Time
	modules map[string]bool
}

func (c *moduleCoverage) invalidate() {
	c.mu.Lock()
	c.modules = nil
	c.mu.Unlock()
}

func (a *webAPI) analyzedModules(ctx context.Context) (map[string]bool, error) {
	cache := &a.coverage
	cache.mu.Lock()
	defer cache.mu.Unlock()
	root, err := a.checklist.open("agent-runs", false)
	if errors.Is(err, fs.ErrNotExist) {
		cache.modules = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	now := time.Now()
	info, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	modTime := info.ModTime()
	if cache.modules != nil && modTime.Equal(cache.updated) {
		return cache.modules, nil
	}
	keys := make(map[string][]string)
	if len(a.modules) > 0 {
		ids, err := a.scopeFiles(webAIRequest{Scope: "modules", Modules: slices.Collect(maps.Keys(a.modules)), IncludeUnchangedModules: true})
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			name := a.index.Files[id].Module
			keys[name] = append(keys[name], a.files[id].ComparisonID())
		}
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	covered := make(map[string]bool)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || !jobIDPattern.MatchString(id) {
			continue
		}
		f, err := root.Open(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// Decode only the checklist and module outcomes. Older or incomplete
		// records without positive evidence leave modules eligible for review.
		var summary runSummary
		var record struct {
			Checkpoint *runCheckpoint
			Modules    []webAIJob
		}
		dec := json.NewDecoder(f)
		valid := dec.Decode(&summary) == nil && summary.ID == id && dec.Decode(&record) == nil
		f.Close()
		if !valid || record.Checkpoint == nil {
			continue
		}
		for _, m := range record.Modules {
			files := keys[m.Target]
			if covered[m.Target] || len(files) == 0 || m.State != "complete" || m.Skipped != 0 ||
				m.Total != len(files) || m.Reviewed != m.Total {
				continue
			}
			all := true
			for _, key := range files {
				if !record.Checkpoint.Files[key] {
					all = false
					break
				}
			}
			if all {
				covered[m.Target] = true
			}
		}
	}
	// Avoid pinning a directory mtime still within the current filesystem
	// timestamp tick, where another rename could leave it unchanged.
	if now.Sub(modTime) >= 2*time.Second {
		cache.modules, cache.updated = covered, modTime
	} else {
		cache.modules = nil
	}
	return covered, nil
}
