package analysis

import (
	"context"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"unicode/utf16"

	"github.com/henvic/vendorseal/internal/display"
)

// callLine identifies a file and 1-based line number in a reviewed package.
// Capslock reports the basename and directive-adjusted line and column, so a
// generated filename can denote several physical files in one package.
type callLine struct {
	file string
	line int
}

// callSources maps directive-adjusted Capslock file positions back to physical
// lines in the reviewed vendor tree.
type callSources struct {
	lines    map[string]int        // clickable files in the review
	adjusted map[callLine]callLine // zero value means multiple physical lines
}

// callSources builds a callSources index for p by scanning vendored Go files
// with line directives and any compiled files aliased by those directives.
func (p *capabilityProject) callSources(ctx context.Context) (callSources, error) {
	s := callSources{lines: p.Lines}
	if len(p.goFiles) == 0 {
		return s, nil
	}
	s.adjusted = make(map[callLine]callLine)
	root, err := os.OpenRoot(p.VendorDir())
	if err != nil {
		return s, err
	}
	defer root.Close()
	index := func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		source, err := root.ReadFile(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		s.indexCode(name, p.goFiles[name], source)
		return nil
	}
	for name := range p.DirectiveFiles {
		if p.goFiles[name] == "" {
			continue
		}
		if err := index(name); err != nil {
			return s, err
		}
	}
	// A directive can name a compiled file. Check whether ordinary code in
	// that file shares the reported position, now that all aliases are known.
	targets := make(map[string]bool)
	for from, to := range s.adjusted {
		if p.goFiles[from.file] != "" && to.line != 0 && from != to {
			targets[from.file] = true
		}
	}
	for name := range targets {
		if err := index(name); err != nil {
			return s, err
		}
	}
	return s, nil
}

// indexCode lexes src for vendor-relative file name and records mappings from
// directive-adjusted logical positions to physical lines in s.adjusted,
// clearing entries that map to multiple physical lines.
func (s callSources) indexCode(name, filename string, src []byte) {
	prefix := path.Dir(name) + "/"
	// Go resolves relative directive filenames against the staged package
	// directory. Keep the vendor-relative name for links into the review.
	file := token.NewFileSet().AddFile(filename, -1, len(src))
	var lex scanner.Scanner
	lex.Init(file, src, nil, 0)
	for {
		pos, tok, lit := lex.Scan()
		if tok == token.EOF {
			return
		}
		// Comments and whitespace cannot be call sites. An inserted
		// semicolon can point to the newline inside a comment.
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}
		logical, physical := file.Position(pos), file.PositionFor(pos, false)
		to := callLine{name, physical.Line}
		from := to
		if logical != physical {
			from = callLine{prefix + filepath.Base(logical.Filename), logical.Line}
		}
		previous, found := s.adjusted[from]
		if logical == physical && !found {
			continue
		}
		if found && previous != to {
			to = callLine{}
		}
		s.adjusted[from] = to
	}
}

// resolve maps a Capslock-reported site (pkg, filename, line, col) to a
// physical vendor-relative callLine and column. It clears the column when a
// line directive was applied and returns false if the position is invalid or
// ambiguous.
func (s callSources) resolve(pkg, filename string, line, col int) (callLine, int, bool) {
	base := filepath.Base(filename)
	if filename != "" && filename != base {
		return callLine{}, 0, false
	}
	// Capslock uses the basename of the logical filename, including "."
	// for a //line directive with an empty filename.
	at := callLine{pkg + "/" + base, line}
	if actual, ok := s.adjusted[at]; ok {
		if actual.line == 0 || actual.line > s.lines[actual.file] {
			return callLine{}, 0, false
		}
		// Directives can omit the column or change it in the middle of a
		// line. Only the physical line has been established.
		return actual, 0, true
	}
	return at, col, at.line > 0 && at.line <= s.lines[at.file]
}

// MarkCalls maps SSA call positions back to the exact expression in the reviewed
// source. A location without a matching expression still gets a margin label.
func (report *FileCapabilities) MarkCalls(source string) {
	type position struct{ line, column int }
	type span struct{ start, end int }
	wanted := make(map[position]span)
	for _, c := range report.Capabilities {
		for _, loc := range c.Locations {
			if loc.Column > 0 {
				wanted[position{loc.Line, loc.Column}] = span{}
			}
		}
	}
	if len(wanted) == 0 {
		return
	}
	fset := token.NewFileSet()
	tree, err := parser.ParseFile(fset, "", source, parser.SkipObjectResolution)
	if err != nil {
		return
	}
	file := fset.File(tree.Pos())
	for node := range ast.Preorder(tree) {
		var fun ast.Expr
		var pos token.Pos
		switch n := node.(type) {
		case *ast.CallExpr:
			pos, fun = n.Lparen, n.Fun
		case *ast.GoStmt:
			pos, fun = n.Go, n.Call.Fun
		case *ast.DeferStmt:
			pos, fun = n.Defer, n.Call.Fun
		default:
			continue
		}
		at := file.PositionFor(pos, false)
		key := position{at.Line, at.Column}
		if _, ok := wanted[key]; !ok || file.Position(pos) != at {
			continue
		}
		// In nested calls such as open().Read(), underline Read independently.
		switch f := ast.Unparen(fun).(type) {
		case *ast.IndexExpr:
			fun = f.X
		case *ast.IndexListExpr:
			fun = f.X
		}
		fun = ast.Unparen(fun)
		switch f := fun.(type) {
		case *ast.SelectorExpr:
			if _, simple := f.X.(*ast.Ident); !simple || file.PositionFor(f.Pos(), false).Line != file.PositionFor(f.Sel.Pos(), false).Line {
				fun = f.Sel
			}
		case *ast.Ident:
		default:
			continue
		}
		if file.PositionFor(fun.Pos(), false).Line != at.Line || file.PositionFor(fun.End()-1, false).Line != at.Line {
			continue
		}
		from, to := file.Offset(fun.Pos()), file.Offset(fun.End())
		prefix := source[file.Offset(file.LineStart(at.Line)):from]
		// The browser slices the sanitized line using UTF-16 code units.
		start := len(utf16.Encode([]rune(display.Source(prefix))))
		width := len(utf16.Encode([]rune(display.Source(source[from:to]))))
		wanted[key] = span{start, start + width}
	}
	for i := range report.Capabilities {
		c := &report.Capabilities[i]
		// The scanner cache is shared between concurrent module and file requests.
		c.Locations = slices.Clone(c.Locations)
		for j := range c.Locations {
			loc := &c.Locations[j]
			s := wanted[position{loc.Line, loc.Column}]
			loc.Start, loc.End = s.start, s.end
		}
	}
}
