package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type scanProject struct {
	project  string // directory containing the reviewed vendor tree
	dir      string // module or first workspace member from which to invoke Go
	work     string
	gopath   string   // private GOPATH when the parent module metadata is unusable
	patterns []string // parent packages for the project vulnerability scan
	lines    map[string]int
	manifest []byte // reviewed vendor/modules.txt, when present
}

// Stage the parent packages with their manifests and uncommitted changes.
// Install the exact dependency sources captured for this review separately.
// The caller owns tmp and must keep it until all scanner commands finish.
func stageScanProject(ctx context.Context, r *review, tmp string) (*scanProject, error) {
	repo, rel, err := repoLocation(r.dir)
	if err != nil {
		return nil, err
	}
	src := filepath.Join(tmp, "repo")
	start := "."
	if _, err := os.Lstat(filepath.Join(repo, rel, "go.work")); errors.Is(err, fs.ErrNotExist) {
		start = rel // Standalone modules load their dependencies from vendor.
	} else if err != nil {
		return nil, err
	}
	if err := copyWorkingTree(ctx, repo, src, start, tmp, r.temp, filepath.Join(repo, rel, "vendor")); err != nil {
		return nil, err
	}
	lines, err := prepareScanSources(ctx, r, filepath.Join(tmp, "src"))
	if err != nil {
		return nil, err
	}
	return newScanProject(tmp, filepath.Join(src, rel), lines)
}

// Use the pinned Git tree for the parent module and workspace, including
// local replacements. The reviewed vendor bytes come from the same Git tree
// or from the base vendor snapshot already generated when opening the review.
func stageBaseScanProject(ctx context.Context, r *review, tmp string) (*scanProject, error) {
	repo, rel, err := repoLocation(r.dir)
	if err != nil {
		return nil, err
	}
	src := filepath.Join(tmp, "repo")
	if err := os.Mkdir(src, 0700); err != nil {
		return nil, err
	}
	if r.base != emptySource {
		if err := checkoutTree(ctx, repo, src, filepath.Join(tmp, "git"), r.tree); err != nil {
			return nil, err
		}
	}
	project := filepath.Join(src, rel)
	if r.base == vendorSource {
		// A checkout may have applied eol, ident, or working-tree-encoding
		// attributes. Use Git's stored blobs, as the diff does.
		if err := os.RemoveAll(filepath.Join(project, "vendor")); err != nil {
			return nil, err
		}
	}
	lines, err := prepareBaseScanSources(ctx, r, filepath.Join(tmp, "src"))
	if err != nil {
		return nil, err
	}
	return newScanProject(tmp, project, lines)
}

func prepareBaseScanSources(ctx context.Context, r *review, src string) (map[string]int, error) {
	if r.base != vendorSource {
		return writeScanSources(ctx, r, src, true, func(c change) ([]byte, error) {
			return snapshotData(filepath.Join(r.temp, "base"), c.Path, c.before)
		})
	}
	// One cat-file process streams all blobs in inventory order, without
	// starting a separate Git process for each dependency file.
	var ids strings.Builder
	for _, c := range r.allFiles {
		if c.before.id != "" {
			ids.WriteString(c.before.id)
			ids.WriteByte('\n')
		}
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch=%(objectsize)")
	cmd.Dir = r.dir
	cmd.Stdin = strings.NewReader(ids.String())
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(out)
	lines, err := writeScanSources(ctx, r, src, true, func(c change) ([]byte, error) {
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSuffix(header, "\n"))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("cannot read base blob %s for %q: %s", c.before.id, c.Path, strings.TrimSpace(header))
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		if end, err := reader.ReadByte(); err != nil || end != '\n' {
			return nil, fmt.Errorf("incomplete Git blob for %q", c.Path)
		}
		return data, nil
	})
	out.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return lines, errors.Join(err, waitErr)
}

func newScanProject(tmp, project string, lines map[string]int) (*scanProject, error) {
	vendor := filepath.Join(tmp, "src")
	manifest, err := os.ReadFile(filepath.Join(vendor, "modules.txt"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return &scanProject{project: project, dir: vendor, gopath: tmp, lines: lines, manifest: manifest}, nil
}

// Configure the Go toolchain to use the parent module or workspace. Until
// this succeeds the reviewed sources are isolated in their private GOPATH.
func (p *scanProject) useModules(ctx context.Context) error {
	src := filepath.Join(p.gopath, "repo")
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	rel, err := filepath.Rel(src, p.project)
	if err != nil {
		return err
	}
	dir, work, patterns, err := projectPackages(ctx, root, rel)
	if err != nil {
		return err
	}
	if err := os.Rename(p.dir, filepath.Join(p.project, "vendor")); err != nil {
		return err
	}
	p.dir, p.work, p.patterns, p.gopath = dir, work, patterns, ""
	return nil
}

// A metadata error can prevent use of the parent project even though its
// reviewed dependencies can still be analyzed on their own.
type scanMetadataError struct{ error }

func (e scanMetadataError) Unwrap() error { return e.error }

func (p *scanProject) command(ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = p.dir
	if p.gopath != "" {
		cmd.Env = append(scanEnv(cmd), "GO111MODULE=off", "GOPATH="+p.gopath)
	} else {
		cmd.Env = append(scanEnv(cmd), "GO111MODULE=on", "GOFLAGS=-mod=vendor", "GOWORK="+p.work)
	}
	cmd.WaitDelay = time.Second
	return cmd
}

// A workspace may have no package or go.mod at its root. Start in one of
// its modules and pass a relative package pattern for each member.
func projectPackages(ctx context.Context, root *os.Root, rel string) (dir, work string, patterns []string, err error) {
	members := []string{rel}
	work = "off"
	marker := filepath.Join(rel, "go.work")
	if _, err := root.Stat(marker); err == nil {
		if _, err := root.Stat(marker + ".sum"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", nil, err
		}
		work = filepath.Join(root.Name(), marker)
		cmd := exec.CommandContext(ctx, "go", "work", "edit", "-json", work)
		cmd.Dir = filepath.Join(root.Name(), rel)
		cmd.Env = append(scanEnv(cmd), "GO111MODULE=on")
		out, err := commandOutput(cmd)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", nil, ctx.Err()
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return "", "", nil, scanMetadataError{fmt.Errorf("read workspace: %w", err)}
			}
			return "", "", nil, fmt.Errorf("read workspace: %w", err)
		}
		var manifest goManifest
		if err := json.Unmarshal(out, &manifest); err != nil {
			return "", "", nil, err
		}
		members = nil
		for _, use := range manifest.Use {
			member := filepath.Join(rel, use.DiskPath)
			if filepath.IsAbs(use.DiskPath) || !filepath.IsLocal(member) {
				return "", "", nil, scanMetadataError{fmt.Errorf("go.work: workspace member %q must be relative and inside the Git repository to review its source", use.DiskPath)}
			}
			members = append(members, member)
		}
		if len(members) == 0 {
			return "", "", nil, scanMetadataError{errors.New("go.work has no workspace members to scan")}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", nil, err
	}

	inputs := snapshotInputs{root: root, checked: make(map[string]bool)}
	for _, member := range members {
		if _, err := root.Stat(filepath.Join(member, "go.mod")); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", "", nil, scanMetadataError{err}
			}
			return "", "", nil, err
		}
		if err := inputs.checkDir(member); err != nil {
			return "", "", nil, err
		}
		p, err := filepath.Rel(members[0], member)
		if err != nil {
			return "", "", nil, err
		}
		p = filepath.ToSlash(p)
		if p != "." && p != ".." && !strings.HasPrefix(p, "../") {
			p = "./" + p
		}
		patterns = append(patterns, p+"/...")
	}
	return filepath.Join(root.Name(), members[0]), work, patterns, nil
}
