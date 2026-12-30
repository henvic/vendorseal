package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// ScanProject is a private working copy prepared for external Go analysis.
type ScanProject struct {
	goBin, toolPath  string // external Go executable and search path for scanner subprocesses
	disableWorkspace bool   // true when GOWORK=off disabled go.work discovery for this session
	target           Target // GOOS/GOARCH used for Go-toolchain analyzers (CGO_ENABLED is always 0)
	Project          string // directory containing the reviewed vendor tree
	dir              string // module or first workspace member from which to invoke Go
	work             string
	root             string   // staging directory, also used as the standalone GOPATH
	missingLinks     []string // repository links whose target may appear when vendor is installed
	Patterns         []string // parent packages for the project vulnerability scan
	Lines            map[string]int
	DirectiveFiles   map[string]bool // working Go files that may contain line directives
	Manifest         []byte          // reviewed vendor/modules.txt, when present
}

// Target returns the Go build target configured for this staged scan.
func (p *ScanProject) Target() Target { return p.target.Normalize() }

// WorkspaceDisabled reports whether GOWORK=off disabled go.work loading for this staged scan.
func (p *ScanProject) WorkspaceDisabled() bool { return p.disableWorkspace }

// StageWorking prepares the target parent packages and exact dependency sources
// captured for this review for target (defaulting to the host platform, always
// with cgo disabled). For revision comparisons, it checks out the pinned target
// tree rather than copying the working directory. The caller owns tmp and must
// keep it until all scanner commands finish.
func (r *Session) StageWorking(ctx context.Context, tmp string, target Target) (*ScanProject, error) {
	if r.Inventory == nil {
		return nil, errors.New("staging a scan requires IncludeUnchanged")
	}
	target = target.Normalize()
	if !r.target.live {
		return r.stageHistorical(ctx, tmp, false, target)
	}
	repo, rel := r.repo, r.target.rel
	src := filepath.Join(tmp, "repo")
	vendor := filepath.Join(tmp, "src")
	directives := make(map[string]bool)
	lines, err := writeScanSources(ctx, r, vendor, false, directives, func(c Change) ([]byte, error) {
		return r.readSide(ctx, false, c)
	})
	if err != nil {
		return nil, err
	}
	if err := copyWorkingTree(ctx, repo, src, rel, false, r.env, tmp, r.temp, filepath.Join(repo, rel, "vendor")); err != nil {
		return nil, err
	}
	return newScanProject(ctx, repo, tmp, filepath.Join(src, rel), target, r.env, lines, directives)
}

// StageBase uses the pinned Git tree for the parent module and workspace,
// including local replacements, targeting target (defaulting to the host
// platform, always with cgo disabled). The reviewed vendor bytes come from the
// same Git tree or from the base vendor snapshot already generated when opening
// the review.
func (r *Session) StageBase(ctx context.Context, tmp string, target Target) (*ScanProject, error) {
	if r.Inventory == nil {
		return nil, errors.New("staging a scan requires IncludeUnchanged")
	}
	return r.stageHistorical(ctx, tmp, true, target.Normalize())
}

// stageHistorical checks out a pinned base or target Git tree and stages the
// exact reviewed dependency files for scanning.
func (r *Session) stageHistorical(ctx context.Context, tmp string, base bool, target Target) (*ScanProject, error) {
	snap := r.side(base)
	repo, rel := r.repo, snap.rel
	if rel == "" {
		rel = "."
	}
	src := filepath.Join(tmp, "repo")
	if err := os.Mkdir(src, 0700); err != nil {
		return nil, err
	}
	if snap.source != emptySource {
		if err := r.git.checkoutTree(ctx, repo, src, filepath.Join(tmp, "git"), snap.tree, rel, false); err != nil {
			return nil, err
		}
	}
	project := filepath.Join(src, rel)
	root, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if snap.source == vendorSource {
		// A checkout may have applied eol, ident, or working-tree-encoding
		// attributes. Use Git's stored blobs, as the diff does.
		if err := root.RemoveAll(filepath.Join(rel, "vendor")); err != nil {
			return nil, err
		}
	}
	vendor := filepath.Join(tmp, "src")
	var directives map[string]bool
	if !base {
		directives = make(map[string]bool)
	}
	var lines map[string]int
	err = r.withSideReader(ctx, r.Inventory, base, func(read func(Change) ([]byte, error)) error {
		var err error
		lines, err = writeScanSources(ctx, r, vendor, base, directives, read)
		return err
	})
	if err != nil {
		return nil, err
	}
	return newScanProject(ctx, repo, tmp, project, target, r.env, lines, directives)
}

// newScanProject validates staged symlinks, locates the Go toolchain, and
// initializes a ScanProject in GOPATH mode.
func newScanProject(ctx context.Context, repo, tmp, project string, target Target, env Env, lines map[string]int, directives map[string]bool) (*ScanProject, error) {
	root, err := os.OpenRoot(filepath.Join(tmp, "repo"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	missing, err := checkStagedLinks(ctx, root)
	if err != nil {
		return nil, err
	}
	tools := tool.SearchPath(repo, env.Path).ForGo()
	goBin, err := tools.Lookup("go")
	if err != nil {
		return nil, err
	}
	vendor := filepath.Join(tmp, "src")
	manifest, err := os.ReadFile(filepath.Join(vendor, "modules.txt"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return &ScanProject{goBin: goBin, toolPath: tools.String(), disableWorkspace: env.DisableWorkspace, target: target.Normalize(), Project: project, dir: vendor, root: tmp, missingLinks: missing, Lines: lines, DirectiveFiles: directives, Manifest: manifest}, nil
}

// UseModules configures Go to use the staged parent module or workspace. Until
// this succeeds the reviewed sources are isolated in their private GOPATH.
func (p *ScanProject) UseModules(ctx context.Context) error {
	if p.InModuleMode() {
		return nil
	}
	src := filepath.Join(p.root, "repo")
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	rel, err := filepath.Rel(src, p.Project)
	if err != nil {
		return err
	}
	dir, work, patterns, err := p.projectPackages(ctx, root, rel)
	if err != nil {
		return err
	}
	vendor := filepath.Join(p.Project, "vendor")
	if err := os.Rename(p.dir, vendor); err != nil {
		return err
	}
	for _, name := range p.missingLinks {
		if _, err := root.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(fmt.Errorf("check staged link %q: %w", name, err), os.Rename(vendor, p.dir))
		}
	}
	if runtime.GOOS == "windows" && len(p.missingLinks) > 0 {
		if err := repairStagedDirLinks(src, root, p.missingLinks); err != nil {
			return errors.Join(err, os.Rename(vendor, p.dir))
		}
	}
	p.dir, p.work, p.Patterns = dir, work, patterns
	return nil
}

// repairStagedDirLinks recreates directory symlinks in missing once vendor has
// been installed so Windows sets SYMBOLIC_LINK_FLAG_DIRECTORY on links whose
// targets were previously absent.
func repairStagedDirLinks(src string, root *os.Root, missing []string) error {
	links := make([]copiedLink, 0, len(missing))
	for _, name := range missing {
		target, err := root.Readlink(name)
		if err != nil {
			return err
		}
		links = append(links, copiedLink{name: name, out: filepath.Join(src, name), target: target})
	}
	return repairCopiedDirLinks(src, links)
}

// ScanMetadataError indicates unusable parent module metadata. The
// reviewed dependencies can still be analyzed on their own.
type ScanMetadataError struct{ error }

// Unwrap returns the underlying module metadata error.
func (e ScanMetadataError) Unwrap() error { return e.error }

// Command prepares a scanner command scoped to the staged project environment.
func (p *ScanProject) Command(ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := tool.Command(ctx, binary, args...)
	cmd.Dir = p.dir
	if !p.InModuleMode() {
		cmd.Env = append(scanEnv(cmd, p.toolPath, p.target), "GO111MODULE=off", "GOPATH="+p.root)
	} else {
		cmd.Env = append(scanEnv(cmd, p.toolPath, p.target), "GO111MODULE=on", "GOFLAGS=-mod=vendor", "GOWORK="+p.work)
	}
	return cmd
}

// projectPackages resolves the command directory, GOWORK path, and relative
// package patterns for the staged module or workspace members at rel.
func (p *ScanProject) projectPackages(ctx context.Context, root *os.Root, rel string) (dir, work string, patterns []string, err error) {
	members := []string{rel}
	work = "off"
	marker := filepath.Join(rel, "go.work")
	if !p.disableWorkspace {
		ok, err := regularManifest(root, marker)
		if err != nil {
			return "", "", nil, err
		}
		if ok {
			if _, err := root.Stat(marker + ".sum"); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", "", nil, err
			}
			work = filepath.Join(root.Name(), marker)
			cmd := tool.Command(ctx, p.goBin, "work", "edit", "-json", work)
			cmd.Dir = filepath.Join(root.Name(), rel)
			cmd.Env = append(scanEnv(cmd, p.toolPath, p.target), "GO111MODULE=on")
			out, err := tool.Output(cmd)
			if err != nil {
				if ctx.Err() != nil {
					return "", "", nil, ctx.Err()
				}
				if _, ok := errors.AsType[*exec.ExitError](err); ok {
					return "", "", nil, ScanMetadataError{fmt.Errorf("read workspace: %w", err)}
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
					return "", "", nil, ScanMetadataError{fmt.Errorf("go.work: workspace member %q must be relative and inside the Git repository to review its source", use.DiskPath)}
				}
				members = append(members, member)
			}
			if len(members) == 0 {
				return "", "", nil, ScanMetadataError{errors.New("go.work has no workspace members to scan")}
			}
		}
	}

	inputs := snapshotInputs{root: root, checked: make(map[string]bool)}
	for _, member := range members {
		marker := filepath.Join(member, "go.mod")
		ok, err := regularManifest(root, marker)
		if err != nil {
			return "", "", nil, err
		}
		if !ok {
			return "", "", nil, ScanMetadataError{fmt.Errorf("%s must be a regular file", marker)}
		}
		if err := inputs.checkDir(ctx, member); err != nil {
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

// scanEnv builds the offline, cgo-disabled Go environment for analyzer commands
// targeting target.
func scanEnv(cmd *exec.Cmd, path string, target Target) []string {
	target = target.Normalize()
	return append(cmd.Environ(),
		"PATH="+path, "GOFLAGS=", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off",
		"GOTOOLCHAIN=local", "GOPACKAGESDRIVER=off", "GOCACHEPROG=", "GOENV=off",
		"GOOS="+target.GOOS, "GOARCH="+target.GOARCH, "CGO_ENABLED=0",
	)
}

// writeScanSources writes the full dependency inventory for one side into src,
// recording Go line counts and line-directive files and validating symlinks within src.
func writeScanSources(ctx context.Context, r *Session, src string, base bool, directives map[string]bool, read func(Change) ([]byte, error)) (map[string]int, error) {
	if err := os.Mkdir(src, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	lines := make(map[string]int)
	links := make(map[string]string)
	for _, c := range r.Inventory {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b := c.after
		if base {
			b = c.before
		}
		if b.id == "" {
			continue
		}
		name := VendorRelative(c.Path)
		local, err := filepath.Localize(name)
		if err != nil {
			return nil, err
		}
		data, err := read(c)
		if err != nil {
			return nil, err
		}
		if err := root.MkdirAll(filepath.Dir(local), 0700); err != nil {
			return nil, err
		}
		if directives != nil && strings.HasSuffix(name, ".go") &&
			(b.mode == "120000" || bytes.Contains(data, []byte("//line ")) || bytes.Contains(data, []byte("/*line "))) {
			directives[name] = true
		}
		if b.mode == "120000" {
			links[local] = string(data)
			continue
		}
		if err := root.WriteFile(local, data, 0600); err != nil {
			return nil, err
		}
		if strings.HasSuffix(name, ".go") && len(data) != 0 {
			lines[name] = bytes.Count(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) + 1
		}
	}
	for name, target := range links {
		if err := root.Symlink(target, name); err != nil {
			return nil, err
		}
	}
	for name := range links {
		if _, err := root.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("cannot analyze vendored link %q: %w", name, err)
		}
	}
	return lines, nil
}

// VendorDir holds the staged dependencies in module or GOPATH mode.
func (p *ScanProject) VendorDir() string {
	if !p.InModuleMode() {
		return p.dir
	}
	return filepath.Join(p.Project, "vendor")
}

// InModuleMode reports whether the staged scan project uses module/workspace mode.
func (p *ScanProject) InModuleMode() bool { return p.work != "" }

// UseGOPATH restores standalone dependency analysis after a module metadata error.
func (p *ScanProject) UseGOPATH() error {
	if !p.InModuleMode() {
		return nil
	}
	dir := filepath.Join(p.root, "src")
	if err := os.Rename(p.VendorDir(), dir); err != nil {
		return err
	}
	p.dir, p.work, p.Patterns = dir, "", nil
	return nil
}

// GoCommand uses the Go executable selected for the staged project.
func (p *ScanProject) GoCommand(ctx context.Context, args ...string) *exec.Cmd {
	return p.Command(ctx, p.goBin, args...)
}

// CommandDir is the working directory for Go and scanner commands.
func (p *ScanProject) CommandDir() string { return p.dir }
