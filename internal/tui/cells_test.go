package tui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
)

func TestPanText(t *testing.T) {
	for _, tc := range []struct {
		text         string
		shift, width int
		want         string
	}{
		{"Δ→│⇥…Ж", 0, 6, "Δ→│⇥…Ж"},
		{"e\u0301界🙂", 0, 5, "e\u0301界🙂"},
		{"e\u0301界🙂", 0, 4, "e\u0301界›"},
		{"e\u0301界🙂", 1, 5, "‹界🙂"},
		{"a界界", 0, 3, "a ›"},
		{"a界界", 2, 3, "‹界"},
		{"abc", 9, 4, "‹"},
	} {
		if got := panText(tc.text, tc.shift, tc.width); got != tc.want {
			t.Errorf("panText(%q, %d, %d) = %q, want %q", tc.text, tc.shift, tc.width, got, tc.want)
		}
	}
}

func TestSourceTabStops(t *testing.T) {
	for _, tc := range []struct {
		text                         string
		column, shift, width, screen int
		want                         string
		cells                        int
	}{
		{"\tX", 0, 0, 20, 8, "\tX", 9},
		{"x\t\tX", 0, 0, 24, 8, "x\t\tX", 17},
		{"+\tX", -1, 0, 20, 15, "+\tX", 10},
		{"abc\tX", 0, 0, 20, 10, "abc\t\x1b[19GX", 9},
		{"\tQ\tZ", 0, 4, 14, 8, "‹    Q\t\x1b[22GZ", 14},
		{"\tQ", 0, 0, 5, 8, "    ›", 5},
		{"\tQ", 0, 2, 5, 8, "‹   ›", 5},
		{"界\tA", 0, 0, 24, 8, "界\tA", 9},
		{"界\u0301\tA", 0, 1, 24, 8, "‹ \tA", 9},
	} {
		got, cells := panTabs(tc.text, tc.column, tc.shift, tc.width, tc.screen)
		if got != tc.want || cells != tc.cells {
			t.Errorf("panTabs(%q, %d, %d, %d, %d) = %q (%d cells), want %q (%d cells)", tc.text, tc.column, tc.shift, tc.width, tc.screen, got, cells, tc.want, tc.cells)
		}
	}
}

func TestTUICodeTabs(t *testing.T) {
	const width = 64
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go", Status: "M"}}}, nil)
	ansi := regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	b.lines = []review.Row{
		{Old: 1, Text: "-\told"},
		{New: 1, Text: "+\tadded"},
		{Old: 2, New: 2, Text: " \tcontext"},
	}
	b.source = []string{"\tadded", "\tcontext"}
	for _, tc := range []struct {
		view   screen
		origin int
		want   []string
	}{
		{diffScreen, 16, []string{"-\told", "+\tadded", " \tcontext"}},
		{sourceScreen, 8, b.source},
	} {
		b.view = tc.view
		var frame strings.Builder
		if err := b.render(&frame, 7, width); err != nil {
			t.Fatal(err)
		}
		rows := strings.Split(frame.String(), "\r\n")
		for i, want := range tc.want {
			row := rows[i+2]
			if got := strings.Contains(row, strings.Repeat(" ", width)+"\r"); got != (i == 0) {
				t.Errorf("row %d highlight before tab: %q", i, row)
			}
			row = row[strings.LastIndexByte(row, '\r')+1:]
			row = ansi.ReplaceAllString(row, "")
			if !strings.Contains(row, want) {
				t.Errorf("row %d lacks literal %q: %q", i, want, row)
			}
			before, _, _ := strings.Cut(row, "\t")
			if got := textCells(before); got != tc.origin {
				t.Errorf("row %d tab starts in column %d, want %d: %q", i, got, tc.origin, row)
			}
		}
	}
	b.source = []string{"\t\t\t\ttail"}
	b.cols = 32
	b.key(">", 1)
	if got := b.pos[sourceScreen].shift; got != 13 {
		t.Errorf("panning to tail after four tabs: shifted %d cells, want 13", got)
	}
}

func TestCombiningMarksAtLeftEdge(t *testing.T) {
	for _, tc := range []struct {
		suffix string
		room   int
		want   string
	}{
		{"e\u0301f", 1, "f"},
		{"e\u0301f", 2, "e\u0301f"},
		{"界\u0301f", 2, "f"},
		{"界\u0301f", 3, "界\u0301f"},
	} {
		s := "abcd" + tc.suffix
		if got := fitPath(s, tc.room+2, 1); got != "a…"+tc.want {
			t.Errorf("fitPath(%q): got %q, want %q", s, got, "a…"+tc.want)
		}
		left, _, _ := strings.Cut(inputCaret(s, len(s), tc.room+1, 0), "\x1b")
		if left != tc.want {
			t.Errorf("editor at the end of %q: got %q before caret, want %q", s, left, tc.want)
		}
	}
	if got := inputCaret("界\u0301", len("界"), 1, 0); got != "" {
		t.Errorf("caret on a combining mark without room for its base: %q", got)
	}
	if got := inputCaret("\u0301xy", 0, 3, 0); got != "\x1b[4;7m◌\u0301\x1b[24;27mxy" {
		t.Errorf("caret at leading combining mark hid the line: %q", got)
	}
}

func TestDraftLeadingMarks(t *testing.T) {
	const marks = "\u0301\u0302"
	const line = marks + "xy"
	for _, pos := range []int{0, len("\u0301"), len(marks), len(line)} {
		if got := inputCaret(line, pos, 0, 3); got != "" {
			t.Errorf("zero-width caret at %d: %q", pos, got)
		}
		got := inputCaret(line, pos, 4, 3)
		if pos < len(marks) && !strings.HasPrefix(got, "\x1b[4;7m◌") {
			t.Errorf("caret at byte %d did not highlight the base: %q", pos, got)
		}
		plain := strings.NewReplacer("\x1b[4;7m", "", "\x1b[24;27m", "").Replace(got)
		if plain != "◌"+line+" " {
			t.Errorf("caret at byte %d: got %q", pos, got)
		}
	}

	// The caret, soft wraps and vertical navigation share the same cell count.
	const draft = "1: a\n" + marks + "xyz\n123"
	b := &browser{input: draft, inputPos: strings.IndexByte(draft, 'y'), inputColumn: -1, cols: 7}
	d := b.layoutInput()
	if got := d.line(d.row); got != marks+"xy" {
		t.Fatalf("wrapped draft row %q", got)
	}
	b.moveInput("down")
	b.moveInput("down")
	if b.inputPos != strings.IndexByte(draft, '3') {
		t.Errorf("caret moved to byte %d in %q", b.inputPos, draft)
	}
	if got := b.layoutInput().rows(d.row, 1, b.cols)[0]; !strings.Contains(got, "◌"+marks+"xy") {
		t.Errorf("inactive row lost its leading base: %q", got)
	}
}

func TestClippedSourceLine(t *testing.T) {
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go"}}}, nil)
	b.view = sourceScreen
	b.source = []string{"x := 1" + strings.Repeat(" ", 80) + "界tail"}
	ansi := regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	const width = 21
	row := func() string {
		t.Helper()
		var out strings.Builder
		if err := b.render(&out, 4, width); err != nil {
			t.Fatal(err)
		}
		line := strings.Split(out.String(), "\r\n")[2]
		if _, tail, ok := strings.Cut(line, "›"); ok && strings.Contains(tail, "\x1b[K") {
			t.Fatalf("erase at the right margin clears the continuation marker: %q", line)
		}
		return ansi.ReplaceAllString(line, "")
	}
	if got := row(); !strings.HasSuffix(got, "›") || !strings.Contains(got, "x := 1") {
		t.Fatalf("first page: %q", got)
	}
	for range 30 {
		b.key(">", 1)
	}
	if got := row(); !strings.Contains(got, "‹") || !strings.HasSuffix(got, "界tail") || textCells(got) > width {
		t.Fatalf("last page: %q", got)
	}
}

func TestFullWidthHighlights(t *testing.T) {
	b := newTestBrowser(&review.Session{Changes: []review.Change{
		{Module: "界", Path: "vendor/界/e\u0301界.go", Status: "M"},
	}}, nil)
	b.view, b.status = fileScreen, "界"
	for _, width := range []int{1, 8, 14, 80} {
		var frame strings.Builder
		if err := b.render(&frame, 5, width); err != nil {
			t.Fatal(err)
		}
		rows := strings.Split(frame.String(), "\r\n")
		for _, i := range []int{0, 2, 4} { // header, selected file, footer
			_, row, ok := strings.Cut(rows[i], "\x1b[7m")
			cells, reset := strings.CutSuffix(row, "\x1b[0m")
			if !ok || !reset || textCells(cells) != width {
				t.Errorf("row %d at width %d has incomplete highlight: %q", i, width, rows[i])
			}
		}
	}
}

func TestIndentedNoteWrap(t *testing.T) {
	line, rest := wrapNoteLine("    https://example.com", 9)
	if line != "    https" || rest != "://example.com" {
		t.Errorf("wrapped to %q and %q", line, rest)
	}
}

func TestHistoricalNoteTabStops(t *testing.T) {
	b := newTestBrowser(&review.Session{}, nil)
	b.view = otherNoteScreen
	b.otherNotes = []review.Note{{Start: 1, End: 1, Comment: "a\tb"}}
	var out strings.Builder
	if err := b.render(&out, 12, 45); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "a\tb") {
		t.Errorf("historical comment shifted its tab stop: %q", out.String())
	}
	for _, size := range [][2]int{{0, 0}, {0, 2}, {2, 0}} {
		out.Reset()
		if err := b.render(&out, size[0], size[1]); err != nil || out.Len() != 0 {
			t.Errorf("render at %v returned %v, %q", size, err, out.String())
		}
	}
}

func TestNarrowNotes(t *testing.T) {
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/longfilename.go"}}}, &review.Notebook{})
	b.view, b.listOrigin, b.noteFile = noteScreen, fileScreen, -1
	ansi := regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	for width := 1; width <= 45; width++ {
		title := b.noteListTitle(width)
		if strings.Contains(title, "Tab") && !strings.Contains(title, "…") && !strings.HasSuffix(title, "longfilename.go") {
			t.Errorf("incomplete filter hint at width %d: %q", width, title)
		}
		var frame strings.Builder
		if err := b.render(&frame, 4, width); err != nil {
			t.Fatal(err)
		}
		for _, row := range strings.Split(ansi.ReplaceAllString(frame.String(), ""), "\r\n") {
			if textCells(row) > width {
				t.Errorf("%d-column row overflowed: %q", width, row)
			}
		}
	}
}

func TestMultilineNotePreview(t *testing.T) {
	n := review.Note{Start: 3, End: 5, Comment: "first\r\n\nlast"}
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/file.go"}}}, &review.Notebook{Notes: []review.Note{n}})
	b.view, b.noteFile = noteScreen, -1
	b.shownNotes = []review.NoteIndex{{}}
	b.deleting = &n
	var frame strings.Builder
	if err := b.render(&frame, 4, 80); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(frame.String(), "first ↵  ↵ last"); got != 2 {
		t.Errorf("expected line breaks in both the row and deletion prompt: %q", frame.String())
	}
}
