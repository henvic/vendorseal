package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInlineNotes(t *testing.T) {
	c := change{Path: "vendor/x.go", Module: "x", Status: "M"}
	b := newBrowser(&review{Files: []change{c}}, nil)
	b.view = diffScreen
	b.lines = diffRows("@@ -4,3 +4,3 @@\n context\n-removed\n+added\n final")
	b.comments = []note{
		{Old: true, Start: 5, End: 5, Comment: "removed note"},
		{Start: 5, End: 6, Comment: "first added note"},
		{Start: 5, End: 5, Comment: "second added note"},
	}
	b.starts = indexNoteStarts(b.comments)
	b.pos[diffScreen].index = 3 // added line 5
	var out strings.Builder
	if err := b.render(&out, 7, 80); err != nil {
		t.Fatal(err)
	}
	frame := out.String()
	last := -1
	for _, text := range []string{"Note 5-6: first added note", "Note 5: second added note", "+added"} {
		i := strings.Index(frame, text)
		if i <= last {
			t.Fatalf("missing or misplaced %q in %q", text, frame)
		}
		last = i
	}
	if strings.Contains(frame, "removed note") {
		t.Fatal("old note appeared above new row")
	}
	b.key("j", 4)
	if got := b.pos[diffScreen].index; got != 4 {
		t.Errorf("next row = %d, want 4", got)
	}

	b.view = sourceScreen
	b.source = []string{"1", "2", "3", "context", "added", "final"}
	if got := b.inlineNotes(5, 80, 5); len(got) != 0 {
		t.Fatalf("range repeated on its last line: %q", got)
	}
	if got := b.inlineNotes(4, 80, 5); len(got) != 2 || !strings.Contains(got[0], "first added") {
		t.Fatalf("source notes = %q", got)
	}
	b.review.Files[0].Status = "D"
	if got := b.inlineNotes(4, 80, 5); len(got) != 1 || !strings.Contains(got[0], "removed note") {
		t.Fatalf("base notes = %q", got)
	}
}

func TestNoteGutterColor(t *testing.T) {
	b := newBrowser(&review{Files: []change{{Path: "vendor/x.go", Module: "x", Status: "M"}}}, nil)
	b.view = diffScreen
	b.lines = diffRows("@@ -1,3 +1,3 @@\n context line\n-removed line\n+added line\n selected line")
	b.comments = []note{
		{Start: 1, End: 3, Comment: "inline comment"},
		{Old: true, Start: 2, End: 2, Comment: "old comment"},
	}
	b.starts = indexNoteStarts(b.comments)
	b.pos[diffScreen].index = len(b.lines) - 1
	var out strings.Builder
	if err := b.render(&out, 16, 80); err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(out.String(), "\r\n")

	// Track foreground and inverse independently; setting a new foreground
	// alone leaves inverse video active on a selected row.
	type style struct {
		foreground string
		inverse    bool
	}
	sgr := regexp.MustCompile("\x1b\\[([0-9;]*)m")
	styleAt := func(prefix string) (s style) {
		for _, match := range sgr.FindAllStringSubmatch(prefix, -1) {
			for _, code := range strings.Split(match[1], ";") {
				switch code {
				case "", "0":
					s = style{}
				case "7":
					s.inverse = true
				case "27":
					s.inverse = false
				case "39":
					s.foreground = ""
				case "31", "32", "33":
					s.foreground = code
				}
			}
		}
		return s
	}
	for _, tc := range []struct {
		text string
		body style
	}{
		{"context line", style{}},
		{"-removed line", style{foreground: "31"}},
		{"+added line", style{foreground: "32"}},
		{"selected line", style{inverse: true}},
		{"inline comment", style{foreground: "33"}},
	} {
		i := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, tc.text) })
		if i < 0 {
			t.Fatalf("no row for %q", tc.text)
		}
		beforeMarker, _, ok := strings.Cut(rows[i], "│")
		if !ok || styleAt(beforeMarker) != (style{foreground: "33"}) {
			t.Errorf("marker for %q is not yellow: %q", tc.text, rows[i])
		}
		beforeText, _, _ := strings.Cut(rows[i], tc.text)
		if got := styleAt(beforeText); got != tc.body {
			t.Errorf("style of %q = %+v, want %+v", tc.text, got, tc.body)
		}
	}
}

func TestInlineNoteWrapping(t *testing.T) {
	const cols = 36
	b := &browser{view: diffScreen, lines: []diffRow{{new: 1}}}
	b.starts = indexNoteStarts([]note{{Start: 1, End: 1, Comment: "review 界界界界界界界界界界界界 words beyond the edge"}})
	rows := b.inlineNotes(0, cols, 20)
	if len(rows) < 2 {
		t.Fatal("long note did not wrap")
	}
	var chunks []string
	for _, row := range rows {
		// Every rune in this fixture occupies one terminal cell except 界.
		cells := utf8.RuneCountInString(row) + strings.Count(row, "界")
		if cells > cols {
			t.Fatalf("note row uses %d cells, want at most %d: %q", cells, cols, row)
		}
		_, text, ok := strings.Cut(row, "│")
		if !ok {
			t.Fatalf("missing wrapped gutter: %q", row)
		}
		chunks = append(chunks, strings.TrimSpace(text))
	}
	text := strings.Join(chunks, " ")
	if strings.Count(text, "Note 1:") != 1 || strings.Count(text, "界") != 12 || !strings.HasSuffix(text, "edge") {
		t.Fatalf("wrapped note changed its label or contents: %q", rows)
	}
	if got := b.inlineNotes(0, cols, 1); len(got) != 1 {
		t.Fatalf("one-row viewport has %d note lines", len(got))
	}
}

func TestNoteTabs(t *testing.T) {
	notes := []note{{Start: 1, End: 1, Comment: "first\nabcde\tz"}}
	for _, tc := range []struct {
		width int
		want  []string
	}{
		{16, []string{" │ Note 1: first", " │ abcde\t", " │ z"}},
		{17, []string{" │ Note 1: first", " │ abcde\tz"}},
	} {
		if got := wrapNotes(notes, tc.width, 5); !slices.Equal(got, tc.want) {
			t.Errorf("note at width %d: %q, want %q", tc.width, got, tc.want)
		}
	}

	draft := "1: first\nabcde\tz\n12345678901234"
	b := &browser{input: draft, inputPos: strings.IndexByte(draft, 'z'), inputColumn: -1, cols: 20}
	d := b.layoutInput()
	if got := d.rows(1, 1, b.cols)[0]; !strings.Contains(got, "abcde\t\x1b[4;7mz") {
		t.Errorf("caret after a tab: %q", got)
	}
	b.moveInput("down")
	if b.inputPos != len(draft)-1 {
		t.Fatalf("caret byte after moving down = %d, want %d", b.inputPos, len(draft)-1)
	}
	b.moveInput("up")
	if b.inputPos != strings.IndexByte(draft, 'z') {
		t.Fatalf("caret moved to byte %d in %q", b.inputPos, draft)
	}
}

func TestLongNoteKeepsSelectedLineVisible(t *testing.T) {
	b := newBrowser(&review{Files: []change{{Path: "vendor/x.go", Module: "x", Status: "A"}}}, nil)
	b.view = diffScreen
	b.lines = diffRows("@@ -0,0 +1,3 @@\n+one\n+chosen line\n+three")
	b.pos[diffScreen].index = 2
	b.comments = []note{{Start: 2, End: 3, Comment: strings.Repeat("long comment ", 100)}}
	b.starts = indexNoteStarts(b.comments)
	for _, height := range []int{4, 6} { // one or three body rows
		var out strings.Builder
		if err := b.render(&out, height, 40); err != nil {
			t.Fatal(err)
		}
		rows := strings.Split(out.String(), "\r\n")
		if len(rows) != height {
			t.Fatalf("%d-row terminal got %d rows", height, len(rows))
		}
		body := rows[2 : len(rows)-1]
		selected := slices.IndexFunc(body, func(s string) bool { return strings.Contains(s, "+chosen line") })
		if selected < 0 {
			t.Fatalf("long note hid the selected line: %q", body)
		}
		if len(body) > 1 && !strings.Contains(strings.Join(body[:selected], ""), "Note 2-3:") {
			t.Fatalf("no annotation above selected line: %q", body)
		}
	}
}

func TestMultilineNoteGutter(t *testing.T) {
	ansi := regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	for _, tc := range []struct {
		name   string
		view   screen
		status string
	}{
		{"diff", diffScreen, "M"},
		{"working file", sourceScreen, "M"},
		{"deleted file", sourceScreen, "D"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBrowser(&review{Files: []change{{Path: "vendor/x.go", Module: "x", Status: tc.status}}}, nil)
			b.lines = diffRows("@@ -1,3 +1,3 @@\n range start\n range end\n following code")
			b.source = []string{"range start", "range end", "following code"}
			b.view = tc.view
			n := note{Old: tc.status == "D", Start: 1, End: 2, Comment: "first paragraph\r\n\r\nsecond paragraph\nfinal \x1b[2J"}
			b.comments = []note{n}
			b.starts = indexNoteStarts(b.comments)
			var out strings.Builder
			if err := b.render(&out, 15, 64); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "\x1b[2J") {
				t.Fatal("raw terminal escape from note reached the output")
			}
			rows := strings.Split(ansi.ReplaceAllString(out.String(), ""), "\r\n")
			i := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "range start") })
			if i < 0 {
				t.Fatal("start of annotated range missing")
			}
			first := "Note 1-2: first paragraph"
			if n.Old {
				first = "Note old 1-2: first paragraph"
			}
			want := []string{first, "", "second paragraph", "final ⟦U+001B⟧[2J"}
			if i < len(want) || len(rows)-i < 3 {
				t.Fatalf("incomplete note block: %q", rows[i:])
			}
			gutter := strings.Index(rows[i], "│")
			if gutter < 0 || strings.Index(rows[i+1], "│") != gutter || !strings.HasSuffix(rows[i+1], "range end") {
				t.Fatalf("range start and end should share a gutter: %q", rows[i:i+2])
			}
			for j, expected := range want {
				left, text, ok := strings.Cut(rows[i-len(want)+j], "│")
				if !ok || len(left) != gutter || strings.TrimSpace(text) != expected {
					t.Fatalf("annotation row %d = %q; want gutter at %d and text %q", j, rows[i-len(want)+j], gutter, expected)
				}
			}
			after := rows[i+2]
			if strings.Index(after, "│") == gutter || !strings.HasSuffix(after, "following code") {
				t.Fatalf("unannotated source should end the note gutter: %q", after)
			}
		})
	}
}

const (
	navModified = "vendor/example.org/a/a.go"
	navDeleted  = "vendor/example.org/z/d.go"
)

func noteReview(t *testing.T) (*review, *notebook, note) {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const stale = "vendor/example.org/a/b.go"
	fixtureFile(t, dir, "vendor/modules.txt", "# example.org/a v1.0.0\n# example.org/z v1.0.0\n")
	fixtureFile(t, dir, navModified, "first\nremoved\n")
	fixtureFile(t, dir, navDeleted, "base first\nbase last\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, navModified, "first\nadded\nworking last\ntrailing\n")
	fixtureFile(t, dir, stale, "different patch\n")
	fixtureFile(t, dir, "vendor/example.org/a/c.go", "no notes\n")
	if err := os.Remove(filepath.Join(dir, navDeleted)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	staleNote := note{Path: stale, Patch: patchID("previous patch"), Start: 1, End: 1}
	book := &notebook{dir: dir, notes: []note{staleNote}}
	for _, c := range r.Files {
		var inputs []string
		switch c.Path {
		case navModified:
			inputs = []string{"old 2:removed text", "3-4 current range", "3:same start"}
		case navDeleted:
			inputs = []string{"2:deleted file"}
		default:
			continue
		}
		patch, err := r.Patch(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, input := range inputs {
			if err := book.Add(c, patch, input); err != nil {
				t.Fatal(err)
			}
		}
	}
	return r, book, staleNote
}

func TestInlineNoteNavigation(t *testing.T) {
	r, book, staleNote := noteReview(t)
	b := newBrowser(r, book)
	key := func(k string) { b.key(k, 12) }
	jump := func(k string, view screen, path, want string) {
		t.Helper()
		key(k)
		_, got, _ := b.row(b.pos[b.view].index)
		if b.view != view || b.file().Path != path || got != want {
			t.Fatalf("%q selected view %d, %s %q; want view %d, %s %q", k, b.view, b.file().Path, got, view, path, want)
		}
	}
	stop := func(k, message string) {
		t.Helper()
		view, pos := b.view, b.pos
		key(k)
		if b.view != view || b.pos != pos || !strings.Contains(b.status, message) {
			t.Fatalf("%q moved from %v to %v or missed the boundary message: %q", k, pos, b.pos, b.status)
		}
	}

	key("right")
	key("right")
	jump("shiftDown", diffScreen, navModified, "-removed")
	stop("shiftUp", "No previous note")
	jump("shiftDown", diffScreen, navModified, "+working last")
	jump("shiftDown", diffScreen, navDeleted, "-base last")
	stop("shiftDown", "No next note")
	jump("shiftUp", diffScreen, navModified, "+working last")

	key("f")
	key("g")
	jump("shiftDown", sourceScreen, navModified, "working last")
	stop("shiftUp", "No previous note")
	jump("shiftDown", sourceScreen, navDeleted, "base last")
	stop("shiftDown", "No next note")
	jump("shiftUp", sourceScreen, navModified, "working last")

	key("n")
	for _, scope := range []int{-1, b.fileIndex()} {
		if b.noteFile != scope {
			key("\t")
		}
		key("g")
		stop("shiftUp", "No previous note")
		key("G")
		stop("shiftDown", "No next note")
	}

	b = newBrowser(r, &notebook{notes: []note{staleNote}})
	key("right")
	key("right")
	key("G")
	jump("shiftUp", diffScreen, navModified, "+trailing")
	key("f")
	key("g")
	jump("shiftDown", sourceScreen, navModified, "first")
}

func TestEditNoteKeys(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/file.go", "one\na long second line to pan across\nthree\n")
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(r, &notebook{dir: dir})
	keys := func(seq ...string) {
		for _, k := range seq {
			b.key(k, 12)
		}
	}
	typeText := func(s string) {
		for _, r := range s {
			keys(string(r))
		}
	}
	wantSaved := func(want ...string) {
		t.Helper()
		book, err := openNotebook(dir)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range book.For(b.file(), b.patch) {
			got = append(got, n.String())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("saved %q, want %q", got, want)
		}
	}

	keys("right", "right", "G", "k", "a")
	typeText("check")
	keys("\r")
	wantSaved("2: check")

	// Edit the selected inline note in place, including a multibyte rune.
	keys("e")
	typeText(" éx")
	keys("left", "\x7f")
	typeText("λ")
	keys("right", "\x7f", "\r")
	wantSaved("2: check λ")

	keys("e", "\x15")
	typeText("0:invalid")
	keys("\r")
	var out strings.Builder
	if err := b.render(&out, 12, 100); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "0:invalid") {
		t.Fatal("invalid draft disappeared from the editor")
	}
	keys("escape")
	wantSaved("2: check λ")

	keys("a", "\x15")
	typeText("1-3:range")
	keys("\r", "j", "e")
	if b.view != noteScreen {
		t.Fatal("editing a shared row should let the reviewer select a note")
	}
	keys("G", "e", "\x15")
	typeText("3:revised")
	keys("\r")
	wantSaved("1-3: range", "3: revised")

	// Reopen the list with n, then edit the other note.
	keys("escape", "n", "g", "e", "\x15")
	typeText("1-2:finished")
	keys("\r")
	wantSaved("1-2: finished", "3: revised")

	// Moving the note to a new range in full-file view selects its start.
	keys("escape", "f", "g", "j")
	if err := b.render(io.Discard, 6, 20); err != nil {
		t.Fatal(err)
	}
	keys(">")
	if b.pos[sourceScreen].shift == 0 {
		t.Fatal("expected the source line to be panned before saving")
	}
	keys("e", "\x15")
	typeText("1-3:review\u00a0full\u3000range")
	keys("\r")
	wantSaved("1-3: review\u00a0full\u3000range", "3: revised")
	if p := b.pos[sourceScreen]; b.view != sourceScreen || p.index != 0 || p.shift != 0 || !p.center {
		t.Fatalf("inline edit did not jump to the new range: view %v, cursor %+v", b.view, p)
	}
}

func TestStaleNoteDraft(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"add in diff", []string{"right", "right", "shiftDown", "a"}},
		{"edit in diff", []string{"right", "right", "shiftDown", "e"}},
		{"edit in full file", []string{"right", "right", "f", "G", "e"}},
		{"edit in list", []string{"n", "e"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, book, _ := noteReview(t)
			b := newBrowser(r, book)
			for _, k := range tc.keys {
				b.key(k, 12)
			}
			b.pasteNote("draft change")
			draft := b.input
			before, err := openNotebook(book.dir)
			if err != nil {
				t.Fatal(err)
			}
			fixtureFile(t, r.dir, navModified, "updated during review\n")
			b.key("\r", 12)
			if !b.editing || b.input != draft || !strings.Contains(b.status, errReviewChanged.Error()) {
				t.Fatalf("stale save: editing %v, draft %q, status %q", b.editing, b.input, b.status)
			}
			frame := strings.Join(noteFrame(t, b, 12, 120), "\n")
			if !strings.Contains(frame, "draft change") || !strings.Contains(frame, errReviewChanged.Error()) {
				t.Fatalf("stale save should show the draft and error together: %q", frame)
			}
			after, err := openNotebook(book.dir)
			if err != nil || !slices.Equal(before.notes, after.notes) {
				t.Fatalf("stale save changed the notebook: %v, %v", after, err)
			}
		})
	}
}

func TestNotePromptLocation(t *testing.T) {
	styles := regexp.MustCompile("\x1b\\[[0-9;]*m")
	for _, tc := range []struct{ draft, display string }{
		{"43: double-check 45-50", "line 43: double-check 45-50"},
		{"43-", "lines 43-"},
		{"43-50: check", "lines 43-50: check"},
		{"old 43: check", "old line 43: check"},
		{"old 43-50: check", "old lines 43-50: check"},
	} {
		b := newBrowser(&review{Files: []change{{Path: "vendor/x.go"}}}, &notebook{})
		b.view, b.lines = diffScreen, []diffRow{{text: "+selected code", new: 1}}
		b.key("a", 8)
		b.key("\x15", 8)
		b.pasteNote(tc.draft)
		b.key("home", 8)
		for _, r := range tc.draft {
			var frame strings.Builder
			if err := b.render(&frame, 8, 100); err != nil {
				t.Fatal(err)
			}
			if got := styles.ReplaceAllString(frame.String(), ""); !strings.Contains(got, tc.display) {
				t.Fatalf("draft %q at byte %d: missing %q in %q", tc.draft, b.inputPos, tc.display, got)
			}
			if !strings.Contains(frame.String(), "\x1b[4;7m"+string(r)+"\x1b[24;27m") {
				t.Fatalf("draft %q at byte %d: wanted caret on %q in %q", tc.draft, b.inputPos, r, frame.String())
			}
			b.key("right", 8)
		}
		if b.input != tc.draft || b.inputPos != len(tc.draft) {
			t.Fatalf("edited draft %q, caret %d; want %q, %d", b.input, b.inputPos, tc.draft, len(tc.draft))
		}
	}
}

func TestEditorCtrlD(t *testing.T) {
	b := &browser{}
	b.startInput("1: aλz", note{})
	b.inputPos = len("1: a")
	if b.key("\x04", 8) || b.input != "1: az" || !b.editing {
		t.Fatalf("Ctrl-D at λ: draft %q, editing %t", b.input, b.editing)
	}
	b.key("end", 8)
	if b.key("\x04", 8) || b.input != "1: az" {
		t.Fatal("Ctrl-D at end of draft should keep it open")
	}
	b.editing = false
	b.deleting = &note{}
	if b.key("\x04", 8) || b.deleting == nil {
		t.Fatal("Ctrl-D closed the pending deletion")
	}
	b.deleting = nil
	if !b.key("\x04", 8) {
		t.Fatal("Ctrl-D should quit while browsing")
	}
}

func TestMultilineNoteEditing(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/review.go", "one\ntwo\n")
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	book := &notebook{dir: dir}
	b := newBrowser(r, book)
	for _, k := range []string{"right", "right", "G", "K", "a"} {
		b.key(k, 8)
	}
	b.pasteNote("oneend")
	for range len("end") {
		b.key("left", 8)
	}
	b.key("newline", 8)
	b.key("newline", 8)
	b.pasteNote("two\r\n")
	const draft = "1-2: one\n\ntwo\nend"
	if !b.editing || b.input != draft || len(book.notes) != 0 {
		t.Fatalf("before save: editing %t, draft %q, notes %v", b.editing, b.input, book.notes)
	}
	b.key("\r", 8)
	b.key("e", 8)
	if !b.editing || b.input != draft {
		t.Fatalf("reopened draft: editing %t, input %q, status %q", b.editing, b.input, b.status)
	}
	if err := b.render(io.Discard, 10, 100); err != nil {
		t.Fatal(err)
	}
	b.key("up", 8)
	b.key("!", 8)
	b.key("down", 8)
	b.key("?", 8)
	b.key("\r", 8)
	b.key("e", 8)
	b.key("newline", 8)
	b.pasteNote("discard this paragraph")
	b.key("escape", 8)
	if b.editing {
		t.Fatal("Esc left the draft open")
	}
	reopened, err := openNotebook(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.For(b.file(), b.patch); len(got) != 1 || got[0].String() != "1-2: one\n\ntwo!\nend?" {
		t.Fatalf("saved notes %v, status %q", got, b.status)
	}
}

func noteFrame(t *testing.T, b *browser, height, width int) []string {
	t.Helper()
	var buf strings.Builder
	if err := b.render(&buf, height, width); err != nil {
		t.Fatal(err)
	}
	ansi := regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	rows := strings.Split(ansi.ReplaceAllString(buf.String(), ""), "\r\n")
	if len(rows) != height {
		t.Fatalf("got %d rows for a %d-row terminal: %q", len(rows), height, rows)
	}
	for _, row := range rows {
		if textCells(row) > width {
			t.Fatalf("%d-column row overflowed: %q", width, row)
		}
	}
	return rows
}

func wantAdjacentRows(t *testing.T, rows []string, texts ...string) {
	t.Helper()
	at := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, texts[0]) })
	if at < 0 || at+len(texts) > len(rows) {
		t.Fatalf("missing block %q in %q", texts, rows)
	}
	for i, text := range texts {
		if !strings.Contains(rows[at+i], text) {
			t.Fatalf("expected consecutive rows %q, got %q", texts, rows)
		}
	}
}

func TestActiveDraftLine(t *testing.T) {
	b := newBrowser(&review{Files: []change{{Path: "vendor/x.go"}}}, &notebook{})
	b.view, b.lines = diffScreen, []diffRow{{text: "+code", new: 1}}
	b.key("a", 8)
	b.pasteNote("first\n\nlast")
	const stripe = "\x1b[38;5;235;48;5;153m\x1b[K"
	ansi := regexp.MustCompile("\x1b\\[[0-9;]*[mK]")
	frame := func() string {
		t.Helper()
		var out strings.Builder
		if err := b.render(&out, 10, 40); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	for _, want := range []string{"last", "", "line 1: first"} {
		raw := frame()
		_, tail, ok := strings.Cut(raw, "\x1b[33m │ "+stripe)
		line, _, _ := strings.Cut(tail, "\r\n")
		if !ok || strings.Count(raw, stripe) != 1 || strings.TrimSpace(ansi.ReplaceAllString(line, "")) != want {
			t.Fatalf("expected a single highlight after the gutter on %q: %q", want, raw)
		}
		b.key("up", 8)
	}
	b.key("escape", 8)
	if strings.Contains(frame(), stripe) {
		t.Fatal("edit highlight remained after leaving the editor")
	}
}

func TestNoteEditorViewport(t *testing.T) {
	b := newBrowser(&review{Files: []change{{Path: "vendor/x.go"}}}, &notebook{})
	b.view, b.source = sourceScreen, make([]string, 24)
	b.source[0] = "reviewed source"
	b.pos[sourceScreen] = cursor{index: 23, offset: 18}
	b.comments = []note{{filename: "first.json", Path: b.file().Path, Start: 1, End: 24, Comment: "first"}}
	b.starts = indexNoteStarts(b.comments)
	b.key("e", 8)
	const height = 12
	for _, shortcut := range []string{"Alt+Enter", "Shift+Enter"} {
		b.shiftEnter = shortcut == "Shift+Enter"
		rows := noteFrame(t, b, height, 110)
		wantAdjacentRows(t, rows, "lines 1-24: first", "reviewed source")
		if !strings.Contains(strings.Join(rows, "\n"), shortcut) {
			t.Fatalf("single-line editor with %s: %q", shortcut, rows)
		}
	}
	b.pasteNote("\nsecond\nthird\nfourth\nfifth\nsixth")
	rows := noteFrame(t, b, height, 110)
	wantAdjacentRows(t, rows, "lines 1-24: first", "second", "third", "fourth", "fifth", "sixth", "reviewed source")
	wantAdjacentRows(t, noteFrame(t, b, 4, 40), "fifth", "sixth")
	for range 5 {
		b.key("up", 8)
		rows = noteFrame(t, b, 4, 40)
	}
	wantAdjacentRows(t, rows, "lines 1-24: first", "second")

	draft := "1: begin" + strings.Repeat("界", 90) + "end!"
	b.key("\x15", 8)
	b.pasteNote(draft)
	rows = noteFrame(t, b, height, 40)
	first := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "begin") })
	last := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "end!") })
	if first < 0 || last-first < 4 || b.input != draft {
		t.Fatalf("soft-wrapped draft: %q, rows %q", b.input, rows)
	}
	wantAdjacentRows(t, rows, "end!", "reviewed source")
	b.key("up", 8)
	if b.inputPos >= len(draft) || !utf8.ValidString(draft[:b.inputPos]) {
		t.Fatalf("up within wrapped text: byte %d of %q", b.inputPos, draft)
	}
	b.key("down", 8)
	if b.inputPos != len(draft) {
		t.Fatalf("down within wrapped text: byte %d, want %d", b.inputPos, len(draft))
	}
}

func TestDraftPushesCodeDown(t *testing.T) {
	b := newBrowser(&review{Files: []change{{Path: "vendor/x.go"}}}, &notebook{})
	b.view = diffScreen
	for i, code := range []string{"+one", "+two", "+three", "+four"} {
		b.lines = append(b.lines, diffRow{new: i + 1, text: code})
	}
	b.pos[diffScreen].index = 2
	start := noteFrame(t, b, 8, 70)
	b.key("a", 6)
	b.pasteNote("first")
	frame := func() []string { return noteFrame(t, b, 8, 70) }
	wantAdjacentRows(t, frame(), "+one", "+two", "line 3: first", "+three", "+four")

	b.pasteNote("\nsecond\nthird\nfourth")
	wantAdjacentRows(t, frame(), "+one", "+two", "line 3: first", "second", "third", "fourth")
	b.key("newline", 6)
	b.pasteNote("fifth")
	wantAdjacentRows(t, frame(), "+two", "line 3: first", "second", "third", "fourth", "fifth")
	b.key("escape", 6)
	if got := frame(); !slices.Equal(got, start) {
		t.Fatalf("cancel did not restore the review: %q", got)
	}
}

func TestDraftScrollsPastSavedNote(t *testing.T) {
	for _, tc := range []struct {
		name string
		line int
	}{{"previous line", 2}, {"shared line", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBrowser(&review{Files: []change{{Path: "vendor/x.go"}}}, &notebook{})
			b.view, b.source = sourceScreen, []string{"one", "two", "three", "four"}
			b.lines = []diffRow{{new: 3, text: "+three"}}
			b.comments = []note{{Start: tc.line, End: tc.line, Comment: "saved first\nsaved middle\nsaved last"}}
			b.starts = indexNoteStarts(b.comments)
			b.pos[sourceScreen].index = 2
			b.key("a", 8)
			b.pasteNote("first\nsecond\nthird")
			body := func() []string {
				rows := noteFrame(t, b, 10, 70)[2:]
				for i := range rows {
					rows[i] = strings.TrimSpace(rows[i])
				}
				return rows
			}
			prev := body()
			wantAdjacentRows(t, prev, "saved first", "saved middle", "saved last")
			for _, text := range []string{"fourth", "fifth", "sixth"} {
				b.pasteNote("\n" + text)
				rows := body()
				if !slices.Equal(rows[:len(rows)-1], prev[1:]) || rows[len(rows)-1] != "│ "+text {
					t.Fatalf("inserting %q should scroll one row: before %q, after %q", text, prev, rows)
				}
				prev = rows
			}
		})
	}
}

func TestNoteDraftAnchor(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/x.go", "first code\nsecond code\nthird code\nfourth code\nlast code\n")
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range []screen{diffScreen, sourceScreen} {
		b := newBrowser(r, &notebook{dir: t.TempDir()})
		keys := func(keys ...string) {
			for _, k := range keys {
				b.key(k, 12)
			}
		}
		keys("right", "right", "G", "k", "k", "k", "J", "a")
		b.pasteNote("original comment")
		rows := noteFrame(t, b, 18, 100)
		wantAdjacentRows(t, rows, "lines 2-3: original comment", "second code", "third code")
		for _, row := range rows {
			if strings.HasSuffix(row, " code") {
				covered := strings.HasSuffix(row, "second code") || strings.HasSuffix(row, "third code")
				if strings.HasPrefix(row, " │") != covered {
					t.Fatalf("incorrect gutter for draft on lines 2-3: %q", row)
				}
			}
		}
		keys("\r")
		if view == sourceScreen {
			keys("f")
		}
		keys("j", "e", "\x15")
		b.pasteNote("5: relocated")
		rows = noteFrame(t, b, 18, 100)
		wantAdjacentRows(t, rows, "line 5: relocated", "second code")
		if strings.Contains(strings.Join(rows, "\n"), "original comment") {
			t.Fatalf("saved note still visible beside its draft: %q", rows)
		}
		keys("escape")
		wantAdjacentRows(t, noteFrame(t, b, 18, 100), "Note 2-3: original comment", "second code")
		keys("e", "\x15")
		b.pasteNote("5: relocated")
		keys("\r")
		wantAdjacentRows(t, noteFrame(t, b, 18, 100), "Note 5: relocated", "last code")
	}
}

func TestAddNoteFromFullFile(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	gap := strings.Repeat("unchanged\n", 10)
	fixtureFile(t, dir, "vendor/a.go", gap+"previous line\n")
	fixtureFile(t, dir, "vendor/z.go", "deleted line\n")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, "vendor/a.go", gap+"changed line\n")
	if err := os.Remove(filepath.Join(dir, "vendor/z.go")); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		file             int
		key, place, code string
	}{
		{0, "g", "", "unchanged"},
		{0, "G", "11", "changed line"},
		{1, "g", "old 1", "deleted line"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			b := newBrowser(r, &notebook{dir: t.TempDir()})
			if err := b.openFile(tc.file); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"f", tc.key, "a"} {
				b.key(k, 10)
			}
			if tc.place == "" {
				if b.editing || b.view != sourceScreen || !strings.Contains(b.status, "diff hunk") {
					t.Fatalf("outside a hunk: editing %v, view %v, status %q", b.editing, b.view, b.status)
				}
				return
			}
			if !b.editing || b.view != sourceScreen || b.input != tc.place+": " {
				t.Fatalf("full-file add: editing %v, view %v, draft %q", b.editing, b.view, b.input)
			}
			b.pasteNote("full-file note")
			wantAdjacentRows(t, noteFrame(t, b, 14, 80), "full-file note", tc.code)
			b.key("\r", 10)
			wantAdjacentRows(t, noteFrame(t, b, 10, 80), "Note "+tc.place+": full-file note", tc.code)
		})
	}
}

func TestEditNoteWithSharedStart(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newBrowser(r, book)
	keys := func(keys ...string) {
		for _, key := range keys {
			b.key(key, 12)
		}
	}
	keys("right", "right", "G", "e", "\x15")
	b.pasteNote("3-4: draft at shared start")
	wantAdjacentRows(t, noteFrame(t, b, 14, 85), "draft at shared start", "Note 3: same start", "+working last")
	keys("escape", "n", "\t", "g", "j", "e", "\x15")
	const comment = "moved note\nsecond\nthird\nfourth\nfifth\nsixth"
	b.pasteNote("1: " + comment)
	rows := noteFrame(t, b, 14, 85)
	wantAdjacentRows(t, rows, "removed text", "line 1: moved note", "second", "third", "fourth", "fifth", "sixth", "same start")
	if !strings.Contains(rows[0], "This file") || !strings.Contains(rows[1], vendorRelative(navModified)) {
		t.Fatalf("list draft lost its scope or file heading: %q", rows)
	}
	if strings.Contains(strings.Join(rows, "\n"), "current range") {
		t.Fatalf("list showed both the original note and its draft: %q", rows)
	}
	wantAdjacentRows(t, noteFrame(t, b, 6, 85), "third", "fourth", "fifth", "sixth")
	wantAdjacentRows(t, noteFrame(t, b, 14, 85), "removed text", "line 1: moved note", "second", "third", "fourth", "fifth", "sixth", "same start")
	b.key("\r", 12)
	if b.view != noteScreen || b.pos[noteScreen].index != 0 || book.notes[b.selectedNote().note].Comment != comment {
		t.Fatalf("saving the range lost the selected note: view %v, status %q", b.view, b.status)
	}
}

func TestEmptyFileNoteKeys(t *testing.T) {
	b := newBrowser(&review{Files: []change{{Path: "vendor/empty"}}}, &notebook{})
	b.comments = []note{{Start: 1, End: 1}}
	for _, view := range []screen{diffScreen, sourceScreen} {
		b.view = view
		for _, key := range []string{"e", "d"} {
			b.key(key, 8)
			if b.editing || b.deleting != nil || b.status == "" {
				t.Fatalf("key %s on empty view %v: editing %v, deleting %v, status %q", key, view, b.editing, b.deleting, b.status)
			}
		}
	}
}

func TestAddNoteFromDiffSelection(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const file = "vendor/f.go"
	gap := strings.Repeat("unchanged\n", 12)
	fixtureFile(t, dir, file, "first\nold one\nold two\n"+gap+"old\n")
	fixtureGit(t, dir, "add", file)
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, file, "first\nnew one\nnew two\n"+gap+"new\n")
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		row   int
		keys  []string
		place string
		above string
	}{
		{"hunk header keeps prompt empty", 0, nil, "", "@@ -"},
		{"context uses current side", 1, nil, "1", " first"},
		{"removed line", 2, nil, "old 2", "-old one"},
		{"added line", 4, nil, "2", "+new one"},
		{"up past deletions", 4, []string{"altUp"}, "1-2", " first"},
		{"shrink reverse and stop at hunk", 3, []string{"K", "J", "altDown", "J", "J", "J"}, "old 3-6", "-old two"},
		{"visual line movement", 4, []string{"v", "down", "j", "k"}, "2-3", "+new one"},
		{"escape clears range", 4, []string{"J", "escape"}, "3", "+new two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := &notebook{dir: t.TempDir()}
			b := newBrowser(r, book)
			if err := b.openFile(0); err != nil {
				t.Fatal(err)
			}
			b.pos[diffScreen].index = slices.IndexFunc(b.lines, func(row diffRow) bool {
				return strings.HasPrefix(row.text, "@@ ")
			}) + tc.row
			for _, k := range tc.keys {
				b.key(k, 10)
			}
			b.key("a", 10)
			if tc.place == "" {
				if !b.editing || b.input != "" {
					t.Fatalf("hunk-header draft = %q, editing = %t", b.input, b.editing)
				}
				b.pasteNote("choosing a location")
				wantAdjacentRows(t, noteFrame(t, b, 16, 90), "choosing a location", tc.above)
				return
			}
			for _, k := range []string{"J", "K", "v", "d"} {
				b.key(k, 10)
			}
			wantAdjacentRows(t, noteFrame(t, b, 16, 90), "JKvd", tc.above)
			b.key("\r", 10)
			got := book.For(b.file(), b.patch)
			if len(got) != 1 || got[0].String() != tc.place+": JKvd" {
				t.Fatalf("saved notes = %v, want %s: JKvd (status %q)", got, tc.place, b.status)
			}
		})
	}
}

func TestDeleteNoteKeys(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newBrowser(r, book)
	keys := func(seq ...string) {
		for _, k := range seq {
			b.key(k, 12)
		}
	}
	wantList := func(count int, selected string) {
		t.Helper()
		if b.view != noteScreen || b.count() != count {
			t.Fatalf("view %d has %d rows, want list of %d notes", b.view, b.count(), count)
		}
		if count > 0 {
			_, got, _ := b.row(b.pos[noteScreen].index)
			if got != selected {
				t.Fatalf("selected %q, want %q", got, selected)
			}
		}
	}
	keys("right", "right", "shiftDown") // single note on a removed line
	for _, cancel := range []string{"escape", "n"} {
		keys("d", cancel, "y")
		if b.view != diffScreen || b.lines[b.pos[diffScreen].index].text != "-removed" || len(b.comments) != 3 {
			t.Fatalf("%q did not cancel the deletion in place", cancel)
		}
	}
	keys("d", "y")
	if len(b.comments) != 2 || len(b.notesAt(b.pos[diffScreen].index)) != 0 {
		t.Fatal("confirmed deletion left the inline note visible")
	}
	keys("G", "d")
	if b.deleting == nil || b.deleting.String() != "3-4: current range" {
		t.Fatalf("delete from the end of the range selected %v", b.deleting)
	}
	keys("escape", "k", "d")
	wantList(2, "3-4: current range")
	keys("G", "d", "y")
	wantList(1, "3-4: current range")
	keys("\t")
	wantList(2, "3-4: current range")
	keys("d", "y")
	wantList(1, "old 2: deleted file")
	keys("d", "y", "d", "y")
	wantList(0, "")

	reopened, err := openNotebook(book.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.notes) != 0 {
		t.Fatalf("deleted notes reappeared on disk: %v", reopened.notes)
	}
}

func TestDeleteFromScrolledNotes(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		if err := book.Add(b.file(), b.patch, fmt.Sprintf("1: comment %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	b.key("n", 5)
	for range 10 {
		b.key("shiftDown", 5)
	}
	if err := b.render(io.Discard, 8, 60); err != nil {
		t.Fatal(err)
	}
	want := b.pos[noteScreen]
	next := book.notes[b.shownNotes[want.index+1].note]
	b.key("d", 5)
	b.key("y", 5)
	if err := b.render(io.Discard, 8, 60); err != nil {
		t.Fatal(err)
	}
	if p := b.pos[noteScreen]; p.offset != want.offset || book.notes[b.selectedNote().note] != next {
		t.Fatalf("after deletion: offset %d, want %d; selected %v, want %v", p.offset, want.offset, book.notes[b.selectedNote().note], next)
	}
}

func TestGlobalNoteList(t *testing.T) {
	r, book, _ := noteReview(t)
	book.notes = append(book.notes, note{Path: "vendor/outside.go", Comment: "outside the active review"})
	b := newBrowser(r, book)
	keys := func(seq ...string) {
		for _, k := range seq {
			b.key(k, 12)
		}
	}
	selected := func() string {
		_, s, _ := b.row(b.pos[b.view].index)
		return s
	}
	visible := func(labels ...string) {
		t.Helper()
		var frame strings.Builder
		if err := b.render(&frame, 12, 60); err != nil {
			t.Fatal(err)
		}
		for _, label := range labels {
			if !strings.Contains(frame.String(), label) {
				t.Fatalf("view %d is missing %q: %s", b.view, label, frame.String())
			}
		}
	}
	listSize := func(scope string, want int) {
		t.Helper()
		if b.view != noteScreen || b.count() != want {
			t.Fatalf("note list: view = %d, rows = %d; want %d notes", b.view, b.count(), want)
		}
		visible("Notes · "+scope, "Tab", "n back")
	}
	choose := func(comment string) {
		t.Helper()
		keys("g")
		for range b.count() {
			if strings.Contains(selected(), comment) {
				return
			}
			keys("j")
		}
		t.Fatalf("note list is missing %q", comment)
	}
	// Verify the complete return position, even after editing another file.
	roundTrip := func(exit string, visit func()) {
		t.Helper()
		visible("n notes")
		if b.view == diffScreen || b.view == sourceScreen {
			visible("Shift+↑ prev note", "Shift+↓ next note")
		}
		origin, pos, row, patch := b.view, b.pos, selected(), b.patch
		keys("n")
		listSize("All files", 4) // excludes a stale note and a path outside the review
		visible("Tab →", "Enter jump")
		if visit != nil {
			visit()
		}
		keys(exit)
		if b.view != origin || b.patch != patch || selected() != row {
			t.Fatalf("closing the list changed origin: want view %d, row %q", origin, row)
		}
		for _, v := range []screen{moduleScreen, fileScreen, diffScreen, sourceScreen} {
			if b.pos[v] != pos[v] {
				t.Fatalf("view %d cursor = %+v, want %+v", v, b.pos[v], pos[v])
			}
		}
	}

	keys("G") // last module contains the deleted file
	roundTrip("escape", func() {
		choose("removed text") // at module level, use the highlighted note's file
		keys("\t")
		listSize("This file", 3)
		if got := selected(); got != "old 2: removed text" {
			t.Fatalf("this-file note row = %q, want line and comment only", got)
		}
		keys("\t")
		listSize("All files", 4)
		if got := selected(); got != "old 2: removed text" {
			t.Fatalf("all-files note row = %q, want line and comment only", got)
		}
	})

	keys("right")
	roundTrip("n", func() {
		choose("removed text") // from the files view, use the selected file
		visible("Tab → Only d.go")
		keys("\t")
		listSize("This file", 1)
		visible("Tab → All files")
		if !strings.Contains(selected(), "deleted file") {
			t.Fatal("file filter used a note from another file")
		}
	})
	keys("right", "G")
	roundTrip("left", nil)
	keys("f", "g")
	roundTrip("escape", func() {
		choose("removed text")
		keys("e", "\x15")
		for _, ch := range "old 1-2:edited range" {
			keys(string(ch))
		}
		keys("\r")
		listSize("All files", 4)
		choose("edited range")
	})

	keys("n")
	choose("edited range")
	keys("\r")
	if b.view != diffScreen || b.file().Path != navModified || selected() != " first" {
		t.Fatal("Enter did not open the other file at the first line of the old-side range")
	}

	keys("escape", "j", "n", "\t") // next file has only a stale note
	listSize("This file", 0)
	visible("b.go", "example.org/a", "No notes for this file")
	keys("\t")
	listSize("All files", 4)
}

func TestNoteListFocus(t *testing.T) {
	r, book, _ := noteReview(t)
	c := r.Files[0]
	patch, err := r.Patch(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Add(c, patch, "2-3: starts earlier"); err != nil {
		t.Fatal(err)
	}
	b := newBrowser(r, book)
	check := func(want string, keys ...string) {
		t.Helper()
		for _, k := range keys {
			b.key(k, 12)
		}
		b.key("n", 12)
		if b.view != noteScreen || b.noteFile >= 0 || b.count() == 0 {
			t.Fatalf("expected the all-files notes list after %q", keys)
		}
		if got := book.notes[b.selectedNote().note].String(); got != want {
			t.Fatalf("opening notes after %q selected %q, want %q", keys, got, want)
		}
	}

	check("old 2: removed text", "right", "right", "shiftDown")
	check("3-4: current range", "n", "shiftDown", "shiftDown")
	check("3: same start", "j", "\r")
	for _, key := range []string{"e", "d", "c"} {
		b.key("\r", 12)
		b.key(key, 12)
		if b.view != noteScreen || b.noteFile != b.fileIndex() {
			t.Fatalf("%q did not open the shared-line chooser", key)
		}
		if got := book.notes[b.selectedNote().note].String(); got != "3: same start" {
			t.Fatalf("%q selected %q after opening the note on line 3", key, got)
		}
	}
	check("3-4: current range", "n", "f", "j")
	check("old 2: deleted file", "n", "shiftDown")
	check("3-4: current range", "n", "shiftUp")
	check("2-3: starts earlier", "n", "g")
}

func TestNoteListWithChangedFile(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newBrowser(r, book)
	b.key("n", 12)
	b.key("n", 12)
	fixtureFile(t, r.dir, navModified, "changed during review\n")
	b.key("n", 12)
	if b.view != noteScreen || b.count() != 1 || r.Files[b.selectedNote().file].Path != navDeleted {
		t.Fatalf("notes after file change: view %v, notes %+v", b.view, b.shownNotes)
	}
	if !strings.Contains(b.status, "1 skipped") {
		t.Fatalf("missing changed-file notice: %q", b.status)
	}
}

func TestJumpPastChangedFile(t *testing.T) {
	r, book, stale := noteReview(t)
	b := newBrowser(r, book)
	fixtureFile(t, r.dir, stale.Path, "changed after opening\n")
	for _, key := range []string{"right", "right", "G", "shiftDown"} {
		b.key(key, 12)
	}
	if b.file().Path != navDeleted || !strings.Contains(b.status, "1 skipped") {
		t.Fatalf("next note: file %q, status %q", b.file().Path, b.status)
	}
	b.key("shiftUp", 12)
	if b.file().Path != navModified || !strings.Contains(b.status, "1 skipped") {
		t.Fatalf("previous note: file %q, status %q", b.file().Path, b.status)
	}
}

func TestNoteFileHeadings(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newBrowser(r, book)
	b.key("n", 10)
	ansi := regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	listRows := func(height int) []string {
		t.Helper()
		var frame strings.Builder
		if err := b.render(&frame, height, 80); err != nil {
			t.Fatal(err)
		}
		rows := strings.Split(ansi.ReplaceAllString(frame.String(), ""), "\r\n")
		if len(rows) != height {
			t.Fatalf("%d-row terminal rendered %d rows: %q", height, len(rows), rows)
		}
		return rows[1 : len(rows)-1]
	}
	heading := func(row, path string) {
		t.Helper()
		if row != " "+path {
			t.Fatalf("expected heading for %s, got %q", path, row)
		}
	}

	rows := listRows(12)
	heading(rows[0], "example.org/a/a.go")
	heading(rows[4], "example.org/z/d.go")
	for _, file := range []string{"a.go", "d.go"} {
		if strings.Count(strings.Join(rows, "\n"), file) != 1 {
			t.Fatalf("expected one heading for %s: %q", file, rows)
		}
	}
	for i := 1; i < b.count(); i++ {
		b.key("j", 1)
		rows := listRows(4)
		n := book.notes[b.selectedNote().note]
		heading(rows[0], strings.TrimPrefix(n.Path, "vendor/"))
		if b.pos[noteScreen].index != i || strings.TrimSpace(rows[1]) != n.String() {
			t.Fatalf("selecting note %d in a one-note viewport: %q", i, rows)
		}
	}
}

func TestNoteFileHeadingPath(t *testing.T) {
	const file = "vendor/github.com/Masterminds/goutils/cryptorandomstringutils.go"
	for _, tc := range []struct {
		path string
		cols int
		want string
	}{
		{file, 80, "github.com/Masterminds/goutils/\x1b[1mcryptorandomstringutils.go\x1b[22m"},
		{file, 40, "…/goutils/\x1b[1mcryptorandomstringutils.go\x1b[22m"},
		{"vendor/modules.txt", 40, "\x1b[1mmodules.txt\x1b[22m"},
		{"vendor/x/\u202e.go", 40, "x/\x1b[1m⟦U+202E⟧.go\x1b[22m"},
	} {
		if got := noteFileHeading(tc.path, tc.cols); got != " "+tc.want {
			t.Errorf("heading for %q at %d columns = %q, want %q", tc.path, tc.cols, got, " "+tc.want)
		}
	}
}

func TestNoteScopeTarget(t *testing.T) {
	r := &review{Files: []change{
		{Path: "vendor/example.org/first/parser/types.go"},
		{Path: "vendor/example.org/second/parser/types.go"},
		{Path: "vendor/github.com/felixge/fgprof/fgprof.go"},
	}}
	b := newBrowser(r, nil)
	b.view, b.listOrigin, b.noteFile = noteScreen, fileScreen, -1
	for i, want := range []string{"first/parser/types.go", "second/parser/types.go", "fgprof.go"} {
		b.pos[fileScreen].index = i
		if title := b.noteListTitle(80); !strings.HasSuffix(title, "Tab → Only "+want) {
			t.Errorf("filter target for %s: %q", r.Files[i].Path, title)
		}
	}
	if title := b.noteListTitle(45); !strings.HasSuffix(title, "fgprof.go") || strings.Contains(title, "…") {
		t.Errorf("narrow filter title: %q", title)
	}
}

func TestCopyNotes(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const file = "vendor/a.go"
	const tail = "end\ncontext two\ncontext three\noutside hunk\n"
	fixtureFile(t, dir, file, "shared\n\tbase first\n\tbase middle\n\tbase last\n\tbase free\n"+tail)
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, file, "shared\n\twork free\n\twork first\n\twork middle\n\twork last\n"+tail)
	fixtureFile(t, dir, "vendor/b.go", "other\nfile\n")
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	book := &notebook{dir: dir}
	for _, c := range r.Files {
		patch, err := r.Patch(c)
		if err != nil {
			t.Fatal(err)
		}
		inputs := []string{"1-2:remote"}
		if c.Path == file {
			inputs = []string{"old 2-4:before", "3-5:after", "5-6:overlap"}
		}
		for _, text := range inputs {
			if err := book.Add(c, patch, text); err != nil {
				t.Fatal(err)
			}
		}
	}
	book.notes[1].Comment = "after\n\n\tsecond paragraph"
	b := newBrowser(r, book)
	var copied string
	b.copyText = func(s string) error { copied = s; return nil }
	keys := func(seq ...string) {
		for _, k := range seq {
			b.key(k, 12)
		}
	}
	seek := func(text string) {
		t.Helper()
		keys("g")
		for range b.count() {
			_, got, _ := b.row(b.pos[b.view].index)
			if got == text {
				return
			}
			keys("j")
		}
		t.Fatalf("missing row %q", text)
	}
	copyWant := func(want string) {
		t.Helper()
		copied = ""
		keys("c")
		if copied != want {
			t.Fatalf("copied %q, want %q (status %q)", copied, want, b.status)
		}
	}

	keys("right", "right")
	seek("--- a/vendor/a.go")
	copyWant("--- a/vendor/a.go\n")
	seek(" shared")
	copyWant(" shared\n")
	seek("-\tbase free")
	copyWant("-\tbase free\n")
	seek("+\twork free")
	copyWant("+\twork free\n")
	keys("f")
	copyWant("+\twork free\n")
	seek("outside hunk")
	copyWant(" outside hunk\n")
	keys("f")
	seek("-\tbase middle")
	copyWant("-\tbase first\n-\tbase middle\n-\tbase last\n| Note old 2-4: before\n")
	seek("+\twork middle")
	const current = "+\twork first\n+\twork middle\n+\twork last\n| Note 3-5: after\n|\n| \tsecond paragraph\n"
	copyWant(current)
	keys("f")
	copyWant(current)
	keys("f", "J") // select lines 4-5, intersecting both working-side notes
	selection, pos := b.selection, b.pos[diffScreen].index
	copyWant("+\twork middle\n+\twork last\n| Note 3-5: after\n|\n| \tsecond paragraph\n| Note 5-6: overlap\n")
	if b.selection != selection || b.pos[diffScreen].index != pos {
		t.Fatal("copy changed the selection")
	}
	keys("escape")
	copied = ""
	keys("c")
	if b.view != noteScreen || copied != "" {
		t.Fatal("overlapping notes should open the chooser before copying")
	}
	seek("5-6: overlap")
	copyWant("+\twork last\n end\n| Note 5-6: overlap\n")

	keys("n", "n", "G") // global list, on the other file's note
	copyWant("+other\n+file\n| Note 1-2: remote\n")
	if b.view != noteScreen || b.file().Path != file {
		t.Fatal("copying from the list navigated away")
	}
	b.copyText = func(string) error { return errors.New("clipboard unavailable") }
	keys("c")
	if !strings.Contains(b.status, "clipboard unavailable") {
		t.Fatalf("missing copy error in status %q", b.status)
	}
}
