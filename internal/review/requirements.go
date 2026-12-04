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
	root, err := os.OpenRoot(r.repo)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	read := func(name string) ([]byte, error) {
		if base {
			return r.baseManifestFile(ctx, name)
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
	tools := tool.SearchPath(r.repo).ForGo()
	members := []string{r.rel}
	data, err := read(filepath.Join(r.rel, "go.work"))
	if err == nil {
		work, err := parseManifest(ctx, tools, "work", data)
		if err != nil {
			return nil, err
		}
		members = nil
		for _, use := range work.Use {
			member := filepath.Join(r.rel, use.DiskPath)
			if filepath.IsAbs(use.DiskPath) || !filepath.IsLocal(member) {
				return nil, fmt.Errorf("workspace member %q is outside the repository", use.DiskPath)
			}
			members = append(members, member)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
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

// Follow links within the pinned Git tree, including workspace member directories.
func (r *Session) baseManifestFile(ctx context.Context, name string) ([]byte, error) {
	cmd := r.git.command(ctx, r.repo, "cat-file", "--batch=%(objecttype)", "-z", "--follow-symlinks")
	object := r.tree + ":" + filepath.ToSlash(name)
	cmd.Stdin = strings.NewReader(object + "\x00")
	out, err := tool.Output(cmd)
	if err != nil {
		return nil, err
	}
	head, data, _ := bytes.Cut(out, []byte("\n"))
	switch string(head) {
	case "blob":
		return bytes.TrimSuffix(data, []byte("\n")), nil
	case object + " missing", "tree":
		return nil, fs.ErrNotExist
	default:
		return nil, fmt.Errorf("cannot read %s in the base revision", name)
	}
}

// Go supplies the parsed requirements and indirect flags. Its JSON omits source
// positions, so locate only require directives (a replace can name the same module).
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
