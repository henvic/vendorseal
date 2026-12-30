// Package tool locates and runs external programs outside a reviewed worktree.
package tool

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// PhysicalDir resolves symlinks before inspecting any parent directories.
func PhysicalDir(dir string) (string, error) {
	if dir == "" {
		return "", fs.ErrNotExist
	}
	if !filepath.IsAbs(dir) {
		var err error
		if filepath.VolumeName(dir) != "" || os.IsPathSeparator(dir[0]) {
			dir, err = filepath.Abs(dir) // Windows drive-relative or rooted path.
		} else {
			var cwd string
			cwd, err = os.Getwd()
			// Joining with filepath.Join would collapse link/.. before
			// resolving the link, potentially selecting another worktree.
			sep := string(filepath.Separator)
			dir = strings.TrimSuffix(cwd, sep) + sep + dir
		}
		if err != nil {
			return "", err
		}
	}
	if runtime.GOOS == "windows" {
		return existingPath(dir, nil)
	}
	return filepath.EvalSymlinks(dir)
}

// Boundary finds the physical project directory and its nearest worktree
// marker. Outside Git, use the project itself. Use DiscoveryBoundary when
// selecting Git to verify repository membership for the first time.
func Boundary(dir string) (string, os.FileInfo, error) {
	dir, root, err := boundary(dir, false)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(root)
	return dir, info, err
}

// DiscoveryBoundary excludes all enclosing checkout candidates before the first
// Git invocation. Only Git can establish which marker actually names a worktree.
func DiscoveryBoundary(dir string) (string, string, error) {
	return boundary(dir, true)
}

// boundary resolves dir and locates its enclosing worktree root. When discovery
// is false it stops at the nearest valid worktree marker; when true it climbs to
// the outermost .git candidate.
func boundary(dir string, discovery bool) (string, string, error) {
	dir, err := PhysicalDir(dir)
	if err != nil {
		return "", "", err
	}
	root := dir
	for parent := dir; ; parent = filepath.Dir(parent) {
		ok, err := worktreeMarker(parent, discovery)
		if err != nil {
			return "", "", err
		}
		if ok {
			root = parent
			if !discovery {
				break
			}
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	return dir, root, nil
}

// HasWorktreeMarker reports whether dir has a Git directory with a HEAD file
// or a gitdir file, as used by linked worktrees and submodules.
func HasWorktreeMarker(dir string) (bool, error) { return worktreeMarker(dir, false) }

// worktreeMarker reports whether dir contains a .git worktree marker. When
// discovery is true any existing .git entry matches; otherwise it must be a
// directory containing a regular HEAD file or a gitdir: pointer file.
func worktreeMarker(dir string, discovery bool) (bool, error) {
	marker := filepath.Join(dir, ".git")
	info, err := os.Stat(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || discovery {
		return err == nil, err
	}
	if info.IsDir() {
		head, err := os.Stat(filepath.Join(marker, "HEAD"))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil && head.Mode().IsRegular(), err
	}
	const prefix = "gitdir: "
	if !info.Mode().IsRegular() || info.Size() <= int64(len(prefix)) {
		return false, nil
	}
	f, err := os.Open(marker)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var buf [len(prefix)]byte
	_, err = io.ReadFull(f, buf[:])
	return string(buf[:]) == prefix, err
}

// InsideTree checks every directory traversed by an absolute path, including
// intermediate symlink targets. Compare file identity for case-insensitive
// filesystems. If the boundary cannot be checked, treat the path as inside.
func InsideTree(path string, root os.FileInfo) bool {
	if root == nil {
		return true
	}
	_, err := walkPath(path, root, true)
	return err != nil
}

// errInTree reports that a resolved path traverses or lands inside the reviewed project root.
var errInTree = errors.New("path points inside the reviewed project")

// walkPath expands links before interpreting .. and rejects any component
// matching root. A nil root permits walking through any directory.
func walkPath(path string, root os.FileInfo, allowMissing bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("need an absolute path")
	}
	const sep = string(filepath.Separator)
	rest := filepath.FromSlash(path)
	dir := ""
	for links := 0; rest != ""; {
		if filepath.IsAbs(rest) {
			volume := filepath.VolumeName(rest)
			dir = volume + sep
			rest = strings.TrimLeft(rest[len(volume):], sep)
			info, err := os.Stat(dir)
			if err != nil {
				return "", err
			}
			if os.SameFile(info, root) {
				return "", errInTree
			}
		}
		part, remaining, more := strings.Cut(rest, sep)
		rest = strings.TrimLeft(remaining, sep)
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(dir, part)
		info, err := os.Lstat(next)
		if allowMissing && errors.Is(err, fs.ErrNotExist) {
			dir = next // the caller may be checking a directory it will create
			continue
		}
		if err != nil {
			return "", err
		}
		if os.SameFile(info, root) {
			return "", errInTree
		}
		link := info.Mode()&fs.ModeSymlink != 0
		if runtime.GOOS == "windows" && info.Mode()&fs.ModeIrregular != 0 {
			// Lstat reports junctions and some ordinary reparse points as
			// irregular. Stat follows only name-surrogate reparse points.
			followed, err := os.Stat(next)
			if err != nil {
				return "", err
			}
			link = !os.SameFile(info, followed)
		}
		if !link {
			if more && !info.IsDir() {
				return "", &os.PathError{Op: "resolve", Path: next, Err: syscall.ENOTDIR}
			}
			dir = next
			continue
		}
		target, err := os.Readlink(next)
		links++
		if err != nil {
			return "", err
		}
		if links > 255 {
			return "", errors.New("too many links")
		}
		target = filepath.FromSlash(target)
		if !filepath.IsAbs(target) && (filepath.VolumeName(target) != "" || strings.HasPrefix(target, sep)) {
			return "", errors.New("cannot resolve a drive-relative or rooted link target")
		}
		if more {
			target += sep + rest
		}
		rest = target
	}
	// Some callers also use the supplied spelling. Win32 can collapse .. before
	// following links. Check the directories on that route as well, and require
	// both interpretations to resolve to the same path.
	if runtime.GOOS == "windows" && root != nil && strings.Contains(path, "..") {
		if clean := filepath.Clean(path); clean != path {
			normalized, err := walkPath(clean, root, allowMissing)
			if err != nil {
				return "", err
			}
			if normalized != dir {
				// Directory spelling may differ in case or use a short name.
				a, err := os.Stat(dir)
				if err != nil {
					return "", err
				}
				b, err := os.Stat(normalized)
				if err != nil {
					return "", err
				}
				if !os.SameFile(a, b) {
					return "", errors.New("ambiguous Windows path through a link and parent reference")
				}
			}
		}
	}
	return dir, nil
}

// Path contains only absolute search directories outside the physical Git worktree.
// A canonical directory containing a list separator cannot be passed in PATH.
type Path struct {
	root os.FileInfo
	dirs []string
}

// ResolveOutside resolves an existing absolute path outside root. Check the
// returned path too, since an intermediate link can change during resolution.
func ResolveOutside(path string, root os.FileInfo) (string, error) {
	if root == nil || !filepath.IsAbs(path) {
		return "", errors.New("need an absolute path outside the reviewed project")
	}
	resolved, err := existingPath(path, root)
	if err != nil {
		return "", err
	}
	if InsideTree(resolved, root) {
		return "", errInTree
	}
	return resolved, nil
}

// existingPath resolves an existing absolute path without traversing root and
// normalizes its spelling with filepath.EvalSymlinks.
func existingPath(path string, root os.FileInfo) (string, error) {
	resolved, err := walkPath(path, root, false)
	if err != nil {
		return "", err
	}
	// Junctions have already been expanded. EvalSymlinks also normalizes the
	// spelling of existing path components on case-insensitive Windows volumes.
	return filepath.EvalSymlinks(resolved)
}

// Resolve resolves a path against the same boundary as the tool search.
func (p Path) Resolve(path string) (string, error) { return ResolveOutside(path, p.root) }

// SearchPath filters pathEnv against the enclosing worktree of dir.
func SearchPath(dir, pathEnv string) Path {
	_, root, err := Boundary(dir)
	if err != nil {
		return Path{}
	}
	return Outside(root, pathEnv)
}

// Outside filters pathEnv against an already resolved worktree.
func Outside(root os.FileInfo, pathEnv string) Path {
	p := Path{root: root}
	for _, entry := range filepath.SplitList(pathEnv) {
		dir, err := p.Resolve(entry)
		if err != nil || strings.ContainsRune(dir, os.PathListSeparator) {
			continue
		}
		p.dirs = append(p.dirs, dir)
	}
	return p
}

// Lookup resolves an executable, checking its symlink target against the worktree.
func (p Path) Lookup(name string) (string, error) {
	if !filepath.IsLocal(name) || name == "." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid executable name %q", name)
	}
	for _, dir := range p.dirs {
		bin, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if _, err := p.Resolve(bin); err == nil {
			return bin, nil // multi-call binaries dispatch using their invocation name
		}
	}
	return "", fmt.Errorf("install %s on an absolute PATH entry outside the reviewed project", name)
}

// String joins the filtered PATH entries with os.PathListSeparator.
func (p Path) String() string {
	return strings.Join(p.dirs, string(os.PathListSeparator))
}

// ForGo additionally checks the go and git launchers. A search directory can
// itself contain a launcher symlink into the checkout. Drop such entries
// from the PATH used by the scanners and their Go and Git subprocesses.
func (p Path) ForGo() Path {
	var dirs []string
nextDir:
	for _, dir := range p.dirs {
		for _, name := range []string{"go", "git"} {
			bin, err := exec.LookPath(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			if _, err := p.Resolve(bin); err != nil {
				continue nextDir
			}
		}
		dirs = append(dirs, dir)
	}
	p.dirs = dirs
	return p
}

// InsideTree reports whether path is inside the project excluded from this search path.
func (p Path) InsideTree(path string) bool { return InsideTree(path, p.root) }
