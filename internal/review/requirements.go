package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// Requirement identifies a declaration in one of the project's module manifests.
type Requirement struct {
	File     string
	Line     int
	Indirect bool
}

// Requirements only reads manifests. In a workspace, a direct requirement in
// any member takes precedence over indirect declarations in other members.
func (r *Session) Requirements(ctx context.Context, base bool) (map[string]Requirement, error) {
	snap := r.side(base)
	if !snap.live && snap.rel == "" {
		return nil, fs.ErrNotExist
	}
	rel := snap.rel
	var root *os.Root
	if snap.live {
		var err error
		root, err = os.OpenRoot(r.repo)
		if err != nil {
			return nil, err
		}
		defer root.Close()
	}
	read := func(name string) ([]byte, error) {
		if !snap.live {
			return r.git.treeManifestFile(ctx, r.repo, snap.tree, name)
		}
		ok, err := regularManifest(root, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fs.ErrNotExist
		}
		return root.ReadFile(name)
	}
	tools := r.SearchPath().ForGo()
	members := []string{rel}
	if !r.env.DisableWorkspace {
		data, err := read(filepath.Join(rel, "go.work"))
		if err == nil {
			work, err := parseManifest(ctx, tools, "work", data)
			if err != nil {
				return nil, err
			}
			members = nil
			for _, use := range work.Use {
				member := filepath.Join(rel, use.DiskPath)
				if filepath.IsAbs(use.DiskPath) || !filepath.IsLocal(member) {
					return nil, fmt.Errorf("workspace member %q is outside the repository", use.DiskPath)
				}
				members = append(members, member)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}

	reqs := make(map[string]Requirement)
	for _, member := range members {
		name := filepath.Join(member, "go.mod")
		data, err := read(name)
		if err != nil {
			return nil, err
		}
		m, err := parseManifest(ctx, tools, "mod", data)
		if err != nil {
			return nil, err
		}
		lines := requirementLines(data)
		for _, req := range m.Require {
			if prev, ok := reqs[req.Path]; !ok || prev.Indirect && !req.Indirect {
				reqs[req.Path] = Requirement{File: filepath.ToSlash(name), Line: lines[req.Path], Indirect: req.Indirect}
			}
		}
	}
	return reqs, nil
}

// treeManifestFile reads name from the pinned Git tree, following symlinks
// within the tree including workspace member directories.
func (git gitTool) treeManifestFile(ctx context.Context, repo, tree, name string) ([]byte, error) {
	if tree == "" {
		return nil, fs.ErrNotExist
	}
	cmd := git.command(ctx, repo, "cat-file", "--batch=%(objecttype)", "-z", "--follow-symlinks")
	object := tree + ":" + filepath.ToSlash(name)
	cmd.Stdin = strings.NewReader(object + "\x00")
	out, err := tool.Output(cmd)
	if err != nil {
		return nil, err
	}
	head, data, _ := bytes.Cut(out, []byte("\n"))
	header := string(head)
	switch {
	case header == "blob":
		return bytes.TrimSuffix(data, []byte("\n")), nil
	case header == object+" missing", header == "tree",
		strings.HasPrefix(header, "dangling "), strings.HasPrefix(header, "notdir "):
		return nil, fs.ErrNotExist
	default:
		return nil, fmt.Errorf("cannot read %s in Git revision", name)
	}
}

// requirementLines maps each module path in a go.mod file to its require
// directive line number. Go's JSON output supplies parsed requirements and
// indirect flags but omits source positions, so only require directives are
// matched (a replace directive can name the same module).
func requirementLines(data []byte) map[string]int {
	lines := make(map[string]int)
	block := ""
	lineNum := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		lineNum++
		line, _, _ = strings.Cut(line, "//")
		line = strings.TrimSpace(line)
		if line == ")" {
			block = ""
			continue
		}
		if prefix, ok := strings.CutSuffix(line, "("); ok {
			block = strings.TrimSpace(prefix)
			continue
		}
		fields := strings.Fields(line)
		if block == "" && len(fields) == 3 && fields[0] == "require" {
			fields = fields[1:]
		} else if block != "require" || len(fields) != 2 {
			continue
		}
		name := fields[0]
		if unquoted, err := strconv.Unquote(name); err == nil {
			name = unquoted
		}
		lines[name] = lineNum
	}
	return lines
}
