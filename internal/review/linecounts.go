package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// LineCounts holds the text lines added and deleted by a file change.
type LineCounts struct {
	Added, Deleted int
}

// CountLines returns counts in file order using the same snapshots and diff
// settings as File, without building patches or retaining source views.
func (r *Session) CountLines(ctx context.Context, files []Change) ([]LineCounts, error) {
	counts := make([]LineCounts, len(files))
	if len(files) == 0 {
		return counts, nil
	}
	dir, err := os.MkdirTemp("", "vendorseal-numstat-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for _, side := range []string{"old", "new"} {
		if err := os.Mkdir(filepath.Join(dir, side), 0700); err != nil {
			return nil, err
		}
	}
	var modified bool
	err = r.withSideReader(ctx, files, true, func(readBase func(Change) ([]byte, error)) error {
		return r.withSideReader(ctx, files, false, func(readTarget func(Change) ([]byte, error)) error {
			for i, c := range files {
				if err := ctx.Err(); err != nil {
					return err
				}
				old, err := readBase(c)
				if err != nil {
					return err
				}
				current, err := readTarget(c)
				if err != nil {
					return err
				}
				switch {
				case bytes.Equal(old, current):
					continue
				case len(old) == 0:
					counts[i].Added = wholeFileLines(current)
				case len(current) == 0:
					counts[i].Deleted = wholeFileLines(old)
				default:
					// Neutral names keep attributes, symlinks, and file/directory
					// replacements from changing how Git compares the bytes.
					name := strconv.Itoa(i)
					if err := os.WriteFile(filepath.Join(dir, "old", name), old, 0600); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(dir, "new", name), current, 0600); err != nil {
						return err
					}
					modified = true
				}
			}
			return ctx.Err()
		})
	})
	if err != nil {
		return nil, err
	}
	if !modified {
		return counts, nil
	}
	out, err := r.git.diffOutput(ctx, dir, "--numstat", "-z", "--no-renames")
	if err != nil {
		return nil, err
	}
	// Each directory comparison record has counts, the old path and the
	// new path, separated by NULs. Every staged path exists on both sides.
	records := string(out)
	for records != "" {
		stat, rest, _ := strings.Cut(records, "\x00")
		old, rest, _ := strings.Cut(rest, "\x00")
		current, rest, ok := strings.Cut(rest, "\x00")
		id := strings.TrimPrefix(old, "old/")
		i, err := strconv.Atoi(id)
		if !ok || err != nil || i < 0 || i >= len(files) || current != "new/"+id {
			return nil, errors.New("invalid paths in Git line counts")
		}
		if stat != "-\t-\t" { // A binary change has no text lines.
			add, del, _ := strings.Cut(strings.TrimSuffix(stat, "\t"), "\t")
			a, errA := strconv.Atoi(add)
			d, errD := strconv.Atoi(del)
			if errA != nil || errD != nil || a < 0 || d < 0 {
				return nil, fmt.Errorf("invalid Git line counts %q", stat)
			}
			counts[i] = LineCounts{Added: a, Deleted: d}
		}
		records = rest
	}
	return counts, nil
}

// wholeFileLines counts lines in a non-binary file within bigFileThreshold,
// returning 0 for empty, oversized, or binary inputs.
func wholeFileLines(data []byte) int {
	if len(data) == 0 || len(data) > bigFileThreshold || binaryPrefix(data) {
		return 0
	}
	return bytes.Count(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'}) + 1
}
