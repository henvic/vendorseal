package review

import (
	"bufio"
	"context"
	"errors"
	"go/ast"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"text/scanner"
)

func noteRecord(name string) bool {
	return strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".json.tmp")
}

func onlyNoteRecords(entries []fs.DirEntry) bool {
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !noteRecord(entry.Name()) {
			return false
		}
	}
	return true
}

func pruneBaseNotebook(ctx context.Context, root *os.Root, project, scanVendor string) error {
	name := filepath.Join(project, NotesDir)
	// A symlinked notebook can alias source elsewhere. Leave such inputs
	// intact, including when a parent of the notebook is a link.
	dir := "."
	for component := range strings.SplitSeq(name, string(filepath.Separator)) {
		dir = filepath.Join(dir, component)
		info, err := root.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			return nil
		}
		if err != nil {
			return err
		}
	}
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(name))
	if err != nil || !onlyNoteRecords(entries) {
		return err
	}
	keep, err := notebookInput(ctx, root.Name(), filepath.Join(root.Name(), name), scanVendor)
	if err != nil || keep {
		return err
	}
	if err := root.RemoveAll(name); err != nil {
		return err
	}
	return removeEmptyDir(root, filepath.Dir(name))
}

// Ordinarily the notebook contains only review metadata. Keep it when it
// contains other project files, or a staged package might consume a record.
// Go embeds can select files below the declaring package. Links and assembly
// includes can reach outside their package.
func notebookInput(ctx context.Context, repo, notes, scanVendor string) (bool, error) {
	relevant := false
	var assembly []string
	for _, dir := range []string{repo, scanVendor} {
		if dir == "" {
			continue
		}
		err := filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if name == notes {
				return fs.SkipDir
			}
			if d.Type()&fs.ModeSymlink != 0 {
				relevant = true
				return fs.SkipAll
			}
			if d.IsDir() {
				return nil
			}
			switch filepath.Ext(name) {
			case ".go":
				if rel, ok := strings.CutPrefix(notes, filepath.Dir(name)+string(filepath.Separator)); ok && mayEmbedNotebook(name, rel) {
					relevant = true
					return fs.SkipAll
				}
			case ".s":
				// Vendoring never assembles sources. Scans disable cgo, so
				// .S and .sx files and C-only headers are not assembler inputs.
				if scanVendor != "" && !strings.HasPrefix(d.Name(), "_") && !strings.HasPrefix(d.Name(), ".") {
					assembly = append(assembly, name)
				}
			case ".syso":
				// Prebuilt system objects can carry external linker inputs.
				if scanVendor != "" {
					relevant = true
					return fs.SkipAll
				}
			}
			return nil
		})
		if err != nil || relevant {
			return relevant, err
		}
	}
	checked := make(map[string]bool)
	for len(assembly) > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		name := assembly[len(assembly)-1]
		assembly = assembly[:len(assembly)-1]
		if checked[name] {
			continue
		}
		checked[name] = true
		headers, ok := assemblyHeaders(name)
		if !ok {
			return true, nil
		}
		assembly = append(assembly, headers...)
	}
	return false, nil
}

// Embeds can only reach the notebook through its first directory below the
// declaring package. Common patterns such as "web/*" or "*.md" can be ruled
// out cheaply. Parse quoted arguments the same way as go/build.
func mayEmbedNotebook(name, rel string) bool {
	f, err := os.Open(name)
	if err != nil {
		return true
	}
	defer f.Close()
	dir, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	r := bufio.NewReader(f)
	const marker = "//go:embed"
	for {
		// Skip ordinary source in bounded chunks. Generated literals can
		// occupy a whole line, but only a possible directive needs parsing.
		_, err := r.ReadSlice('/')
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return err != io.EOF
		}
		tail, _ := r.Peek(len(marker) - 1)
		if string(tail) != marker[1:] {
			continue
		}
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return true
		}
		// A marker in a string or block comment may precede the real one.
		if strings.Contains(line, marker) {
			return true
		}
		d, ok := ast.ParseDirective(0, "/"+line)
		if !ok || d.Name != "embed" {
			continue
		}
		args, err := d.ParseArgs()
		if err != nil {
			return true
		}
		for _, arg := range args {
			first, _, _ := strings.Cut(strings.TrimPrefix(arg.Arg, "all:"), "/")
			if strings.ContainsAny(first, "\\[") {
				return true
			}
			if len(first) != len([]rune(first)) || len(dir) != len([]rune(dir)) {
				return true // Filesystems differ in Unicode case folding and normalization.
			}
			match, err := path.Match(strings.ToLower(first), strings.ToLower(dir))
			if match || err != nil {
				return true
			}
		}
	}
}

// assemblyHeaders returns the package-local includes. Keep the notebook if
// a directive can be constructed by a macro or can reach outside the package.
func assemblyHeaders(name string) ([]string, bool) {
	f, err := os.Open(name)
	if err != nil {
		// These toolchain headers contain definitions only. cmd/go can
		// also synthesize aliases for platform headers in the package.
		// Retain the notebook for any such unresolved include.
		if errors.Is(err, fs.ErrNotExist) {
			switch filepath.Base(name) {
			case "go_asm.h", "textflag.h", "funcdata.h", "asm_amd64.h", "asm_ppc64x.h", "asm_riscv64.h":
				return nil, true
			}
		}
		return nil, false
	}
	defer f.Close()
	var s scanner.Scanner
	s.Init(f)
	s.Mode &^= scanner.ScanRawStrings // cmd/asm has no raw string literals.
	s.Whitespace &^= 1 << '\n'
	s.Error = func(*scanner.Scanner, string) {}
	var headers []string
	start := true
	for t := s.Scan(); t != scanner.EOF; t = s.Scan() {
		switch t {
		case '\n':
			start = true
			continue
		case '\\':
			// A continued macro definition may put # on a later line.
			if s.Scan() != '\n' {
				return nil, false
			}
		case '#':
			if !start || s.Scan() != scanner.Ident {
				return nil, false
			}
			start = false
			if s.TokenText() != "include" {
				continue
			}
			if s.Scan() != scanner.String {
				return nil, false
			}
			h, err := strconv.Unquote(s.TokenText())
			if err != nil || !filepath.IsLocal(h) || strings.ContainsAny(h, "/\\:") || filepath.Ext(h) != ".h" {
				return nil, false
			}
			headers = append(headers, filepath.Join(filepath.Dir(name), h))
		}
		start = false
	}
	return headers, s.ErrorCount == 0
}

func removeEmptyDir(root *os.Root, dir string) error {
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || len(entries) != 0 {
		return err
	}
	return root.Remove(dir)
}
