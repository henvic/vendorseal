package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// gitTool holds the resolved Git binary and sanitized search paths for invoking
// Git subprocesses.
type gitTool struct {
	binary, path, execPath string
	cfg                    Env
}

// gitExecPath resolves GIT_EXEC_PATH for relocated Git installations, accepting
// only a single trusted, absolute directory because Git prepends it to PATH.
func gitExecPath(tools tool.Path, execPath string) string {
	dir, err := tools.Resolve(execPath)
	if err != nil || strings.ContainsRune(dir, os.PathListSeparator) {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// env returns a sanitized Git subprocess environment that strips caller GIT_*
// and PATH entries and disables lazy fetches and protocols.
func (git gitTool) env(env []string) []string {
	env = slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(strings.ToUpper(key), "GIT_") || strings.EqualFold(key, "PATH")
	})
	if git.execPath != "" {
		env = append(env, "GIT_EXEC_PATH="+git.execPath)
	}
	return append(env, "PATH="+git.path, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
}

// command builds a Git command in dir with fsmonitor, hooks, and network protocols disabled.
func (git gitTool) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	opts := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "protocol.allow=never"}
	cmd := tool.Command(ctx, git.binary, append(opts, args...)...)
	cmd.Dir = dir
	cmd.Env = git.env(cmd.Environ())
	return cmd
}

// output runs a Git command in dir and returns its stdout.
func (git gitTool) output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return tool.Output(git.command(ctx, dir, args...))
}

// exitCode reports whether err wraps an *exec.ExitError with status code.
func exitCode(err error, code int) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	return ok && exit.ExitCode() == code
}

// treeFiles lists all vendored blobs in Git tree under rel, returning paths
// relative to the selected module or workspace.
func (git gitTool) treeFiles(ctx context.Context, repo, rel, tree string) (map[string]blob, error) {
	files := make(map[string]blob)
	if tree == "" {
		return files, nil
	}
	vendorPath := repoSlashPath(rel, "vendor")
	prefix := ""
	if rel != "" && rel != "." {
		prefix = filepath.ToSlash(rel) + "/"
	}
	out, err := git.output(ctx, repo, "ls-tree", "-rz", tree, "--", vendorPath)
	if err != nil {
		return nil, err
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		header, fullName, _ := strings.Cut(entry, "\t")
		name, ok := strings.CutPrefix(fullName, prefix)
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || fields[1] != "blob" || !strings.HasPrefix(name, "vendor/") {
			return nil, fmt.Errorf("unsupported vendored Git entry %q", name)
		}
		files[name] = blob{mode: fields[0], id: fields[2]}
	}
	return files, nil
}

// historicalSource determines whether Git tree at rel provides dependencies via
// a committed vendor/ tree, Go manifests, or neither.
func (git gitTool) historicalSource(ctx context.Context, repo, rel, tree string) (dependencySource, error) {
	source := emptySource
	if tree == "" {
		return source, nil
	}
	prefix := ""
	if rel != "" && rel != "." {
		prefix = filepath.ToSlash(rel) + "/"
	}
	out, err := git.output(ctx, repo, "ls-tree", "-z", tree, "--",
		prefix+"vendor", prefix+"go.mod", prefix+"go.work")
	if err != nil {
		return emptySource, err
	}
	for record := range strings.SplitSeq(string(out), "\x00") {
		header, fullName, _ := strings.Cut(record, "\t")
		name, ok := strings.CutPrefix(fullName, prefix)
		if !ok {
			continue
		}
		switch name {
		case "vendor":
			if !strings.HasPrefix(header, "040000 tree ") {
				return emptySource, errors.New("vendor in Git revision must be a directory")
			}
			return vendorSource, nil
		case "go.mod", "go.work":
			if name == "go.work" && git.cfg.DisableWorkspace {
				continue
			}
			// A regular file or a link is a blob. Resolve linked manifests
			// in the private checkout before reading them.
			if _, kind, _ := strings.Cut(header, " "); strings.HasPrefix(kind, "blob ") {
				source = generatedSource
			}
		}
	}
	return source, nil
}

// hasVendor reports whether dir has its own vendor tree in the working tree or
// base revision, taking precedence over an enclosing workspace.
func (git gitTool) hasVendor(ctx context.Context, repo, dir, base string) (bool, error) {
	rel, err := filepath.Rel(repo, dir)
	if err != nil {
		return false, err
	}
	work, err := workingSource(repo, rel, git.cfg.DisableWorkspace)
	if err != nil || work == vendorSource {
		return work == vendorSource, err
	}
	tree, _, err := git.resolveTree(ctx, repo, base, true)
	if err != nil {
		return false, err
	}
	old, err := git.historicalSource(ctx, repo, rel, tree)
	return old == vendorSource, err
}
