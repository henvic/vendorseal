package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// sourceView constructs a View from raw file bytes, flagging binary inputs and
// hashing text contents as SourceID.
func sourceView(source []byte) View {
	if binaryPrefix(source) {
		return View{Binary: true}
	}
	if len(source) == 0 {
		return View{}
	}
	return View{Source: string(source), SourceID: fmt.Sprintf("%x", sha256.Sum256(source))}
}

// binaryPrefix reports whether data matches Git's binary heuristic of
// containing a NUL byte within its first 8000 bytes.
func binaryPrefix(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// bigFileThreshold matches Git's default 512 MiB cutoff above which inputs are
// excluded from text diffs.
const bigFileThreshold = 512 << 20

// writeFileHunk writes a single unified diff hunk containing all lines of data
// prefixed by prefix for an added or deleted file.
func writeFileHunk(patch *strings.Builder, data []byte, prefix byte) {
	count := bytes.Count(data, []byte{'\n'})
	unterminated := data[len(data)-1] != '\n'
	if unterminated {
		count++
	}
	lines := "1"
	if count > 1 {
		lines += "," + strconv.Itoa(count)
	}
	old, current := "0,0", lines
	if prefix == '-' {
		old, current = lines, "0,0"
	}
	fmt.Fprintf(patch, "@@ -%s +%s @@\n", old, current)
	for line := range bytes.Lines(data) {
		patch.WriteByte(prefix)
		patch.Write(line)
	}
	if unterminated {
		patch.WriteString("\n\\ No newline at end of file\n")
	}
}

// filePatch builds a unified diff patch for c from its base and target bytes,
// including mode headers and binary summaries.
func (git gitTool) filePatch(ctx context.Context, c Change, old, current []byte) (string, error) {
	var patch strings.Builder
	oldName, newName := "/dev/null", "/dev/null"
	if c.before.id != "" {
		oldName = "a/" + c.Path
	}
	if c.after.id != "" {
		newName = "b/" + c.Path
	}
	if c.before.mode != c.after.mode {
		if c.before.mode != "" {
			fmt.Fprintf(&patch, "old mode %s\n", c.before.mode)
		}
		if c.after.mode != "" {
			fmt.Fprintf(&patch, "new mode %s\n", c.after.mode)
		}
	}
	fmt.Fprintf(&patch, "--- %s\n+++ %s\n", patchName(oldName), patchName(newName))
	if bytes.Equal(old, current) {
		return patch.String(), nil
	}
	if len(old) == 0 || len(current) == 0 {
		data, prefix := current, byte('+')
		if len(current) == 0 {
			data, prefix = old, '-'
		}
		// Leave Git's big-file and binary classifications to the diff below.
		if len(data) <= bigFileThreshold && !binaryPrefix(data) {
			writeFileHunk(&patch, data, prefix)
			return patch.String(), nil
		}
	}

	hunks, err := git.gitHunks(ctx, old, current)
	if err != nil {
		return "", err
	}
	switch {
	case hunks != "":
		patch.WriteString(hunks)
	case c.before.id == "":
		fmt.Fprintf(&patch, "Binary file added (%s)\n", c.after.id)
	case c.after.id == "":
		fmt.Fprintf(&patch, "Binary file deleted (%s)\n", c.before.id)
	default:
		fmt.Fprintf(&patch, "Binary files differ (%s -> %s)\n", c.before.id, c.after.id)
	}
	return patch.String(), nil
}

// gitHunks diffs old and current in an isolated temporary directory and returns
// the unified diff hunks, or empty for binary diffs.
func (git gitTool) gitHunks(ctx context.Context, old, current []byte) (string, error) {
	tmp, err := os.MkdirTemp("", "vendorseal-diff-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(filepath.Join(tmp, "old"), old, 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "new"), current, 0600); err != nil {
		return "", err
	}
	out, err := git.diffOutput(ctx, tmp, "-U3")
	if err != nil {
		return "", err
	}
	if i := bytes.Index(out, []byte("\n@@ ")); i >= 0 {
		return string(out[i+1:]), nil
	}
	return "", nil
}

// diffOutput runs git diff --no-index on the private old and new inputs in tmp,
// isolated from user Git config and attributes so patches and line counts agree.
func (git gitTool) diffOutput(ctx context.Context, tmp string, format ...string) ([]byte, error) {
	args := []string{"-c", "core.autocrlf=false", "-c", "core.attributesFile=" + os.DevNull,
		"-c", "diff.suppressBlankEmpty=false", "diff", "--no-index", "--no-ext-diff",
		"--no-textconv", "--no-color", "--diff-algorithm=myers", "--indent-heuristic",
		"--inter-hunk-context=0"}
	args = append(args, format...)
	cmd := git.command(ctx, tmp, append(args, "--", "old", "new")...)
	cmd.Env = append(git.env(nil), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES="+filepath.Dir(tmp),
	)
	// Relocated installations may need their toolchain and library search paths.
	cmd.Env = append(cmd.Env, git.cfg.ToolchainEnv...)
	if runtime.GOOS == "windows" {
		// os/exec supplies SYSTEMROOT. Keep Git's temporary files local.
		cmd.Env = append(cmd.Env, "TEMP="+tmp, "TMP="+tmp)
	}
	out, err := tool.Output(cmd)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		return nil, errors.New("git reported no diff between different file contents")
	}
	if exitCode(err, 1) {
		err = nil // --no-index returns 1 for differences.
	}
	return out, err
}

// patchName quotes a diff header path if it contains control characters, tabs,
// backslashes, or quotes.
func patchName(s string) string {
	if strconv.CanBackquote(s) && !strings.ContainsAny(s, "\t\r\n\\\"") {
		return s
	}
	return strconv.Quote(s)
}

// Row is a unified diff line with its source line numbers on both sides.
type Row struct {
	Text     string
	Old, New int // zero for a side that has no source line here
	Before   int // for a deletion, the working-tree line that follows it
}

// Number returns the base line number when old is true, or the working line number otherwise.
func (r Row) Number(old bool) int {
	if old {
		return r.Old
	}
	return r.New
}

// Rows parses patch into a slice of unified diff rows in display order.
func Rows(patch string) []Row {
	return slices.Collect(PatchRows(patch))
}

// PatchRows yields unified diff rows in display order.
func PatchRows(patch string) iter.Seq[Row] {
	return func(yield func(Row) bool) {
		old, next := 0, 0
		for line := range strings.SplitSeq(strings.TrimSuffix(patch, "\n"), "\n") {
			row := Row{Text: line}
			if a, _, b, count, ok := parseHunk(line); ok {
				old, next = a, b
				if count == 0 {
					next++ // An empty range names the line before the deletion.
				}
			} else if old != 0 || next != 0 {
				switch {
				case strings.HasPrefix(line, "-"):
					row.Before = next
					row.Old = old
					old++
				case strings.HasPrefix(line, "+"):
					row.New = next
					next++
				case strings.HasPrefix(line, " "):
					row.Old, row.New = old, next
					old++
					next++
				}
			}
			if !yield(row) {
				return
			}
		}
	}
}
