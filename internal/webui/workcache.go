package webui

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"unique"
)

const (
	workingCacheLimit = 4 << 20 // per slot, including the checksum
	workingJSONLimit  = 32 << 20
)

func workingSlot(key [sha256.Size]byte) string { return fmt.Sprintf("work-v1-%02x", key[0]%8) }

func (p *capabilityProject) workingReport(ctx context.Context, inputs *scanInputs, cache *os.Root) (capabilityScan, error) {
	var key [sha256.Size]byte
	if cache != nil && len(p.targets) > 0 {
		var err error
		key, err = inputs.cacheKey(ctx)
		if err != nil {
			cache = nil
		} else if scan := readWorking(cache, key, p.targets); scan.packages != nil {
			// Preparation supplies the current reasons for skipped packages.
			maps.Copy(p.reports, scan.packages)
			scan.packages = p.reports
			p.fullScan = true
			return scan, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return capabilityScan{}, err
	}
	chains := chainBuilder{ids: make(map[chainLink]int)}
	work, err := p.scan(ctx, inputs.tools.binary, &chains)
	if err != nil {
		return capabilityScan{}, err
	}
	scan := capabilityScan{packages: work, chains: chains.links}
	if cache != nil && p.fullScan && ctx.Err() == nil {
		writeWorking(cache, key, p.targets, scan)
	}
	return scan, ctx.Err()
}

// Each compressed JSON stream starts with its format version, link count and links
// in ID order, followed by one record per sorted scan target. Only working
// evidence is stored. Gains are computed against the current review's base.
type workingHeader struct {
	Version int
	Links   int
}

const workingVersion = 6 // documentation links use the vendored version in workspaces

type cachedLink struct {
	Symbol webSymbol
	Next   int
}

type cachedPackage struct {
	Path            string
	LocationWarning string `json:",omitempty"`
	Capabilities    []webCapability
}

func readWorking(root *os.Root, key [sha256.Size]byte, targets []string) capabilityScan {
	body := readCacheEntry(root, workingSlot(key), key, workingCacheLimit)
	z, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return capabilityScan{}
	}
	defer z.Close()
	raw := &io.LimitedReader{R: z, N: workingJSONLimit + 1}
	dec := json.NewDecoder(raw)
	var header workingHeader
	if dec.Decode(&header) != nil || header.Version != workingVersion || header.Links < 0 {
		return capabilityScan{}
	}
	scan := capabilityScan{packages: make(capabilityReports, len(targets))}
	for i := range header.Links {
		var link cachedLink
		if dec.Decode(&link) != nil || link.Next < 0 || link.Next > i {
			return capabilityScan{}
		}
		scan.chains = append(scan.chains, chainLink{unique.Make(link.Symbol), link.Next})
	}
	for _, path := range targets {
		var pkg cachedPackage
		if dec.Decode(&pkg) != nil || pkg.Path != path || pkg.Capabilities == nil {
			return capabilityScan{}
		}
		for _, c := range pkg.Capabilities {
			for _, loc := range c.Locations {
				if loc.ChainID < 0 || loc.ChainID > header.Links {
					return capabilityScan{}
				}
			}
		}
		scan.packages[path] = webCapabilityReport{Platform: capabilityPlatform, Capabilities: pkg.Capabilities, LocationWarning: pkg.LocationWarning}
	}
	// Reading to EOF also verifies the gzip trailer and the decoded size.
	if _, err := dec.Token(); err != io.EOF || raw.N == 0 {
		return capabilityScan{}
	}
	return scan
}

func writeWorking(root *os.Root, key [sha256.Size]byte, targets []string, scan capabilityScan) {
	var body bytes.Buffer
	z, _ := gzip.NewWriterLevel(&cacheWriter{&body, workingCacheLimit - sha256.Size}, gzip.BestSpeed)
	enc := json.NewEncoder(&cacheWriter{z, workingJSONLimit})
	if enc.Encode(workingHeader{Version: workingVersion, Links: len(scan.chains)}) != nil {
		return
	}
	for _, link := range scan.chains {
		if enc.Encode(cachedLink{link.symbol.Value(), link.next}) != nil {
			return
		}
	}
	for _, path := range targets {
		report := scan.packages[path]
		if enc.Encode(cachedPackage{Path: path, Capabilities: report.Capabilities, LocationWarning: report.LocationWarning}) != nil {
			return
		}
	}
	if z.Close() == nil {
		writeCacheEntry(root, workingSlot(key), key, body.Bytes(), workingCacheLimit)
	}
}

// Stop encoding as soon as either the plain or compressed budget is spent.
type cacheWriter struct {
	w    io.Writer
	left int
}

func (w *cacheWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		return 0, io.ErrShortWrite
	}
	n, err := w.w.Write(p)
	w.left -= n
	return n, err
}
