package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiffLineNumbers(t *testing.T) {
	const patch = "--- a/f\n+++ b/f\n@@ -1,2 +1,2 @@\n before\n-old\n+new\n\\ No newline at end of file\n@@ -10,0 +11 @@\n+last\n"
	rows := diffRows(patch)
	var got [][2]int
	for _, row := range rows {
		got = append(got, [2]int{row.old, row.new})
	}
	want := [][2]int{{}, {}, {}, {1, 1}, {2, 0}, {0, 2}, {}, {}, {0, 11}}
	if !slices.Equal(got, want) {
		t.Fatalf("line numbers = %v, want %v", got, want)
	}

	// Line two appears on both sides of this hunk. Reopening a note must
	// select the exact side its author annotated.
	b := &browser{view: noteScreen, lines: rows}
	b.jumpToNote(note{Start: 2, End: 2, Old: true})
	if b.view != diffScreen || b.lines[b.pos[diffScreen].index].text != "-old" {
		t.Fatal("old note did not jump to the removed line")
	}
	b.jumpToNote(note{Start: 2, End: 2})
	if b.lines[b.pos[diffScreen].index].text != "+new" {
		t.Fatal("new note did not jump to the added line")
	}
}

func TestToggleFullFile(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const path = "vendor/changed.go"
	const removed = "vendor/deleted.go"
	var lines []string
	for i := 1; i <= 40; i++ {
		lines = append(lines, fmt.Sprintf("line %02d", i))
	}
	fixtureFile(t, dir, path, strings.Join(lines, "\n"))
	fixtureFile(t, dir, removed, "from base\nlast line")
	fixtureGit(t, dir, "add", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	lines[5], lines[32] = "first edit", "second edit"
	fixtureFile(t, dir, path, strings.Join(lines, "\n"))
	if err := os.Remove(filepath.Join(dir, removed)); err != nil {
		t.Fatal(err)
	}
	r, err := loadReview(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(r, &notebook{})
	key := func(k string) { b.key(k, 12) }
	selected := func() string {
		_, text, _ := b.row(b.pos[b.view].index)
		return text
	}
	want := func(text string) {
		t.Helper()
		if got := selected(); got != text {
			t.Fatalf("selected %q, want %q", got, text)
		}
	}
	seek := func(target string) {
		t.Helper()
		for range b.count() {
			if selected() == target {
				return
			}
			key("j")
		}
		t.Fatalf("%q missing from view", target)
	}
	key("right")
	key("right")
	seek("-line 06")
	key("f")
	if b.count() != len(lines) {
		t.Fatalf("full view has %d rows, want %d", b.count(), len(lines))
	}
	key("f")
	want("-line 06")
	seek("+second edit")
	key("f")
	want("second edit")
	if err := b.render(io.Discard, 12, 80); err != nil {
		t.Fatal(err)
	}
	if p := b.pos[sourceScreen]; p.index-p.offset != 4 {
		t.Fatalf("full-file toggle put the selected line at row %d of 9", p.index-p.offset+1)
	}
	key("g")
	want("line 01")
	seek("line 25") // outside both diff hunks, closer to the second
	key("f")
	want(" line 30")

	key("]")
	seek("-last line")
	key("f")
	want("last line")
	key("g")
	want("from base")
	key("f")
	want("-from base")

	key("f")
	key("G")
	key("]")
	want("last line")
	key("[")
	want("line 01")
	key("j")
	key("[")
	want("line 02")
	key("]")
	want("from base")
}

func TestNavigatePastStaleFiles(t *testing.T) {
	r, book, stale := noteReview(t)
	b := newBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, r.dir, stale.Path, "changed during review\n")
	b.key("]", 12)
	if b.file().Path != "vendor/example.org/a/c.go" || !strings.Contains(b.status, "1 skipped") {
		t.Fatalf("next file %q, status %q", b.file().Path, b.status)
	}
	b.key("f", 12)
	b.key("[", 12)
	if b.view != sourceScreen || b.file().Path != navModified || !strings.Contains(b.status, "1 skipped") {
		t.Fatalf("previous file %q, view %v, status %q", b.file().Path, b.view, b.status)
	}
}

func TestCrossModuleFileList(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newBrowser(r, book)
	b.key("right", 1)
	b.key("G", 1)
	if err := b.render(io.Discard, 4, 3); err != nil {
		t.Fatal(err)
	}
	b.key(">", 1)
	if p := b.pos[fileScreen]; p.offset == 0 || p.shift == 0 {
		t.Fatalf("expected a scrolled file list, got %+v", p)
	}
	for _, k := range []string{"right", "]", "left"} {
		b.key(k, 1)
	}
	if b.view != fileScreen || b.file().Path != navDeleted || b.pos[fileScreen] != (cursor{}) {
		t.Fatalf("new module's file list: view %v, file %s, cursor %+v", b.view, b.file().Path, b.pos[fileScreen])
	}
}

func TestModuleTable(t *testing.T) {
	modules := []struct {
		name, old, current, version string
		files                       int
	}{
		{"example.org/界", "v1", "v2", "v1 → v2", 12},
		{"example.org/new", "", "v2", "added v2", 1},
		{"example.org/old", "v1", "", "removed v1", 1},
		{"example.org/\u202epath", "v3\t", "v3\t", "v3⟦U+0009⟧", 2},
		{"vendor", "", "", "", 1},
	}
	r := &review{}
	for _, m := range modules {
		for range m.files {
			r.Files = append(r.Files, change{Module: m.name, OldVersion: m.old, NewVersion: m.current})
		}
	}
	b := newBrowser(r, nil)
	rows := noteFrame(t, b, len(modules)+3, 80)
	nameCol, versionCol := strings.Index(rows[1], "Module"), strings.Index(rows[1], "Version")
	filesEnd := strings.Index(rows[1], "Files") + len("Files")
	if filesEnd < len("Files") || nameCol <= filesEnd || versionCol <= nameCol {
		t.Fatalf("unexpected module table heading: %q", rows[1])
	}
	for i, m := range modules {
		row := rows[2+i]
		left, right, found := strings.Cut(row, safeText(m.name))
		count := fmt.Sprint(m.files)
		if !found || strings.TrimSpace(left) != count || textCells(left) != nameCol ||
			textCells(strings.TrimRight(left, " ")) != filesEnd || strings.TrimSpace(right) != m.version {
			t.Errorf("misaligned or missing module data: %q", row)
		}
		if m.version != "" {
			before, _, _ := strings.Cut(row, m.version)
			if textCells(before) != versionCol {
				t.Errorf("version of %s does not align with heading: %q", m.name, row)
			}
		}
	}
}

func TestModuleTablePanning(t *testing.T) {
	const name = "example.org/instrumentation/inner/package/driver"
	const current = "v1.9.0 => example.org/fork v0.0.0-20261123101010-1234ab5678cd"
	b := newBrowser(&review{Files: []change{{Module: name, OldVersion: "v1.0.0", NewVersion: current}}}, nil)
	for _, width := range []int{28, 52} {
		first := noteFrame(t, b, 4, width)[2]
		var pages []string
		for range len(name) + len(current) + 16 {
			row := noteFrame(t, b, 4, width)[2]
			if !strings.HasPrefix(strings.TrimLeft(row, " "), "1  ") {
				t.Fatalf("file count moved off screen at width %d: %q", width, row)
			}
			pages = append(pages, row)
			before := b.pos[moduleScreen].shift
			b.key(">", 1)
			if b.pos[moduleScreen].shift == before {
				break
			}
		}
		visible := strings.Join(pages, "\n")
		for _, text := range []string{"inner", "driver", "=>", "fork", "5678cd"} {
			if !strings.Contains(visible, text) {
				t.Errorf("width %d: could not read %q by panning: %q", width, text, pages)
			}
		}
		for range pages {
			b.key("<", 1)
		}
		if got := noteFrame(t, b, 4, width)[2]; got != first {
			t.Fatalf("panning back did not restore the first page: %q", got)
		}
	}
	for width := 1; width <= 12; width++ {
		noteFrame(t, b, 4, width)
	}
}

func TestNoteJumpViewport(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	var source strings.Builder
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&source, "code %03d\n", i)
	}
	fixtureFile(t, dir, "vendor/file.go", source.String())
	r, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	file := r.Files[0]
	patch, err := r.Patch(file)
	if err != nil {
		t.Fatal(err)
	}
	starts := []int{1, 45, 91, 150}
	for i := 101; i <= 120; i++ {
		starts = append(starts, i)
	}
	book := &notebook{}
	for _, line := range starts {
		n := note{Path: file.Path, Patch: patchID(patch), Start: line, End: line, Comment: fmt.Sprintf("review %03d", line)}
		if line == 45 {
			n.Comment += "\nThis comment wraps onto another terminal row at this width."
		}
		book.notes = append(book.notes, n)
	}
	const height, width = 14, 42
	for _, start := range []string{"diff", "full file", "notes list"} {
		t.Run(start, func(t *testing.T) {
			b := newBrowser(r, book)
			screen := func(key string) []string {
				t.Helper()
				b.key(key, height-3)
				var frame strings.Builder
				if err := b.render(&frame, height, width); err != nil {
					t.Fatal(err)
				}
				rows := strings.Split(frame.String(), "\r\n")
				return rows[2 : len(rows)-1]
			}
			position := func(rows []string, text string) int {
				t.Helper()
				i := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, text) })
				if i < 0 {
					t.Fatalf("missing %q in %q", text, rows)
				}
				return i
			}
			center := func(rows []string, text string) int {
				t.Helper()
				i := position(rows, text)
				if middle := len(rows) / 2; i < middle-1 || i > middle+1 {
					t.Fatalf("%q at body row %d, want near %d: %q", text, i, middle, rows)
				}
				return i
			}

			if start == "notes list" {
				screen("n")
				for range 10 {
					screen("j")
				}
				center(screen("shiftDown"), "review 109")
				center(screen("shiftUp"), "review 108")
				center(screen("\r"), "code 108")
				return
			}
			screen("right")
			screen("right")
			if start == "full file" {
				screen("f")
			} else {
				screen("shiftDown") // first note, after the diff headers
			}
			at := center(screen("shiftDown"), "code 045")
			if next := position(screen("j"), "code 045"); next != at {
				t.Errorf("moving down one line scrolled the note from row %d to %d", at, next)
			}
			center(screen("shiftDown"), "code 091")
			center(screen("shiftUp"), "code 045")
			first := screen("shiftUp")
			position(first, "code 001")
			position(first, "code 004")
			if !slices.Equal(first, screen("shiftUp")) {
				t.Fatal("moving past the first note changed the viewport")
			}
			screen("G")
			screen("k")
			last := screen("shiftDown")
			if i := position(last, "code 150"); i != len(last)-1 {
				t.Errorf("last file line at body row %d of %d", i, len(last))
			}
			if !slices.Equal(last, screen("shiftDown")) {
				t.Fatal("moving past the last note changed the viewport")
			}
		})
	}
}
