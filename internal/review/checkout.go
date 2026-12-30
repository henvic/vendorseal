package review

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
)

// A blob identifies the exact bytes Git stores, plus their file mode.
type blob struct{ mode, id string }

// readWorking reads a regular file or symlink under root and returns its Git
// mode, blob ID, and raw bytes.
func readWorking(root *os.Root, name string, info fs.FileInfo, sha256Repo bool) (blob, []byte, error) {
	var data []byte
	var err error
	mode := "100644"
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		var target string
		target, err = root.Readlink(name)
		data = []byte(target)
		mode = "120000"
	case info.Mode().IsRegular():
		data, err = root.ReadFile(name)
		if info.Mode().Perm()&0100 != 0 {
			mode = "100755"
		}
	default:
		return blob{}, nil, fmt.Errorf("unsupported file type for %q: %s", name, info.Mode().Type())
	}
	if err != nil {
		return blob{}, nil, err
	}
	return blob{mode: mode, id: blobID(data, sha256Repo)}, data, nil
}

// blobID computes the hex-encoded Git blob object hash for data using SHA-1 or SHA-256.
func blobID(data []byte, sha256Repo bool) string {
	var h hash.Hash = sha1.New() // Git object identity, not a trust decision.
	if sha256Repo {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// checkout caches Git checkout config and vendor index metadata used to normalize
// working-tree blobs.
type checkout struct {
	git                          gitTool
	dir                          string
	ignoreMode, plainLinks, crlf bool
	index                        map[string]checkoutEntry
}

// checkoutEntry records a tracked file's stage-0 Git mode, index EOL info, and EOL attribute.
type checkoutEntry struct {
	mode, endings, attr string
}

// readCheckout reads core.filemode, core.symlinks, and core.autocrlf from Git config in dir.
func (git gitTool) readCheckout(ctx context.Context, dir string) (*checkout, error) {
	c := &checkout{git: git, dir: dir}
	out, err := git.output(ctx, dir, "config", "-z", "--get-regexp", `^core\.(filemode|symlinks|autocrlf)$`)
	if err != nil && !exitCode(err, 1) {
		return nil, err
	}
	for record := range strings.SplitSeq(string(out), "\x00") {
		key, value, explicit := strings.Cut(record, "\n")
		var enabled bool
		switch strings.ToLower(value) {
		case "true", "yes", "on", "input":
			enabled = true
		case "":
			enabled = !explicit
		default:
			n, _ := strconv.ParseInt(value, 0, 64)
			enabled = n != 0
		}
		switch key {
		case "core.filemode":
			c.ignoreMode = !enabled
		case "core.symlinks":
			c.plainLinks = !enabled
		case "core.autocrlf":
			c.crlf = enabled
		}
	}
	return c, nil
}

// readIndex loads stage-0 mode and EOL metadata for tracked vendor files.
// Asking for index EOL classification and attributes does not execute content filters.
func (c *checkout) readIndex(ctx context.Context) error {
	out, err := c.git.output(ctx, c.dir, "ls-files", "-z", "--format=%(stage) %(objectmode) %(eolinfo:index) %(eolattr)%x09%(path)", "--", "vendor")
	if err != nil {
		return err
	}
	c.index = make(map[string]checkoutEntry)
	for record := range strings.SplitSeq(string(out), "\x00") {
		header, name, _ := strings.Cut(record, "\t")
		header, ok := strings.CutPrefix(header, "0 ")
		if !ok {
			continue
		}
		mode, header, _ := strings.Cut(header, " ")
		endings, attr, _ := strings.Cut(header, " ")
		c.index[name] = checkoutEntry{mode, endings, attr}
	}
	return nil
}

// workingBlob normalizes a working-tree blob's mode and CRLF line endings
// according to Git checkout config and index attributes.
func (c *checkout) workingBlob(ctx context.Context, name string, disk blob, data []byte, sha256Repo bool) (blob, error) {
	if disk.mode == "120000" {
		return disk, nil
	}
	crlf := bytes.Contains(data, []byte("\r\n")) && !bytes.ContainsRune(data, 0)
	if !c.ignoreMode && !c.plainLinks && !crlf {
		return disk, nil
	}
	if c.index == nil {
		if err := c.readIndex(ctx); err != nil {
			return blob{}, err
		}
	}
	entry := c.index[name]
	b := disk
	if c.plainLinks && entry.mode == "120000" {
		b.mode = "120000"
		return b, nil
	}
	if c.ignoreMode {
		b.mode = "100644"
		if entry.mode == "100755" {
			b.mode = entry.mode
		}
	}
	// Normalize an ordinary CRLF text checkout. Keep opaque data, mixed
	// endings, and files with CRLF already stored in the index byte-exact.
	if crlf && (entry.endings == "lf" || entry.endings == "none") &&
		(strings.HasPrefix(entry.attr, "text") || (entry.attr == "" && c.crlf)) {
		lf := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		if checkoutText(lf) && len(data)-len(lf) == bytes.Count(lf, []byte("\n")) {
			b.id = blobID(lf, sha256Repo)
		}
	}
	return b, nil
}

// checkoutText reports whether lf passes Git's byte-based text heuristic: no NUL
// or lone CR, and at most one nonprinting byte per 128 printable bytes.
func checkoutText(lf []byte) bool {
	printable, controls := 0, 0
	for i, b := range lf {
		switch b {
		case 0, '\r':
			return false
		case '\n':
		case '\b', '\t', '\f', '\x1b':
			printable++
		default:
			if b >= ' ' && b != 0x7f {
				printable++
			} else if b != 0x1a || i != len(lf)-1 {
				controls++
			}
		}
	}
	return controls <= printable/128
}

// walkVendor walks vendor under dir, reading each file's Git blob metadata and
// bytes and passing them to visit.
func walkVendor(ctx context.Context, dir string, sha256Repo bool, visit func(string, blob, []byte) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), "vendor", func(name string, d fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, data, err := readWorking(root, name, info, sha256Repo)
		if err != nil {
			return err
		}
		return visit(name, b, data)
	})
}

// exactEntry finds the directory entry in dir whose name matches name exactly,
// avoiding case-insensitive Lstat matches on case-insensitive volumes.
func exactEntry(root *os.Root, dir, name string) (fs.DirEntry, error) {
	d, err := root.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(32)
		for _, entry := range entries {
			if entry.Name() == name {
				return entry, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// vendorFile returns Lstat info for the exact path walkVendor would discover,
// skipping directory symlinks and treating a file replaced by a directory as absent.
func vendorFile(root *os.Root, name string) (fs.FileInfo, error) {
	dir := "."
	for part := range strings.SplitSeq(name, "/") {
		entry, err := exactEntry(root, dir, part)
		if err != nil || entry == nil {
			return nil, err
		}
		dir = path.Join(dir, part)
		if !entry.IsDir() {
			if dir == name {
				return root.Lstat(dir)
			}
			break
		}
	}
	return nil, nil
}

// snapshotData reads the file bytes or symlink target for name from generated
// snapshot directory dir.
func snapshotData(dir, name string, b blob) ([]byte, error) {
	if b.id == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if b.mode == "120000" {
		target, err := root.Readlink(name)
		return []byte(target), err
	}
	return root.ReadFile(name)
}
