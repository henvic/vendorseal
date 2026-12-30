package analysis

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"unique"

	"github.com/henvic/vendorseal/internal/display"
)

// Size limits in bytes for a cached working capability scan entry: the
// compressed on-disk slot size (including its checksum) and the decoded JSON
// stream budget.
const (
	workingCacheLimit = 4 << 20 // per slot, including the checksum
	workingJSONLimit  = 32 << 20
)

// workingSlot maps key to one of 8 versioned hex slot filenames for cached
// working capability scans.
func workingSlot(key [sha256.Size]byte) string { return fmt.Sprintf("work-v1-%02x", key[0]%8) }

// workingReport returns the working CapabilityScan for p, loading from cache
// when available and otherwise running Capslock and caching full-scan results.
func (p *capabilityProject) workingReport(ctx context.Context, inputs *scanInputs, cache *os.Root, log *slog.Logger) (CapabilityScan, error) {
	log = loggerOrDiscard(log)
	platform := p.Target().String()
	var key [sha256.Size]byte
	if cache != nil && len(p.targets) > 0 {
		var err error
		key, err = inputs.cacheKey(ctx)
		if err != nil {
			log.Debug("working capability cache key failed", slog.String("error", display.Text(err.Error())))
			cache = nil
		} else if scan := readWorking(cache, key, p.targets, platform); scan.Packages != nil {
			// Preparation supplies the current reasons for skipped packages.
			maps.Copy(p.reports, scan.Packages)
			scan.Packages = p.reports
			scan.Platform = platform
			p.fullScan = true
			return scan, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return CapabilityScan{}, err
	}
	chains := chainBuilder{ids: make(map[chainLink]int)}
	work, err := p.scan(ctx, inputs.tools.binary, &chains)
	if err != nil {
		return CapabilityScan{}, err
	}
	scan := CapabilityScan{Platform: platform, Packages: work, chains: chains.links}
	if cache != nil && p.fullScan && ctx.Err() == nil {
		if writeErr := writeWorking(cache, key, p.targets, scan); writeErr != nil {
			log.Debug("working capability cache write failed", slog.String("slot", workingSlot(key)), slog.String("error", display.Text(writeErr.Error())))
		}
	}
	return scan, ctx.Err()
}

// workingHeader is the leading record of a cached working capability stream.
// Each compressed JSON stream starts with workingHeader, followed by Links
// cachedLink records in ID order and one cachedPackage per sorted scan target.
// Only working evidence is stored; gains are computed against the current base.
type workingHeader struct {
	Version int
	Links   int
}

// workingVersion is the on-disk format version for cached working capability
// streams. Version 6 reflects documentation links using the vendored version in
// workspaces.
const workingVersion = 6

// cachedLink is the serialized JSON form of a chainLink in the working cache.
type cachedLink struct {
	Symbol Symbol
	Next   int
}

// cachedPackage is the serialized JSON record of one analyzed package's working
// capabilities in the working cache.
type cachedPackage struct {
	Path            string
	LocationWarning string `json:",omitempty"`
	Capabilities    []Capability
}

// readWorking loads and validates a gzip-compressed working CapabilityScan for
// key and targets from root, returning the zero CapabilityScan on a miss or
// malformed entry.
func readWorking(root *os.Root, key [sha256.Size]byte, targets []string, platform string) CapabilityScan {
	body := readCacheEntry(root, workingSlot(key), key, workingCacheLimit)
	z, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return CapabilityScan{}
	}
	defer z.Close()
	raw := &io.LimitedReader{R: z, N: workingJSONLimit + 1}
	dec := json.NewDecoder(raw)
	var header workingHeader
	if dec.Decode(&header) != nil || header.Version != workingVersion || header.Links < 0 {
		return CapabilityScan{}
	}
	scan := CapabilityScan{Platform: platform, Packages: make(CapabilityReports, len(targets))}
	for i := range header.Links {
		var link cachedLink
		if dec.Decode(&link) != nil || link.Next < 0 || link.Next > i {
			return CapabilityScan{}
		}
		scan.chains = append(scan.chains, chainLink{unique.Make(link.Symbol), link.Next})
	}
	for _, path := range targets {
		var pkg cachedPackage
		if dec.Decode(&pkg) != nil || pkg.Path != path || pkg.Capabilities == nil {
			return CapabilityScan{}
		}
		for _, c := range pkg.Capabilities {
			for _, loc := range c.Locations {
				if loc.ChainID < 0 || loc.ChainID > header.Links {
					return CapabilityScan{}
				}
			}
		}
		scan.Packages[path] = CapabilityReport{Platform: platform, Capabilities: pkg.Capabilities, LocationWarning: pkg.LocationWarning}
	}
	// Reading to EOF also verifies the gzip trailer and the decoded size.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) || raw.N == 0 {
		return CapabilityScan{}
	}
	return scan
}

// writeWorking gzip-compresses scan's call chains and per-target working
// capabilities and stores them in root under key's working slot.
func writeWorking(root *os.Root, key [sha256.Size]byte, targets []string, scan CapabilityScan) error {
	var body bytes.Buffer
	z, _ := gzip.NewWriterLevel(&cacheWriter{&body, workingCacheLimit - sha256.Size}, gzip.BestSpeed)
	enc := json.NewEncoder(&cacheWriter{z, workingJSONLimit})
	if err := enc.Encode(workingHeader{Version: workingVersion, Links: len(scan.chains)}); err != nil {
		return err
	}
	for _, link := range scan.chains {
		if err := enc.Encode(cachedLink{link.symbol.Value(), link.next}); err != nil {
			return err
		}
	}
	for _, path := range targets {
		report := scan.Packages[path]
		if err := enc.Encode(cachedPackage{Path: path, Capabilities: report.Capabilities, LocationWarning: report.LocationWarning}); err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	return writeCacheEntry(root, workingSlot(key), key, body.Bytes(), workingCacheLimit)
}

// cacheWriter wraps an io.Writer with a byte budget, stopping encoding as soon
// as either the plain or compressed limit is exceeded.
type cacheWriter struct {
	w    io.Writer
	left int
}

// Write writes p to the underlying writer or returns io.ErrShortWrite if p
// would exceed the remaining byte budget.
func (w *cacheWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		return 0, io.ErrShortWrite
	}
	n, err := w.w.Write(p)
	w.left -= n
	return n, err
}
