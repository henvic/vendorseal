package analysis

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// capabilityBaseline maps package import paths to their cached base capability
// summaries. Comparisons only use package membership, capability names, and
// coverage.
type capabilityBaseline map[string]baselinePackage

// baselinePackage records the deduplicated capability names and coverage error
// for a single package in a baseline scan.
type baselinePackage struct {
	Names       []string `json:"names,omitempty"`
	Unavailable string   `json:"unavailable,omitempty"`
}

// scanCapabilityBaseline computes the capabilityBaseline for the review base of
// target, using the on-disk cache or reusing working reports from match when
// inputs are unchanged before falling back to running Capslock on a staged base.
func scanCapabilityBaseline(ctx context.Context, tools *scanIdentity, r *review.Session, target review.Target, userCacheDir string, match *capabilityMatch, log *slog.Logger) (capabilityBaseline, error) {
	log = loggerOrDiscard(log)
	tmp, err := os.MkdirTemp("", "vendorseal-capslock-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	p, err := r.StageBase(ctx, tmp, target)
	if err != nil {
		return nil, err
	}
	inputs := scanInputs{tools: tools, project: p}
	cache, cacheErr := openCapabilityCache(userCacheDir, r.RepoRoot())
	if cacheErr != nil && userCacheDir != "" {
		log.Debug("baseline capability cache unavailable", slog.String("error", display.Text(cacheErr.Error())))
	}
	var key [sha256.Size]byte
	if cache != nil {
		defer cache.Close()
		key, err = inputs.cacheKey(ctx)
		if err != nil {
			log.Debug("baseline capability cache key failed", slog.String("error", display.Text(err.Error())))
			cache = nil
		} else {
			base, readErr := readBaseline(cache, key)
			if base != nil {
				return base, ctx.Err()
			}
			if readErr != nil {
				log.Debug("baseline capability cache miss/corrupt", slog.String("slot", baselineSlot(key)), slog.String("error", display.Text(readErr.Error())))
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	project, err := prepareCapabilities(ctx, r, p, true)
	if err != nil {
		return nil, err
	}
	reports := project.reports
	if match != nil && match.matches(ctx, &inputs, project) {
		for _, pkg := range project.targets {
			reports[pkg] = match.project.reports[pkg]
		}
	} else {
		reports, err = project.scan(ctx, tools.binary, nil)
		if err != nil {
			return nil, err
		}
	}
	base := buildCapabilityBaseline(reports)
	if cache != nil && ctx.Err() == nil {
		if writeErr := writeBaseline(cache, key, base); writeErr != nil {
			log.Debug("baseline capability cache write failed", slog.String("slot", baselineSlot(key)), slog.String("error", display.Text(writeErr.Error())))
		}
	}
	return base, nil
}

// buildCapabilityBaseline extracts a compact capabilityBaseline from reports,
// deduplicating capability names and treating build-excluded packages as empty.
func buildCapabilityBaseline(reports CapabilityReports) capabilityBaseline {
	base := make(capabilityBaseline, len(reports))
	for pkg, report := range reports {
		if report.Excluded {
			// A package excluded by build constraints in base had no compiled
			// code for this target; treat its baseline capabilities as empty.
			base[pkg] = baselinePackage{}
			continue
		}
		entry := baselinePackage{Unavailable: report.Unavailable}
		for _, c := range report.Capabilities {
			entry.Names = append(entry.Names, c.Name)
		}
		// Capabilities are sorted by name and then by direct/transitive type.
		entry.Names = slices.Compact(entry.Names)
		base[pkg] = entry
	}
	return base
}

// scanIdentity holds the Capslock binary path and cached SHA-256 digests of
// toolchain binaries shared across sequential working and baseline scan stages,
// rechecking file metadata on each stage.
type scanIdentity struct {
	binary string
	files  map[string]binaryHash
}

// binaryHash pairs cached os.FileInfo metadata with the SHA-256 digest of a
// tool binary so unchanged binaries avoid rehashing.
type binaryHash struct {
	info os.FileInfo
	sum  [sha256.Size]byte
}

// hash returns the SHA-256 digest of the executable at path, reusing the
// cached digest when the file identity, modification time, and size match.
func (id *scanIdentity) hash(path string) ([sha256.Size]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	if saved, ok := id.files[path]; ok && os.SameFile(info, saved.info) &&
		info.ModTime().Equal(saved.info.ModTime()) && info.Size() == saved.info.Size() {
		return saved.sum, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [sha256.Size]byte{}, err
	}
	sum := [sha256.Size]byte(h.Sum(nil))
	if id.files == nil {
		id.files = make(map[string]binaryHash)
	}
	id.files[path] = binaryHash{info, sum}
	return sum, nil
}

// scanInputs groups the tool identity and staged project needed to compute
// Go environment settings and cache keys for a capability scan stage.
type scanInputs struct {
	tools   *scanIdentity
	project *review.ScanProject
	module  bool
	config  []byte
}

// settings returns a canonical byte slice of the Go environment, workspace
// mode, and go/Capslock binary digests for the current stage, recomputing it
// if preparation switches between module mode and GOPATH.
func (in *scanInputs) settings(ctx context.Context) ([]byte, error) {
	module := in.project.InModuleMode()
	if in.config != nil && in.module == module {
		return in.config, nil
	}
	cmd := in.project.GoCommand(ctx, "env", "-json", "GOVERSION", "GOROOT", "GOOS", "GOARCH", "CGO_ENABLED",
		"GOFLAGS", "GOEXPERIMENT", "GOFIPS140", "GOAMD64", "GO386", "GOARM", "GOARM64", "GOMIPS", "GOMIPS64",
		"GOPPC64", "GORISCV64", "GOWASM", "GODEBUG")
	config, err := tool.Output(cmd)
	if err != nil {
		return nil, err
	}
	if in.project.WorkspaceDisabled() {
		config = append(config, "\x00gowork=off"...)
	} else {
		config = append(config, "\x00gowork=on"...)
	}
	for _, path := range []string{cmd.Path, in.tools.binary} {
		sum, err := in.tools.hash(path)
		if err != nil {
			return nil, err
		}
		config = append(config, 0)
		config = append(config, path...)
		config = append(config, 0)
		config = append(config, sum[:]...)
	}
	in.module, in.config = module, config
	return config, nil
}

// cacheKey hashes the cache format version, staged source digest, and Go tool
// settings into a SHA-256 key identifying the scan inputs.
func (in *scanInputs) cacheKey(ctx context.Context) ([sha256.Size]byte, error) {
	source, err := in.project.SourceDigest(ctx)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	config, err := in.settings(ctx)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	h := sha256.New()
	io.WriteString(h, "capslock-baseline-v3\x00")
	h.Write(source[:])
	h.Write(config)
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// openCapabilityCache opens or creates the private on-disk directory used to
// cache Capslock scan results for repo.
func openCapabilityCache(userCacheDir, repo string) (*os.Root, error) {
	return review.OpenPrivateDir(userCacheDir, repo, "capslock", true)
}

// baselineLimit is the maximum on-disk size in bytes of a baseline cache entry,
// including its leading SHA-256 checksum.
const baselineLimit = 2 << 20

// baselineSlot maps key to one of 32 fixed hex slot filenames. A slot collision
// evicts the previous entry and becomes a cache miss via the keyed checksum.
func baselineSlot(key [sha256.Size]byte) string { return fmt.Sprintf("%02x", key[0]%32) }

// readBaseline loads and unmarshals the cached capabilityBaseline for key from
// root, returning (nil, nil) on a cache miss.
func readBaseline(root *os.Root, key [sha256.Size]byte) (capabilityBaseline, error) {
	body := readCacheEntry(root, baselineSlot(key), key, baselineLimit)
	if body == nil {
		return nil, nil
	}
	var base capabilityBaseline
	if err := json.Unmarshal(body, &base); err != nil {
		return nil, err
	}
	return base, nil
}

// writeBaseline marshals base and stores it in root under the slot for key.
func writeBaseline(root *os.Root, key [sha256.Size]byte, base capabilityBaseline) error {
	body, err := json.Marshal(base)
	if err != nil {
		return err
	}
	return writeCacheEntry(root, baselineSlot(key), key, body, baselineLimit)
}

// readCacheEntry reads a regular cache file named name from root up to limit
// bytes and returns its payload if the leading keyed SHA-256 checksum matches.
func readCacheEntry(root *os.Root, name string, key [sha256.Size]byte, limit int) []byte {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(limit) || info.Size() <= sha256.Size {
		return nil
	}
	f, err := root.OpenFile(name, os.O_RDONLY|cacheReadFlags, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) <= sha256.Size || len(data) > limit {
		return nil
	}
	body := data[sha256.Size:]
	sum := cacheChecksum(key, body)
	if !bytes.Equal(sum[:], data[:sha256.Size]) {
		return nil
	}
	return body
}

// writeCacheEntry atomically writes a keyed SHA-256 checksum and body to name
// in root via a temporary file, failing if the total size exceeds limit.
func writeCacheEntry(root *os.Root, name string, key [sha256.Size]byte, body []byte, limit int) error {
	if len(body)+sha256.Size > limit {
		return errors.New("cache entry exceeds size limit")
	}
	tmp := ".tmp-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	sum := cacheChecksum(key, body)
	if _, err = f.Write(sum[:]); err == nil {
		_, err = f.Write(body)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// cacheChecksum computes the SHA-256 checksum binding body to key so slot
// collisions or corrupted cache entries are rejected as misses.
func cacheChecksum(key [sha256.Size]byte, body []byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write(key[:])
	h.Write(body)
	return [sha256.Size]byte(h.Sum(nil))
}
