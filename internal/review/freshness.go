package review

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"time"
)

// maxManifestHashBytes caps the manifest size read and SHA-256 hashed for staleness checks.
const maxManifestHashBytes = 16 << 20

// manifestState records a manifest file's existence, size, modification time,
// and bounded SHA-256 content hash.
type manifestState struct {
	exists  bool
	size    int64
	modTime time.Time
	hashed  bool
	sum     [sha256.Size]byte
}

// manifestSnapshot records a working-tree dependency manifest's state when a session opened.
type manifestSnapshot struct {
	label string
	path  string // repo-relative OS path opened under os.OpenRoot(repo)
	manifestState
}

// readManifestState stats a regular manifest file under root and hashes its
// contents when within maxManifestHashBytes.
func readManifestState(root *os.Root, rel string) manifestState {
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return manifestState{}
	}
	if info.Size() > maxManifestHashBytes {
		return manifestState{exists: true, size: info.Size(), modTime: info.ModTime()}
	}
	f, err := root.Open(rel)
	if err != nil {
		return manifestState{}
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return manifestState{}
	}
	if fi.Size() > maxManifestHashBytes {
		return manifestState{exists: true, size: fi.Size(), modTime: fi.ModTime()}
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxManifestHashBytes+1))
	if err != nil {
		return manifestState{}
	}
	if n > maxManifestHashBytes {
		return manifestState{exists: true, size: fi.Size(), modTime: fi.ModTime()}
	}
	state := manifestState{exists: true, size: n, modTime: fi.ModTime(), hashed: true}
	h.Sum(state.sum[:0])
	return state
}

// snapshotManifest captures the current disk state of manifest rel under root with display label.
func snapshotManifest(root *os.Root, label, rel string) manifestSnapshot {
	return manifestSnapshot{
		label:         label,
		path:          rel,
		manifestState: readManifestState(root, rel),
	}
}

// changed reports whether m's manifest file on disk differs from the state
// captured when the session opened.
func (m manifestSnapshot) changed(root *os.Root) bool {
	cur := readManifestState(root, m.path)
	if m.exists != cur.exists {
		return true
	}
	if !cur.exists {
		return false
	}
	if m.hashed && cur.hashed {
		return m.sum != cur.sum
	}
	return m.hashed != cur.hashed || m.size != cur.size || !m.modTime.Equal(cur.modTime)
}

// manifestLabel formats repoRel as a slash-separated path relative to projRel when possible.
func manifestLabel(projRel, repoRel string) string {
	if projRel != "" && projRel != "." {
		if rel, err := filepath.Rel(projRel, repoRel); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(repoRel)
}

// readBoundedRegularFile reads a regular file under root if it is at most
// maxManifestHashBytes bytes.
func readBoundedRegularFile(root *os.Root, rel string) ([]byte, bool) {
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxManifestHashBytes {
		return nil, false
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxManifestHashBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxManifestHashBytes+1))
	if err != nil || len(data) > maxManifestHashBytes {
		return nil, false
	}
	return data, true
}

// captureManifests snapshots working-tree go.work, go.mod, go.sum, and
// vendor/modules.txt files relevant to staleness detection.
func (r *Session) captureManifests(ctx context.Context) []manifestSnapshot {
	if !r.target.live || r.repo == "" {
		return nil
	}
	root, err := os.OpenRoot(r.repo)
	if err != nil {
		return nil
	}
	defer root.Close()

	rel := filepath.Clean(r.target.rel)
	if rel == "" {
		rel = "."
	}
	seen := make(map[string]bool)
	var entries []manifestSnapshot
	add := func(repoRel string) manifestSnapshot {
		clean := filepath.Clean(repoRel)
		if !filepath.IsLocal(clean) || seen[clean] {
			return manifestSnapshot{}
		}
		seen[clean] = true
		entry := snapshotManifest(root, manifestLabel(rel, clean), clean)
		entries = append(entries, entry)
		return entry
	}

	workOff := r.env.DisableWorkspace
	if !workOff {
		ownWork := add(filepath.Join(rel, "go.work"))
		add(filepath.Join(rel, "go.work.sum"))
		// When launched from a directory nested inside the resolved project or
		// workspace, creating a nearer go.work can switch dependency trees on reload.
		if startRel := filepath.Clean(r.startRel); startRel != "" && startRel != "." && filepath.IsLocal(startRel) && startRel != rel {
			if sub, err := filepath.Rel(rel, startRel); err == nil && filepath.IsLocal(sub) && sub != "." {
				for cur := startRel; cur != rel; cur = filepath.Dir(cur) {
					add(filepath.Join(cur, "go.work"))
					if cur == "." || cur == filepath.Dir(cur) {
						break
					}
				}
			}
		}
		// A nested non-vendored module without its own go.work can switch to an
		// enclosing workspace on reload. Monitor eligible ancestor go.work files
		// through the repository root, stopping at the first existing one.
		if !ownWork.exists && rel != "." && filepath.IsLocal(rel) && r.base.source != vendorSource && r.target.source != vendorSource {
			for anc := filepath.Dir(rel); ; anc = filepath.Dir(anc) {
				entry := add(filepath.Join(anc, "go.work"))
				if entry.exists || anc == "." || anc == filepath.Dir(anc) {
					break
				}
			}
		}
	}
	add(filepath.Join(rel, "go.mod"))
	add(filepath.Join(rel, "go.sum"))

	// In a workspace, also track each local member module's go.mod and go.sum.
	if !workOff {
		if data, ok := readBoundedRegularFile(root, filepath.Join(rel, "go.work")); ok {
			tools := r.SearchPath().ForGo()
			if work, err := parseManifest(ctx, tools, "work", data); err == nil {
				for _, use := range work.Use {
					if filepath.IsAbs(use.DiskPath) {
						continue
					}
					member := filepath.Join(rel, use.DiskPath)
					if !filepath.IsLocal(member) {
						continue
					}
					add(filepath.Join(member, "go.mod"))
					add(filepath.Join(member, "go.sum"))
				}
			}
		}
	}

	add(filepath.Join(rel, "vendor", "modules.txt"))
	return entries
}

// StaleManifests reports working-tree dependency manifests whose contents
// changed on disk since this session opened. For revision-range sessions, it
// always returns nil.
func (r *Session) StaleManifests() []string {
	if !r.target.live || len(r.manifests) == 0 || r.repo == "" {
		return nil
	}
	root, err := os.OpenRoot(r.repo)
	if err != nil {
		return nil
	}
	defer root.Close()

	var stale []string
	seen := make(map[string]bool)
	for _, entry := range r.manifests {
		if entry.changed(root) && !seen[entry.label] {
			seen[entry.label] = true
			stale = append(stale, entry.label)
		}
	}
	return stale
}
