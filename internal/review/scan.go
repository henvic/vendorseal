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
	goBin, toolPath string // external Go executable and search path for scanner subprocesses
	Project         string // directory containing the reviewed vendor tree
	dir             string // module or first workspace member from which to invoke Go
	work            string
	root            string   // staging directory, also used as the standalone GOPATH
	missingLinks    []string // repository links whose target may appear when vendor is installed
	Patterns        []string // parent packages for the project vulnerability scan
	Lines           map[string]int
	DirectiveFiles  map[string]bool // working Go files that may contain line directives
	Manifest        []byte          // reviewed vendor/modules.txt, when present
}

// StageWorking copies the parent packages with their manifests and uncommitted changes.
// It installs the exact dependency sources captured for this review separately.
// The caller owns tmp and must keep it until all scanner commands finish.
func (r *Session) StageWorking(ctx context.Context, tmp string) (*ScanProject, error) {
	if r.Inventory == nil {
		return nil, errors.New("staging a scan requires IncludeUnchanged")
	}
	repo, rel := r.repo, r.rel
	src := filepath.Join(tmp, "repo")
	vendor := filepath.Join(tmp, "src")
	directives := make(map[string]bool)
	lines, err := writeScanSources(ctx, r, vendor, false, directives, r.working)
	if err != nil {
		return nil, err
	}
	if err := copyWorkingTree(ctx, repo, src, rel, vendor, tmp, r.temp, filepath.Join(repo, rel, "vendor")); err != nil {
		return nil, err
	}
	return newScanProject(ctx, repo, tmp, filepath.Join(src, rel), lines, directives)
}

// StageBase uses the pinned Git tree for the parent module and workspace, including
// local replacements. The reviewed vendor bytes come from the same Git tree
// or from the base vendor snapshot already generated when opening the review.
func (r *Session) StageBase(ctx context.Context, tmp string) (*ScanProject, error) {
	if r.Inventory == nil {
		return nil, errors.New("staging a scan requires IncludeUnchanged")
	}
	repo, rel := r.repo, r.rel
	src := filepath.Join(tmp, "repo")
	if err := os.Mkdir(src, 0700); err != nil {
		return nil, err
	}
	if r.base != emptySource {
		if err := r.git.checkoutTree(ctx, repo, src, filepath.Join(tmp, "git"), r.tree, rel, false); err != nil {
			return nil, err
		}
	}
	project := filepath.Join(src, rel)
	root, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if r.base == vendorSource {
		// A checkout may have applied eol, ident, or working-tree-encoding
		// attributes. Use Git's stored blobs, as the diff does.
		if err := root.RemoveAll(filepath.Join(rel, "vendor")); err != nil {
			return nil, err
		}
	}
	vendor := filepath.Join(tmp, "src")
	lines, err := prepareBaseScanSources(ctx, r, vendor)
	if err != nil {
		return nil, err
	}
	if err := pruneBaseNotebook(ctx, root, rel, vendor); err != nil {
		return nil, err
	}
	return newScanProject(ctx, repo, tmp, project, lines, nil)
}

func prepareBaseScanSources(ctx context.Context, r *Session, src string) (map[string]int, error) {
	var lines map[string]int
	err := r.withBaseReader(ctx, r.Inventory, func(read func(Change) ([]byte, error)) error {
		var err error
		lines, err = writeScanSources(ctx, r, src, true, nil, read)
		return err
	})
	return lines, err
}

func newScanProject(ctx context.Context, repo, tmp, project string, lines map[string]int, directives map[string]bool) (*ScanProject, error) {
	root, err := os.OpenRoot(filepath.Join(tmp, "repo"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	missing, err := checkStagedLinks(ctx, root)
	if err != nil {
		return nil, err
	}
	tools := tool.SearchPath(repo).ForGo()
	goBin, err := tools.Lookup("go")
	if err != nil {
		return nil, err
	}
	vendor := filepath.Join(tmp, "src")
	manifest, err := os.ReadFile(filepath.Join(vendor, "modules.txt"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return &ScanProject{goBin: goBin, toolPath: tools.String(), Project: project, dir: vendor, root: tmp, missingLinks: missing, Lines: lines, DirectiveFiles: directives, Manifest: manifest}, nil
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
	p.dir, p.work, p.Patterns = dir, work, patterns
	return nil
}

// ScanMetadataError indicates unusable parent module metadata. The
// reviewed dependencies can still be analyzed on their own.
type ScanMetadataError struct{ error }

func (e ScanMetadataError) Unwrap() error { return e.error }

func (p *ScanProject) Command(ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := tool.Command(ctx, binary, args...)
	cmd.Dir = p.dir
	if !p.InModuleMode() {
		cmd.Env = append(scanEnv(cmd, p.toolPath), "GO111MODULE=off", "GOPATH="+p.root)
	} else {
		cmd.Env = append(scanEnv(cmd, p.toolPath), "GO111MODULE=on", "GOFLAGS=-mod=vendor", "GOWORK="+p.work)
	}
	return cmd
}

// A workspace may have no package or go.mod at its root. Start in one of
// its modules and pass a relative package pattern for each member.
func (p *ScanProject) projectPackages(ctx context.Context, root *os.Root, rel string) (dir, work string, patterns []string, err error) {
	members := []string{rel}
	work = "off"
	marker := filepath.Join(rel, "go.work")
	if ok, err := regularManifest(root, marker); err != nil {
		return "", "", nil, err
	} else if ok {
		if _, err := root.Stat(marker + ".sum"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", nil, err
		}
		work = filepath.Join(root.Name(), marker)
		cmd := tool.Command(ctx, p.goBin, "work", "edit", "-json", work)
		cmd.Dir = filepath.Join(root.Name(), rel)
		cmd.Env = append(scanEnv(cmd, p.toolPath), "GO111MODULE=on")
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

	inputs := snapshotInputs{root: root, checked: make(map[string]bool)}
	for _, member := range members {
		marker := filepath.Join(member, "go.mod")
		if ok, err := regularManifest(root, marker); err != nil {
			return "", "", nil, err
		} else if !ok {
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

// Both analyzers load review snapshots for the host, using only
// vendored packages.
func scanEnv(cmd *exec.Cmd, path string) []string {
	return append(cmd.Environ(),
		"PATH="+path, "GOFLAGS=", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off",
		"GOTOOLCHAIN=local", "GOPACKAGESDRIVER=off", "GOCACHEPROG=", "GOENV=off",
		"GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0",
	)
}

// Copy from the full inventory since imports can belong to other modules.
// Install links last, then resolve them within the finished, private tree
// before giving the Go toolchain access to it.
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
