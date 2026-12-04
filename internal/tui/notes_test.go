package tui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestInlineNotes(t *testing.T) {
	c := review.Change{Path: "vendor/x.go", Module: "x", Status: "M"}
	b := newTestBrowser(&review.Session{Changes: []review.Change{c}}, nil)
	b.view = diffScreen
	b.lines = review.Rows("@@ -4,3 +4,3 @@\n context\n-removed\n+added\n final")
	b.comments = []review.Note{
		{Old: true, Start: 5, End: 5, Comment: "removed note"},
		{Start: 5, End: 6, Comment: "first added note"},
		{Start: 5, End: 5, Comment: "second added note"},
	}
	b.starts = review.IndexNoteStarts(b.comments)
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
	b.review.Changes[0].Status = "D"
	if got := b.inlineNotes(4, 80, 5); len(got) != 1 || !strings.Contains(got[0], "removed note") {
		t.Fatalf("base notes = %q", got)
	}
}

func TestNoteGutterColor(t *testing.T) {
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go", Module: "x", Status: "M"}}}, nil)
	b.view = diffScreen
	b.lines = review.Rows("@@ -1,3 +1,3 @@\n context line\n-removed line\n+added line\n selected line")
	b.comments = []review.Note{
		{Start: 1, End: 3, Comment: "inline comment"},
		{Old: true, Start: 2, End: 2, Comment: "old comment"},
	}
	b.starts = review.IndexNoteStarts(b.comments)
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
	b := &browser{view: diffScreen, lines: []review.Row{{New: 1}}}
	b.starts = review.IndexNoteStarts([]review.Note{{Start: 1, End: 1, Comment: "review 界界界界界界界界界界界界 words beyond the edge"}})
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
	notes := []review.Note{{Start: 1, End: 1, Comment: "first\nabcde\tz"}}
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
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go", Module: "x", Status: "A"}}}, nil)
	b.view = diffScreen
	b.lines = review.Rows("@@ -0,0 +1,3 @@\n+one\n+chosen line\n+three")
	b.pos[diffScreen].index = 2
	b.comments = []review.Note{{Start: 2, End: 3, Comment: strings.Repeat("long comment ", 100)}}
	b.starts = review.IndexNoteStarts(b.comments)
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
			b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go", Module: "x", Status: tc.status}}}, nil)
			b.lines = review.Rows("@@ -1,3 +1,3 @@\n range start\n range end\n following code")
			b.source = []string{"range start", "range end", "following code"}
			b.view = tc.view
			n := review.Note{Old: tc.status == "D", Start: 1, End: 2, Comment: "first paragraph\r\n\r\nsecond paragraph\nfinal \x1b[2J"}
			b.comments = []review.Note{n}
			b.starts = review.IndexNoteStarts(b.comments)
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

func noteReview(t *testing.T) (*review.Session, *review.Notebook, review.Note) {
	t.Helper()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const stale = "vendor/example.org/a/b.go"
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/a v1.0.0\n# example.org/z v1.0.0\n")
	testrepo.Write(t, dir, navModified, "first\nremoved\n")
	testrepo.Write(t, dir, navDeleted, "base first\nbase last\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, navModified, "first\nadded\nworking last\ntrailing\n")
	testrepo.Write(t, dir, stale, "different patch\n")
	testrepo.Write(t, dir, "vendor/example.org/a/c.go", "no notes\n")
	if err := os.Remove(filepath.Join(dir, navDeleted)); err != nil {
		t.Fatal(err)
	}
	r, err := openFixture(t, dir, base, false)
	if err != nil {
		t.Fatal(err)
	}
	staleNote := review.Note{Path: stale, Patch: review.PatchID("previous patch"), Start: 1, End: 1}
	book := &review.Notebook{Dir: dir, Notes: []review.Note{staleNote}}
	for _, c := range r.Changes {
		var inputs []string
		switch c.Path {
		case navModified:
			inputs = []string{"old 2:removed text", "3-4 current range", "3:same start"}
		case navDeleted:
			inputs = []string{"2:deleted file"}
		default:
			continue
		}
		patch, err := r.Patch(t.Context(), c)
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
	b := newTestBrowser(r, book)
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

	b = newTestBrowser(r, &review.Notebook{Notes: []review.Note{staleNote}})
	key("right")
	key("right")
	key("G")
	jump("shiftUp", diffScreen, navModified, "+trailing")
	key("f")
	key("g")
	jump("shiftDown", sourceScreen, navModified, "first")
}

func TestNoteNavigationThroughUnchangedFile(t *testing.T) {
	dir := testrepo.New(t)
	const first, middle, last = "vendor/first", "vendor/middle", "vendor/third"
	for _, path := range []string{first, middle, last} {
		testrepo.Write(t, dir, path, "before\n")
	}
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	for _, path := range []string{first, last} {
		testrepo.Write(t, dir, path, "after\n")
	}
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t.Context(), r, r.Inventory, &review.Notebook{Dir: dir}, nil)
	for i, file := range b.files {
		view, err := r.File(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		switch file.Path {
		case first:
			err = b.openFile(i)
		case middle:
			err = b.notes.AddSource(file, view, "1: source note")
		case last:
			err = b.notes.Add(file, view.Patch, "old 1: removed line")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	b.key("shiftDown", 10)
	if b.file().Path != middle || b.view != sourceScreen {
		t.Fatal("expected to reach the note on the unchanged file")
	}
	b.key("shiftDown", 10)
	if b.file().Path != last || b.view != diffScreen || b.lines[b.pos[diffScreen].index].Text != "-before" {
		t.Fatal("navigation did not return to diff view and its base-side note")
	}
	b.key("f", 10)
	b.key("shiftUp", 10)
	b.key("shiftDown", 10)
	if b.file().Path != middle || b.view != sourceScreen || !strings.Contains(b.status, "No next note") {
		t.Fatal("visiting an unchanged file lost an explicitly selected Full file view")
	}
}

func TestEditNoteKeys(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/file.go", "one\na long second line to pan across\nthree\n")
	r, err := openFixture(t, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	b := newTestBrowser(r, &review.Notebook{Dir: dir})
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
		book, err := review.OpenNotebook(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range book.For(b.file(), b.detail.Patch) {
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
		{"add in full file", []string{"right", "right", "f", "a"}},
		{"edit in diff", []string{"right", "right", "shiftDown", "e"}},
		{"edit in full file", []string{"right", "right", "f", "G", "e"}},
		{"edit in list", []string{"n", "e"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, book, _ := noteReview(t)
			b := newTestBrowser(r, book)
			for _, k := range tc.keys {
				b.key(k, 12)
			}
			b.pasteNote("draft change")
			draft := b.input
			before, err := review.OpenNotebook(t.Context(), book.Dir)
			if err != nil {
				t.Fatal(err)
			}
			testrepo.Write(t, r.Dir, navModified, "updated during review\n")
			b.key("\r", 12)
			if !b.editing || b.input != draft || !strings.Contains(b.status, review.ErrChanged.Error()) {
				t.Fatalf("stale save: editing %v, draft %q, status %q", b.editing, b.input, b.status)
			}
			frame := strings.Join(noteFrame(t, b, 12, 120), "\n")
			if !strings.Contains(frame, "draft change") || !strings.Contains(frame, review.ErrChanged.Error()) {
				t.Fatalf("stale save should show the draft and error together: %q", frame)
			}
			after, err := review.OpenNotebook(t.Context(), book.Dir)
			if err != nil || !slices.Equal(before.Notes, after.Notes) {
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
		{"old 43–50: check", "old lines 43–50: check"},
		{"43 – 50: check", "lines 43 – 50: check"},
		{"old 38-39 → new 44-45: check", "old 38-39 → new 44-45: check"},
		{"old 38-39 -> new 44-45: check", "old 38-39 -> new 44-45: check"},
		{"old 38->new 44: check", "old 38->new 44: check"},
		{"43 see A → B", "line 43 see A → B"},
		{"old 43-50 see A -> B", "old lines 43-50 see A -> B"},
	} {
		b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go"}}}, &review.Notebook{})
		b.view, b.lines = diffScreen, []review.Row{{Text: "+selected code", New: 1}}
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
	b.startInput("1: aλz", review.Note{})
	b.inputPos = len("1: a")
	if b.key("\x04", 8) || b.input != "1: az" || !b.editing {
		t.Fatalf("Ctrl-D at λ: draft %q, editing %t", b.input, b.editing)
	}
	b.key("end", 8)
	if b.key("\x04", 8) || b.input != "1: az" {
		t.Fatal("Ctrl-D at end of draft should keep it open")
	}
	b.editing = false
	b.deleting = &review.Note{}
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
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/review.go", "one\ntwo\n")
	r, err := openFixture(t, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: dir}
	b := newTestBrowser(r, book)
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
	if !b.editing || b.input != draft || len(book.Notes) != 0 {
		t.Fatalf("before save: editing %t, draft %q, notes %v", b.editing, b.input, book.Notes)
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
	reopened, err := review.OpenNotebook(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.For(b.file(), b.detail.Patch); len(got) != 1 || got[0].String() != "1-2: one\n\ntwo!\nend?" {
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
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go"}}}, &review.Notebook{})
	b.view, b.lines = diffScreen, []review.Row{{Text: "+code", New: 1}}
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
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go"}}}, &review.Notebook{})
	b.view, b.source = sourceScreen, make([]string, 24)
	b.source[0] = "reviewed source"
	b.pos[sourceScreen] = cursor{index: 23, offset: 18}
	b.comments = []review.Note{{Path: b.file().Path, Start: 1, End: 24, Comment: "first"}}
	b.starts = review.IndexNoteStarts(b.comments)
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
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go"}}}, &review.Notebook{})
	b.view = diffScreen
	for i, code := range []string{"+one", "+two", "+three", "+four"} {
		b.lines = append(b.lines, review.Row{New: i + 1, Text: code})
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
			b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/x.go"}}}, &review.Notebook{})
			b.view, b.source = sourceScreen, []string{"one", "two", "three", "four"}
			b.lines = []review.Row{{New: 3, Text: "+three"}}
			b.comments = []review.Note{{Start: tc.line, End: tc.line, Comment: "saved first\nsaved middle\nsaved last"}}
			b.starts = review.IndexNoteStarts(b.comments)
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
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/x.go", "first code\nsecond code\nthird code\nfourth code\nlast code\n")
	r, err := openFixture(t, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range []screen{diffScreen, sourceScreen} {
		b := newTestBrowser(r, &review.Notebook{Dir: t.TempDir()})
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
	testrepo.Git(t, dir, "init", "-q")
	gap := strings.Repeat("unchanged\n", 10)
	testrepo.Write(t, dir, "vendor/a.go", gap+"previous line\n")
	testrepo.Write(t, dir, "vendor/z.go", "deleted line\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, "vendor/a.go", gap+"changed line\n")
	if err := os.Remove(filepath.Join(dir, "vendor/z.go")); err != nil {
		t.Fatal(err)
	}
	r, err := openFixture(t, dir, base, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		file             int
		key, place, code string
	}{
		{0, "g", "1", "unchanged"},
		{0, "G", "11", "changed line"},
		{1, "g", "old 1", "deleted line"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			b := newTestBrowser(r, &review.Notebook{Dir: t.TempDir()})
			if err := b.openFile(tc.file); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"f", tc.key, "a"} {
				b.key(k, 10)
			}
			if !b.editing || b.view != sourceScreen || b.input != tc.place+": " {
				t.Fatalf("full-file add: editing %v, view %v, draft %q", b.editing, b.view, b.input)
			}
			b.pasteNote("full-file note")
			wantAdjacentRows(t, noteFrame(t, b, 14, 80), "full-file note", tc.code)
			b.key("\r", 10)
			wantAdjacentRows(t, noteFrame(t, b, 10, 80), "Note "+tc.place+": full-file note", tc.code)
			if n := b.comments[0]; n.Source != b.detail.SourceID || n.Source == "" || n.Patch != "" {
				t.Fatalf("full-file note has wrong anchor: %+v", n)
			}
		})
	}
}

func TestNotesOutsideDiff(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const file = "vendor/example.org/a.go"
	const modeFile = "vendor/example.org/script"
	prefix := strings.Repeat("unchanged\n", 10)
	testrepo.Write(t, dir, file, prefix+"before\n")
	testrepo.Write(t, dir, modeFile, "first\nsecond\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, file, prefix+"after\n")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(dir, modeFile), 0755); err != nil {
			t.Fatal(err)
		}
	}
	r, err := openFixture(t, dir, base, false)
	if err != nil {
		t.Fatal(err)
	}
	b := newTestBrowser(r, &review.Notebook{Dir: dir})
	open := func(path string, notes ...string) {
		t.Helper()
		index := slices.IndexFunc(b.files, func(c review.Change) bool { return c.Path == path })
		if index < 0 {
			t.Fatalf("missing change for %s", path)
		}
		b.view = fileScreen
		if err := b.openFile(index); err != nil {
			t.Fatal(err)
		}
		for _, note := range notes {
			if err := b.notes.AddSource(b.file(), b.detail, note); err != nil {
				t.Fatal(err)
			}
		}
		b.refreshNotes(b.file())
	}
	frame := func() string { return strings.Join(noteFrame(t, b, 20, 100), "\n") }
	key := func(k string) { b.key(k, 12) }

	open(file, "1: before the hunk", "4-9: overlaps the hunk", "11: starts in the hunk")
	got := frame()
	if !strings.Contains(got, "Inline notes 1") || !strings.Contains(got, "o notes outside this diff (2)") ||
		!strings.Contains(got, "starts in the hunk") || strings.Contains(got, "overlaps the hunk") {
		t.Fatalf("diff frame:\n%s", got)
	}
	row := slices.IndexFunc(b.lines, func(row review.Row) bool { return row.New == 8 })
	if row < 0 {
		t.Fatal("expected a context row at line 8")
	}
	b.pos[diffScreen].index = row
	if b.noteGutter(b.lineNumbers(row)) == noteRule {
		t.Fatal("orphaned range gutter at the beginning of the hunk")
	}
	key("shiftUp")
	if !strings.Contains(b.status, "o for notes outside this diff") {
		t.Fatalf("missing direction to the outside notes: %q", b.status)
	}
	key("e")
	if b.editing || !strings.Contains(b.status, "No note on this line") {
		t.Fatalf("invisible note selected for editing: %q", b.status)
	}
	b.noteStatus = notesResolved // the outside chooser must include open notes too
	key("o")
	got = frame()
	if b.view != noteScreen || b.count() != 2 || !strings.Contains(got, "Outside this diff (2)") ||
		!strings.Contains(got, "before the hunk") || !strings.Contains(got, "overlaps the hunk") ||
		strings.Contains(got, "starts in the hunk") || !strings.Contains(got, "Enter open in Full file") {
		t.Fatalf("outside notes chooser:\n%s", got)
	}
	key("j")
	key("right")
	if b.view != sourceScreen || b.pos[sourceScreen].index != 3 || !strings.Contains(frame(), "4-9: overlaps the hunk") {
		t.Fatalf("chose outside note in view %d at row %d", b.view, b.pos[b.view].index)
	}
	key("e")
	if !b.editing || b.original == nil || b.original.Comment != "overlaps the hunk" {
		t.Fatal("jump did not retain the range for editing")
	}
	key("escape")

	if runtime.GOOS != "windows" {
		open(modeFile, "2: executable now")
		if got := frame(); !strings.Contains(got, "Inline notes 0") || !strings.Contains(got, "o notes outside this diff (1)") {
			t.Fatalf("mode-only diff:\n%s", got)
		}
		key("o")
		key("right")
		if b.view != sourceScreen || b.pos[sourceScreen].index != 1 || !strings.Contains(frame(), "executable now") {
			t.Fatal("mode-only change did not open the annotated source line")
		}
	}
}

func TestUnchangedFileNote(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const quick = "vendor/github.com/henvic/pgtools/sqltest/quick.go"
	testrepo.Write(t, dir, quick, "package sqltest\n\nfunc Quick() {}\n")
	testrepo.Write(t, dir, "vendor/other.go", "old\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, "vendor/other.go", "new\n")
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: t.TempDir()}
	var copied string
	b := newBrowser(t.Context(), r, r.Inventory, book, func(s string) error { copied = s; return nil })
	keys := func(keys ...string) {
		for _, k := range keys {
			b.key(k, 10)
		}
	}
	if b.allFiles || len(b.visible) != 1 {
		t.Fatalf("changed file list = %v", b.visible)
	}
	keys("A", "right", "right")
	if b.view != sourceScreen || b.file().Path != quick {
		t.Fatalf("opened %s in view %d", b.file().Path, b.view)
	}
	keys("G", "K", "K")
	if !strings.Contains(strings.Join(noteFrame(t, b, 10, 100), "\n"), "Visual · 1-3") {
		t.Fatal("selected source range missing from header")
	}
	keys("a")
	b.pasteNote("short file")
	keys("\r", "left", "left", "A", "n")
	if b.view != noteScreen || b.allFiles || len(b.shownNotes) != 1 {
		t.Fatalf("global notes in changed-file scope = %+v, status %q", b.shownNotes, b.status)
	}
	keys("c")
	if copied != " package sqltest\n \n func Quick() {}\n| Note 1-3: short file\n" {
		t.Fatalf("copied %q", copied)
	}
	keys("e", "\x15")
	b.pasteNote("2: updated")
	keys("\r", "right")
	if b.view != sourceScreen || b.file().Path != quick || b.pos[sourceScreen].index != 1 || b.comments[0].Comment != "updated" {
		t.Fatalf("reopened note at %s, view %d, notes %+v", b.file().Path, b.view, b.comments)
	}
	keys("x")
	if !book.Notes[0].Resolved {
		t.Fatal("resolving the unchanged-file note failed")
	}
	saved := book.Notes[0]
	keys("d", "y")
	if len(book.Notes) != 0 || len(b.comments) != 0 {
		t.Fatalf("deleted note remains: %+v", b.comments)
	}
	// Review the saved record with an updated version of the file.
	testrepo.Write(t, dir, quick, "package sqltest\n")
	updated, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	b = newBrowser(t.Context(), updated, updated.Inventory, &review.Notebook{Notes: []review.Note{saved}}, nil)
	keys("n", "o")
	if b.view != otherNotesScreen || !strings.Contains(strings.Join(noteFrame(t, b, 10, 100), "\n"), "Notes from earlier reviews (1) · Read-only") {
		t.Fatal("earlier source version was not identified in note history")
	}
	keys("right", "e")
	frame := strings.Join(noteFrame(t, b, 12, 100), "\n")
	if b.editing || !strings.Contains(frame, "Note from an earlier file version · Read-only") || !strings.Contains(frame, saved.Source) {
		t.Fatalf("historical source note detail = %s", frame)
	}
}

func TestEditNoteWithSharedStart(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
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
	if !strings.Contains(rows[0], "This file") || !strings.Contains(rows[1], review.VendorRelative(navModified)) {
		t.Fatalf("list draft lost its scope or file heading: %q", rows)
	}
	if strings.Contains(strings.Join(rows, "\n"), "current range") {
		t.Fatalf("list showed both the original note and its draft: %q", rows)
	}
	wantAdjacentRows(t, noteFrame(t, b, 6, 85), "third", "fourth", "fifth", "sixth")
	wantAdjacentRows(t, noteFrame(t, b, 14, 85), "removed text", "line 1: moved note", "second", "third", "fourth", "fifth", "sixth", "same start")
	b.key("\r", 12)
	if b.view != noteScreen || b.pos[noteScreen].index != 0 || book.Notes[b.selectedNote().Note].Comment != comment {
		t.Fatalf("saving the range lost the selected note: view %v, status %q", b.view, b.status)
	}
}

func TestEmptyFileNoteKeys(t *testing.T) {
	b := newTestBrowser(&review.Session{Changes: []review.Change{{Path: "vendor/empty"}}}, &review.Notebook{})
	b.comments = []review.Note{{Start: 1, End: 1}}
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
	testrepo.Git(t, dir, "init", "-q")
	const file = "vendor/f.go"
	gap := strings.Repeat("unchanged\n", 12)
	testrepo.Write(t, dir, file, "first\nold one\nold two\n"+gap+"old\n")
	testrepo.Git(t, dir, "add", file)
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, file, "first\nnew one\nnew two\n"+gap+"new\n")
	r, err := openFixture(t, dir, base, false)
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
		{"up into deletions", 4, []string{"altUp"}, "old 3 → new 2", "-old two"},
		{"old to new", 2, []string{"J", "J", "J"}, "old 2-3 → new 2-3", "-old one"},
		{"new to old", 5, []string{"K", "K", "K"}, "old 2-3 → new 2-3", "-old one"},
		{"shrink reverse and stop at hunk", 3, []string{"K", "J", "altDown", "J", "J", "J", "J", "J"}, "old 3-6", "-old two"},
		{"visual line movement", 4, []string{"v", "down", "j", "k"}, "2-3", "+new one"},
		{"escape clears range", 4, []string{"J", "escape"}, "3", "+new two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := &review.Notebook{Dir: t.TempDir()}
			b := newTestBrowser(r, book)
			if err := b.openFile(0); err != nil {
				t.Fatal(err)
			}
			b.pos[diffScreen].index = slices.IndexFunc(b.lines, func(row review.Row) bool {
				return strings.HasPrefix(row.Text, "@@ ")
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
			got := book.For(b.file(), b.detail.Patch)
			if len(got) != 1 || got[0].String() != tc.place+": JKvd" {
				t.Fatalf("saved notes = %v, want %s: JKvd (status %q)", got, tc.place, b.status)
			}
		})
	}
}

func TestMixedDiffNote(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const file = "vendor/mixed.go"
	var shared strings.Builder
	for i := 1; i < 38; i++ {
		fmt.Fprintf(&shared, "shared line %d\n", i)
	}
	testrepo.Write(t, dir, file, shared.String()+"before one\nbefore two\nend\n")
	testrepo.Git(t, dir, "add", file)
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, file, strings.Repeat("prologue\n", 6)+shared.String()+"after one\nafter two\nend\n")
	r, err := openFixture(t, dir, base, false)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: dir}
	b := newTestBrowser(r, book)
	var copied string
	b.copyText = func(s string) error { copied = s; return nil }
	keys := func(seq ...string) {
		for _, k := range seq {
			b.key(k, 16)
		}
	}
	keys("right", "right")
	first := slices.IndexFunc(b.lines, func(row review.Row) bool { return row.Old == 38 })
	if first < 0 {
		t.Fatal("missing old line 38")
	}
	b.pos[diffScreen].index = first
	keys("J", "J", "J", "a")
	const label = "old 38-39 → new 44-45"
	if got := b.input; got != label+": " {
		t.Fatalf("draft = %q", got)
	}
	b.pasteNote("replacement")
	keys("\r")
	if b.editing || len(book.Notes) != 1 || book.Notes[0].Location() != label {
		t.Fatalf("saving the mixed range: notes %v, status %q", book.Notes, b.status)
	}
	for i := range 4 {
		if got := b.noteGutter(b.lineNumbers(first + i)); got != noteRule {
			t.Errorf("missing gutter on selected row %d", i)
		}
		want := 0
		if i == 0 {
			want = 1
		}
		if got := len(b.notesAt(first + i)); got != want {
			t.Errorf("row %d starts %d annotations", i, got)
		}
	}
	keys("j", "j", "j", "c")
	const wantCopy = "-before one\n-before two\n+after one\n+after two\n| Note " + label + ": replacement\n"
	if copied != wantCopy {
		t.Fatalf("copy from end of mixed range = %q, want %q", copied, wantCopy)
	}
	keys("f")
	if b.view != sourceScreen || len(b.notesAt(43)) != 1 || len(b.notesAt(44)) != 0 ||
		b.noteGutter(0, 45) != noteRule {
		t.Fatal("full file did not project the working side of the mixed note")
	}
	keys("e")
	if !b.editing || b.inputView.index != 43 || b.input != label+": replacement" {
		t.Fatalf("full-file editor at %d with input %q", b.inputView.index+1, b.input)
	}
	b.pasteNote(" verified")
	keys("\r")
	if b.view != sourceScreen || b.pos[sourceScreen].index != 43 || book.Notes[0].Location() != label ||
		book.Notes[0].Source != "" || book.Notes[0].Comment != "replacement verified" {
		t.Fatalf("editing the projection changed the patch anchor: %+v", book.Notes[0])
	}
	keys("n", "right")
	if b.view != diffScreen || b.pos[diffScreen].index != first {
		t.Fatalf("jump from notes opened view %d at row %d", b.view, b.pos[b.view].index)
	}
}

func TestDeleteNoteKeys(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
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
		if b.view != diffScreen || b.lines[b.pos[diffScreen].index].Text != "-removed" || len(b.comments) != 3 {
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

	reopened, err := review.OpenNotebook(t.Context(), book.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Notes) != 0 {
		t.Fatalf("deleted notes reappeared on disk: %v", reopened.Notes)
	}
}

func TestDeleteFromScrolledNotes(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		if err := book.Add(b.file(), b.detail.Patch, fmt.Sprintf("1: comment %d", i)); err != nil {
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
	next := book.Notes[b.shownNotes[want.index+1].Note]
	b.key("d", 5)
	b.key("y", 5)
	if err := b.render(io.Discard, 8, 60); err != nil {
		t.Fatal(err)
	}
	if p := b.pos[noteScreen]; p.offset != want.offset || book.Notes[b.selectedNote().Note] != next {
		t.Fatalf("after deletion: offset %d, want %d; selected %v, want %v", p.offset, want.offset, book.Notes[b.selectedNote().Note], next)
	}
}

func TestGlobalNoteList(t *testing.T) {
	r, book, _ := noteReview(t)
	book.Notes = append(book.Notes, review.Note{Path: "vendor/outside.go", Comment: "outside the active review"})
	b := newTestBrowser(r, book)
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
		origin, pos, row, patch := b.view, b.pos, selected(), b.detail.Patch
		keys("n")
		listSize("All files", 4) // excludes a stale note and a path outside the review
		visible("Tab →", "Enter jump")
		if visit != nil {
			visit()
		}
		keys(exit)
		if b.view != origin || b.detail.Patch != patch || selected() != row {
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
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Add(c, patch, "2-3: starts earlier"); err != nil {
		t.Fatal(err)
	}
	b := newTestBrowser(r, book)
	check := func(want string, keys ...string) {
		t.Helper()
		for _, k := range keys {
			b.key(k, 12)
		}
		b.key("n", 12)
		if b.view != noteScreen || b.noteFile >= 0 || b.count() == 0 {
			t.Fatalf("expected the all-files notes list after %q", keys)
		}
		if got := book.Notes[b.selectedNote().Note].String(); got != want {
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
		if got := book.Notes[b.selectedNote().Note].String(); got != "3: same start" {
			t.Fatalf("%q selected %q after opening the note on line 3", key, got)
		}
	}
	check("3-4: current range", "n", "f", "j")
	check("old 2: deleted file", "n", "shiftDown")
	check("3-4: current range", "n", "shiftUp")
	check("2-3: starts earlier", "n", "g")
}

func TestInspectNotesFromOtherDiffs(t *testing.T) {
	r, book, prior := noteReview(t)
	prior.Comment = "First paragraph\nFollow up on the old check.\x1b"
	prior.Old, prior.Start, prior.End = true, 12, 14
	prior.Tool, prior.Model, prior.Edited, prior.Resolved = "claude", "opus", true, true
	book.Notes[0] = prior
	b := newTestBrowser(r, book)
	key := func(k string) { b.key(k, 8) }
	frame := func(width int) string { return strings.Join(noteFrame(t, b, 14, width), "\n") }
	checkFrame := func(words ...string) {
		t.Helper()
		view := frame(82)
		for _, word := range words {
			if !strings.Contains(view, word) {
				t.Fatalf("missing %q in %s", word, view)
			}
		}
	}
	key("n")
	checkFrame("Notes · All files (4)", "o other diffs (1)")
	key("j")
	current := b.selectedNote()
	key("o")
	if b.view != otherNotesScreen || b.count() != 1 {
		t.Fatalf("historical view %d, rows %d", b.view, b.count())
	}
	checkFrame("Notes from other diffs (1) · Read-only", "Other diff · example.org/a/b.go", "Enter inspect")
	checkReadOnly := func() {
		t.Helper()
		screen := b.view
		for _, k := range []string{"a", "e", "d", "y", "x", "c", "r", "\t"} {
			key(k)
			if b.view != screen || b.editing || b.deleting != nil || b.providers != nil || book.Notes[0] != prior {
				t.Fatalf("%q changed the historical view or note", k)
			}
		}
	}
	checkReadOnly()
	key("\r")
	checkFrame("Note from another diff · Read-only", "example.org/a/b.go", "Original base lines 12–14",
		"Resolved · claude · opus, edited", "First paragraph", "Follow up on the old check.⟦U+001B⟧")
	checkReadOnly()
	key("G")
	frame(18)
	frame(82)
	key("escape")
	checkFrame("Notes from other diffs (1)")
	key("escape")
	if b.view != noteScreen || b.selectedNote() != current {
		t.Fatalf("back from other diffs lost current note selection")
	}
	key("\t")
	key("o")
	if b.view != noteScreen || b.noteFile < 0 {
		t.Fatal("opened review-wide history from the file-specific list")
	}
}

func TestNoteListWithChangedFile(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
	b.key("n", 12)
	b.key("n", 12)
	testrepo.Write(t, r.Dir, navModified, "changed during review\n")
	b.key("n", 12)
	if b.view != noteScreen || b.count() != 1 || r.Changes[b.selectedNote().File].Path != navDeleted {
		t.Fatalf("notes after file change: view %v, notes %+v", b.view, b.shownNotes)
	}
	if !strings.Contains(b.status, "1 skipped") {
		t.Fatalf("missing changed-file notice: %q", b.status)
	}
}

func TestSharedLineChooserPreservesFilters(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	var other, onLine review.Note
	for _, n := range b.comments {
		if n.Old {
			other = n
		} else if n.Start == 3 {
			onLine = n
		}
	}
	if err := book.SetResolved(other, true); err != nil {
		t.Fatal(err)
	}
	b.key("n", 12)
	b.key("s", 12)
	b.key("s", 12)
	b.key("H", 12)
	b.key("n", 12)
	b.jumpToNote(onLine)
	b.key("x", 12)
	if b.view != noteScreen || b.count() != 2 || !strings.Contains(b.noteListTitle(80), "This line") {
		t.Fatalf("shared-line chooser: %s", b.noteListTitle(80))
	}
	for _, item := range b.shownNotes {
		if n := book.Notes[item.Note]; n.Old || !n.Covers(0, 3) || n.Resolved {
			t.Fatalf("unrelated note in shared-line chooser: %+v", n)
		}
	}
	b.key("x", 12)
	if !book.Notes[b.selectedNote().Note].Resolved {
		t.Fatal("selected note was not resolved")
	}
	b.key("\t", 12)
	if b.noteFile != -1 || b.count() != 2 || b.noteStatus != notesResolved || !b.noteHumanOnly {
		t.Fatalf("file-list filters after leaving chooser: %s", b.noteListTitle(80))
	}
	for _, item := range b.shownNotes {
		if !book.Notes[item.Note].Resolved {
			t.Fatal("open note shown under the saved Resolved filter")
		}
	}
}

func TestJumpPastChangedFile(t *testing.T) {
	r, book, stale := noteReview(t)
	b := newTestBrowser(r, book)
	testrepo.Write(t, r.Dir, stale.Path, "changed after opening\n")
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
	b := newTestBrowser(r, book)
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
		n := book.Notes[b.selectedNote().Note]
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
	r := &review.Session{Changes: []review.Change{
		{Path: "vendor/example.org/first/parser/types.go"},
		{Path: "vendor/example.org/second/parser/types.go"},
		{Path: "vendor/github.com/felixge/fgprof/fgprof.go"},
	}}
	b := newTestBrowser(r, nil)
	b.view, b.listOrigin, b.noteFile = noteScreen, fileScreen, -1
	for i, want := range []string{"first/parser/types.go", "second/parser/types.go", "fgprof.go"} {
		b.pos[fileScreen].index = i
		if title := b.noteListTitle(80); !strings.HasSuffix(title, "Tab → Only "+want) {
			t.Errorf("filter target for %s: %q", r.Changes[i].Path, title)
		}
	}
	if title := b.noteListTitle(45); !strings.HasSuffix(title, "fgprof.go") || strings.Contains(title, "…") {
		t.Errorf("narrow filter title: %q", title)
	}
}

func TestCopyNotes(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const file = "vendor/a.go"
	const tail = "end\ncontext two\ncontext three\noutside hunk\n"
	testrepo.Write(t, dir, file, "shared\n\tbase first\n\tbase middle\n\tbase last\n\tbase free\n"+tail)
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, file, "shared\n\twork free\n\twork first\n\twork middle\n\twork last\n"+tail)
	testrepo.Write(t, dir, "vendor/b.go", "other\nfile\n")
	r, err := openFixture(t, dir, base, false)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: dir}
	for _, c := range r.Changes {
		patch, err := r.Patch(t.Context(), c)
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
	book.Notes[1].Comment = "after\n\n\tsecond paragraph"
	b := newTestBrowser(r, book)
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

func TestTUIResolveAndFilterNotes(t *testing.T) {
	r, book, _ := noteReview(t)
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	aiNote, err := review.ParseNote(c, patch, "1: Check caller input.")
	if err != nil {
		t.Fatal(err)
	}
	aiNote.Tool = "codex"
	if added, err := book.AddToolNotes(c, patch, []review.Note{aiNote}); err != nil || added != 1 {
		t.Fatalf("add AI note: %d, %v", added, err)
	}
	b := newTestBrowser(r, book)
	b.key("n", 10)
	total := len(b.shownNotes)
	if total < 2 {
		t.Fatalf("expected at least 2 notes, got %d", total)
	}
	// Resolve the selected note via x.
	b.key("x", 10)
	if b.status != "Note resolved" || !book.Notes[b.selectedNote().Note].Resolved {
		t.Fatalf("resolve on noteScreen: status=%q note=%+v", b.status, book.Notes[b.selectedNote().Note])
	}
	// Cycle status filter: All (0) -> Open (1) -> Resolved (2) -> All (0).
	b.key("s", 10)
	if len(b.shownNotes) != total-1 {
		t.Fatalf("open filter showed %d notes, want %d", len(b.shownNotes), total-1)
	}
	b.key("s", 10)
	if len(b.shownNotes) != 1 || !book.Notes[b.selectedNote().Note].Resolved {
		t.Fatalf("resolved filter showed %d notes", len(b.shownNotes))
	}
	// Reopen directly while viewing Resolved filter.
	b.key("x", 10)
	if b.status != "Note reopened" || len(b.shownNotes) != 0 {
		t.Fatalf("reopen under resolved filter: status=%q shown=%d", b.status, len(b.shownNotes))
	}
	b.key("s", 10) // back to All
	if len(b.shownNotes) != total {
		t.Fatalf("all filter showed %d notes, want %d", len(b.shownNotes), total)
	}
	// Toggle Human-only filter (excludes the codex AI note).
	b.key("H", 10)
	if len(b.shownNotes) != total-1 {
		t.Fatalf("human-only filter showed %d notes, want %d", len(b.shownNotes), total-1)
	}
	for _, item := range b.shownNotes {
		if book.Notes[item.Note].Tool != "" {
			t.Fatalf("tool note %+v shown under human-only filter", book.Notes[item.Note])
		}
	}
	b.key("H", 10) // back to all authors
	if len(b.shownNotes) != total {
		t.Fatalf("unfiltered showed %d notes, want %d", len(b.shownNotes), total)
	}
	// Resolve directly from diffScreen on a single-note line.
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	b.jumpToNote(book.Notes[len(book.Notes)-1]) // AI note on line 1
	b.key("x", 10)
	if b.status != "Note resolved" {
		t.Fatalf("resolve on diffScreen: status=%q", b.status)
	}
}

func TestTUIWarnsAboutSkippedNotes(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"conflict.json", "range.json"} {
		testrepo.Write(t, dir, review.NotesDir+"/"+name, "invalid")
	}
	reopened, err := review.OpenNotebook(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	browser := newTestBrowser(&review.Session{}, reopened)
	for _, key := range []string{"", "n"} {
		if key != "" {
			browser.key(key, 10)
		}
		if !strings.Contains(browser.status, "conflict.json") || !strings.Contains(browser.status, "1 more") {
			t.Fatalf("missing warning on screen %d: %q", browser.view, browser.status)
		}
	}
}
