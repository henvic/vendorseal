package webui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// The comparison only uses package membership, capability names, and coverage.
type capabilityBaseline map[string]baselinePackage

type baselinePackage struct {
	Names       []string `json:"names,omitempty"`
	Unavailable string   `json:"unavailable,omitempty"`
}

func (a *webAPI) scanCapabilityBaseline(ctx context.Context, tools *scanIdentity, r *review.Session, match *capabilityMatch) (capabilityBaseline, error) {
	tmp, err := os.MkdirTemp("", "vendorseal-capslock-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	p, err := r.StageBase(ctx, tmp)
	if err != nil {
		return nil, err
	}
	inputs := scanInputs{tools: tools, project: p}
	cache := openCapabilityCache(a.userCacheDir, r.RepoRoot())
	var key [sha256.Size]byte
	if cache != nil {
		defer cache.Close()
		key, err = inputs.cacheKey(ctx)
		if err != nil {
			cache = nil
		} else if base := readBaseline(cache, key); base != nil {
			return base, ctx.Err()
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
	base := make(capabilityBaseline, len(reports))
	for pkg, report := range reports {
		entry := baselinePackage{Unavailable: report.Unavailable}
		for _, c := range report.Capabilities {
			entry.Names = append(entry.Names, c.Name)
		}
		// Capabilities are sorted by name and then by direct/transitive type.
		entry.Names = slices.Compact(entry.Names)
		base[pkg] = entry
	}
	if cache != nil && ctx.Err() == nil {
		writeBaseline(cache, key, base)
	}
	return base, nil
}

// A working scan and its baseline comparisons run sequentially. Share the
// binary hashes across these stages, rechecking files on each new stage.
type scanIdentity struct {
	binary string
	files  map[string]binaryHash
}

type binaryHash struct {
	info os.FileInfo
	sum  [sha256.Size]byte
}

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

type scanInputs struct {
	tools   *scanIdentity
	project *review.ScanProject
	module  bool
	config  []byte
}

// Go settings belong to a stage and can change when preparation switches
// it between module mode and GOPATH. Both cache uses share that measurement.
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
	io.WriteString(h, "capslock-baseline-v2\x00")
	h.Write(source[:])
	h.Write(config)
	return [sha256.Size]byte(h.Sum(nil)), nil
}

func openCapabilityCache(userCacheDir, repo string) *os.Root {
	root, _ := openPrivateDir(userCacheDir, repo, "capslock", true)
	return root
}

// A slot collision evicts an old result. Binding the checksum to the entire
// input key makes a collision or a damaged entry a cache miss.
const baselineLimit = 2 << 20

func baselineSlot(key [sha256.Size]byte) string { return fmt.Sprintf("%02x", key[0]%32) }

func readBaseline(root *os.Root, key [sha256.Size]byte) capabilityBaseline {
	body := readCacheEntry(root, baselineSlot(key), key, baselineLimit)
	var base capabilityBaseline
	if body == nil || json.Unmarshal(body, &base) != nil {
		return nil
	}
	return base
}

func writeBaseline(root *os.Root, key [sha256.Size]byte, base capabilityBaseline) {
	body, err := json.Marshal(base)
	if err == nil {
		writeCacheEntry(root, baselineSlot(key), key, body, baselineLimit)
	}
}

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

func writeCacheEntry(root *os.Root, name string, key [sha256.Size]byte, body []byte, limit int) {
	if len(body)+sha256.Size > limit {
		return
	}
	tmp := ".tmp-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return
	}
	defer root.Remove(tmp)
	sum := cacheChecksum(key, body)
	if _, err = f.Write(sum[:]); err == nil {
		_, err = f.Write(body)
	}
	if closeErr := f.Close(); err == nil && closeErr == nil {
		root.Rename(tmp, name)
	}
}

func cacheChecksum(key [sha256.Size]byte, body []byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write(key[:])
	h.Write(body)
	return [sha256.Size]byte(h.Sum(nil))
}
