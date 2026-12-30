package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func newTestNotebook(t *testing.T, project string) *Notebook {
	t.Helper()
	if project == "" {
		project = t.TempDir()
	}
	return &Notebook{UserDir: t.TempDir(), Repo: project, Project: project}
}

func openTestNotebook(t *testing.T, book *Notebook) *Notebook {
	t.Helper()
	reopened, err := OpenNotebook(t.Context(), book.UserDir, book.Repo, book.Project)
	if err != nil {
		t.Fatal(err)
	}
	return reopened
}

func writeTestNote(t *testing.T, book *Notebook, filename, content string) {
	t.Helper()
	dir := NotesPath(book.UserDir, book.Project)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func editorNote(c Change, v View, location, comment string) (Note, error) {
	input, err := ParseNoteInput(c, location, comment)
	if err != nil {
		return Note{}, err
	}
	return input.Note(c, v)
}

func TestNoteLocations(t *testing.T) {
	t.Parallel()
	c := Change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	v := View{Patch: testrepo.Patch}
	for _, tc := range []struct{ location, comment, want string }{
		{"14", "15 retries is too high", "14: 15 retries is too high"},
		{"14", "8080 is hardcoded", "14: 8080 is hardcoded"},
		{" 14 ", " check why: it matters ", "14: check why: it matters"},
		{"new 14-18", "examine this", "14-18: examine this"},
		{"14-18", "first paragraph\n\nsecond paragraph", "14-18: first paragraph\n\nsecond paragraph"},
		{"14-18", ": old 4 → new 14", "14-18: : old 4 → new 14"},
		{"old 4", "5 seconds", "old 4: 5 seconds"},
		{"60", "second hunk", "60: second hunk"},
	} {
		n, err := editorNote(c, v, tc.location, tc.comment)
		if err != nil || n.String() != tc.want {
			t.Errorf("input %+v: got %q, %v; want %q", tc, n.String(), err, tc.want)
		}
	}
	for _, location := range []string{
		"0", "18-14", "14-19", "14-60", "9999999999999999999999",
		"4", "old 14", "14: comment", "14 comment", "14\n",
	} {
		if _, err := editorNote(c, v, location, "test"); err == nil {
			t.Errorf("accepted %q", location)
		}
	}
	c.Status = "D"
	v = View{Patch: "@@ -1 +0,0 @@\n-deleted\n"}
	n, err := editorNote(c, v, "1", "gone")
	if err != nil || !n.Old {
		t.Errorf("deleted line: got %+v, %v", n, err)
	}
	if _, err := editorNote(c, v, "new 1", "gone"); err == nil {
		t.Fatal("accepted a working line on a deleted file")
	}
}

// Two replacements in one hunk, separated by a shared context line.
const mixedPatch = "@@ -37,5 +43,5 @@\n before\n-one\n-two\n+three\n+four\n between\n-five\n+six\n@@ -77 +83 @@\n after\n"

func TestDiffRange(t *testing.T) {
	t.Parallel()
	rows := Rows(mixedPatch)
	for _, tc := range []struct {
		first, last       int
		firstOld, lastOld bool
		want              string
	}{
		{2, 5, true, false, "old 38-39 → new 44-45"},
		{4, 7, false, true, "new 44-46 → old 40-41"},
		{2, 6, true, false, "old 38-40 → new 44-46"},
		{1, 5, true, false, "old 37-39 → new 43-45"},
		{1, 6, true, false, "old 37-40 → new 43-46"},
		{1, 6, false, false, "43-46"},
		{2, 7, true, true, "old 38-41"},
		{6, 6, true, false, "46"},
		{2, 10, true, false, ""},
		{2, 10, true, true, ""},
		{0, 5, true, false, ""},
		{2, 4, false, true, ""},
		{-1, 5, true, false, ""},
		{2, len(rows), true, false, ""},
	} {
		got, ok := DiffRange(rows, tc.first, tc.last, tc.firstOld, tc.lastOld)
		back, backOK := DiffRange(rows, tc.last, tc.first, tc.lastOld, tc.firstOld)
		if ok != (tc.want != "") || backOK != ok || back != got || ok && got.Location() != tc.want {
			t.Errorf("%+v: forward %q %v, reverse %q %v", tc, got.Location(), ok, back.Location(), backOK)
		}
		if !ok {
			continue
		}
		n, err := editorNote(Change{}, View{Patch: mixedPatch}, got.Location(), "comment")
		if err != nil || n.Location() != got.Location() {
			t.Errorf("parse %q: %q, %v", got.Location(), n.Location(), err)
		}
	}
}

func TestMixedNote(t *testing.T) {
	t.Parallel()
	c := Change{Path: "vendor/file.txt", Status: "M"}
	book := newTestNotebook(t, "")
	input, err := ParseNoteInput(c, "old 38 – 39 -> new 44 - 45", "explain: why\nnow")
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Add(c, View{Patch: mixedPatch}, input); err != nil {
		t.Fatal(err)
	}
	n := book.Notes[0]
	if n.String() != "old 38-39 → new 44-45: explain: why\nnow" || n.Patch != PatchID(mixedPatch) || n.Source != "" {
		t.Fatalf("saved note = %+v", n)
	}
	for i, row := range Rows(mixedPatch) {
		if got, want := n.Covers(row.Old, row.New), i >= 2 && i <= 5; got != want {
			t.Errorf("row %d covered = %v, want %v", i, got, want)
		}
	}
	if err := book.SetResolved(n, true); err != nil {
		t.Fatal(err)
	}
	input.OtherEnd, input.Comment = 44, "shortened"
	if err := book.Edit(book.Notes[0], c, View{Patch: mixedPatch}, input); err != nil {
		t.Fatal(err)
	}
	edited := book.Notes[0]
	if !edited.Resolved || edited.Filename() != n.Filename() || edited.OtherEnd != 44 {
		t.Fatalf("edited note = %+v", edited)
	}
	reopened, err := OpenNotebook(t.Context(), book.UserDir, book.Repo, book.Project)
	if err != nil || !slices.Equal(reopened.For(c, mixedPatch), []Note{edited}) || len(reopened.For(c, mixedPatch+" another change\n")) != 0 {
		t.Fatalf("reopened notebook = %+v, %v", reopened, err)
	}
	if err := reopened.SetResolved(edited, false); err != nil {
		t.Fatal(err)
	}
	v := sourceView([]byte(strings.Repeat("line\n", 50)))
	if err := book.Add(c, v, NoteInput{
		Start: 44, End: 44, OtherStart: 39, OtherEnd: 39, Comment: "mixed", FullFile: true,
	}); err == nil {
		t.Fatal("accepted a mixed full-file note")
	}
	n.Tool = "tool"
	if _, err := book.AddToolNotes(c, mixedPatch, []Note{n}); err == nil {
		t.Fatal("accepted a mixed tool-generated finding")
	}
}

func TestInvalidMixedNoteRanges(t *testing.T) {
	t.Parallel()
	for _, input := range []string{
		"old 38 → new 45",       // omits the intervening old 39 and new 44
		"old 38-39 → new 44-46", // also covers old 40
		"new 44-45 → old 38-39", // wrong display order
		"old 38-41 → new 44-83", // crosses the hunk boundary
		"old 38 → old 39", "38 → new 44", "old 38 → 44", "old 38 → new 45-44",
		"old 38 → new 0", "old 38 → new", "old 38 →", "old 38 -> garbage",
		"old 38-39 → new 44-45\nextra", "old 38 → new 44: note",
	} {
		if n, err := editorNote(Change{}, View{Patch: mixedPatch}, input, "a comment"); err == nil {
			t.Errorf("accepted %q as %+v", input, n)
		}
	}
	// A user's comment can itself start with an arrow.
	n, err := editorNote(Change{}, View{Patch: mixedPatch}, "old 38", "→ see new 45")
	if err != nil || n.Comment != "→ see new 45" || n.OtherStart != 0 {
		t.Fatalf("arrow comment = %+v, %v", n, err)
	}
}

func TestInvalidSavedMixedNote(t *testing.T) {
	t.Parallel()
	book := newTestNotebook(t, "")
	for i, span := range [][2]int{{0, 3}, {3, 0}, {-2, -1}, {3, 2}, {2, 3}} {
		n := Note{Path: "vendor/file.txt", Start: 1, End: 2, Comment: "comment", OtherStart: span[0], OtherEnd: span[1]}
		if i == 4 {
			n.Source = PatchID("source") // A complete file has only one side.
		} else {
			n.Patch = PatchID(mixedPatch)
		}
		b, err := json.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		writeTestNote(t, book, fmt.Sprintf("invalid%d.json", i), string(b))
	}
	reopened, err := OpenNotebook(t.Context(), book.UserDir, book.Repo, book.Project)
	if err != nil || len(reopened.Notes) != 0 || len(reopened.Skipped) != 5 {
		t.Fatalf("read invalid ranges: %+v, %v", reopened, err)
	}
}

func TestNotesSurviveSeparateSessions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	userDir := filepath.Join(t.TempDir(), "config")
	open := func() *Notebook {
		t.Helper()
		b, err := OpenNotebook(t.Context(), userDir, dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first, second := open(), open()
	if _, err := os.Stat(userDir); !os.IsNotExist(err) {
		t.Fatal("opening a notebook should leave an empty store untouched")
	}
	c := Change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	for b, input := range map[*Notebook]NoteInput{
		first:  {Start: 14, End: 14, Comment: "one"},
		second: {Start: 15, End: 15, Comment: "two"},
	} {
		if err := b.Add(c, View{Patch: testrepo.Patch}, input); err != nil {
			t.Fatal(err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("saving notes modified the reviewed checkout: %v, %v", entries, err)
	}
	b := open()
	got := b.For(c, testrepo.Patch)
	if len(got) != 2 || got[0].Comment != "one" || got[1].Comment != "two" {
		t.Fatalf("reopened notes = %+v", got)
	}
	if len(b.For(c, testrepo.Patch+"+something\n")) != 0 || len(b.For(Change{Path: "elsewhere"}, testrepo.Patch)) != 0 {
		t.Fatal("notes appeared on a different change")
	}
}

func TestNotesFromOtherDiffs(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	const name = "vendor/example.org/dep/file.txt"
	base := "first\n" + strings.Repeat("middle\n", 12) + "last\n"
	testrepo.Write(t, dir, name, base)
	tree := testrepo.Tree(t, dir)
	open := func() *Session {
		t.Helper()
		r, err := loadReviewFiles(t.Context(), dir, tree, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	first := strings.Replace(base, "first", "changed first", 1)
	testrepo.Write(t, dir, name, first)
	r := open()
	book := newTestNotebook(t, dir)
	c := r.Changes[0]
	patch, err := r.Patch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Add(c, View{Patch: patch}, NoteInput{
		Old: true, Start: 1, End: 1, OtherStart: 1, OtherEnd: 1, Comment: "Check this replacement.",
	}); err != nil {
		t.Fatal(err)
	}
	original := book.Notes[0]
	check := func(r *Session, current, other, changed int) {
		t.Helper()
		list, err := book.List(t.Context(), r, r.Inventory, "")
		if err != nil || len(list.Current) != current || len(list.OtherDiffs) != other || list.ChangedFiles != changed {
			t.Fatalf("list = %+v, %v; want %d current, %d from other diffs, %d changed files", list, err, current, other, changed)
		}
		if other == 1 && list.OtherDiffs[0] != original || current == 1 && book.Notes[list.Current[0].Note] != original {
			t.Fatalf("inspecting notes changed the original record: %+v", list)
		}
		if n, err := book.Count(t.Context(), r, r.Inventory); n != current || err != nil {
			t.Fatalf("count = %d, %v; want %d", n, err, current)
		}
	}
	check(r, 1, 0, 0)
	testrepo.Write(t, dir, name, strings.Replace(first, "last", "changed last", 1))
	check(r, 0, 0, 1) // File changed since the session opened.
	check(open(), 0, 1, 0)
	testrepo.Write(t, dir, name, first)
	check(open(), 1, 0, 0)
	reopened := openTestNotebook(t, book)
	if !slices.Equal(reopened.Notes, []Note{original}) {
		t.Fatalf("persisted notes = %+v", reopened)
	}
}

func TestOtherDiffsInEmptyComparison(t *testing.T) {
	t.Parallel()
	const dep = "example.org/dep"
	r := &Session{Inventory: []Change{
		{Module: dep, Path: "vendor/example.org/dep/z.go", Status: "="},
		{Module: dep + "/nested", Path: "vendor/example.org/dep/nested/a.go", Status: "="},
	}}
	intact := Note{Path: r.Inventory[0].Path, Start: 2, End: 3, Resolved: true}
	nested := Note{Path: r.Inventory[1].Path, Start: 1, End: 1}
	absent := Note{Path: "vendor/example.org/dep/gone.go", Start: 9, End: 9}
	book := &Notebook{Notes: []Note{intact, nested, absent}}
	for _, tc := range []struct {
		module string
		want   []Note
	}{
		{"", []Note{absent, nested, intact}},
		{dep, []Note{intact}},
		{dep + "/nested", []Note{nested}},
		{"unknown", nil},
	} {
		list, err := book.List(t.Context(), r, r.Changes, tc.module)
		if err != nil || len(list.Current) != 0 || !slices.Equal(list.OtherDiffs, tc.want) {
			t.Errorf("module %q: notes = %+v, %v; want history %+v", tc.module, list, err, tc.want)
		}
	}
}

func TestSourceNotesAcrossComparisons(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	const name = "vendor/example.org/dep/quick.go"
	base := "first\n" + strings.Repeat("middle\n", 25) + "last"
	work := "replacement\n" + strings.TrimPrefix(base, "first\n")
	testrepo.Write(t, dir, name, base)
	tree := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, name, work)
	open := func(base string) *Session {
		t.Helper()
		r, err := loadReviewFiles(t.Context(), dir, base, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	r := open(tree)
	c := r.Changes[0]
	v, err := r.CachedFile(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	book := newTestNotebook(t, dir)
	if err := book.Add(c, v, NoteInput{Start: 1, End: 1, Comment: "Changed first line"}); err != nil {
		t.Fatal(err)
	}
	if err := book.Add(c, v, NoteInput{Start: 27, End: 27, Comment: "Outside the hunk"}); err == nil {
		t.Fatal("patch accepted a line outside its hunk")
	}
	if err := book.Add(c, v, NoteInput{Start: 25, End: 27, Comment: "Outside the hunk", FullFile: true}); err != nil {
		t.Fatal(err)
	}
	patch, source := book.Notes[0], book.Notes[1]
	for _, n := range book.Notes {
		if n.CreatedAt.IsZero() || n.CreatedAt.Location() != time.UTC {
			t.Errorf("creation time for %q = %v, want a UTC timestamp", n, n.CreatedAt)
		}
	}
	if source.Source != PatchID(work) || source.Patch != "" || patch.Source != "" || !slices.Equal(book.MatchingView(c, v), []Note{patch, source}) {
		t.Fatalf("notes on changed file = %+v", book.Notes)
	}
	if len(book.Matching(c.Path, "")) != 0 || !slices.Equal(book.For(c, v.Patch), []Note{patch}) {
		t.Fatal("patch-only lookup returned a source note")
	}
	// With the same working bytes as the new base, only the source note stays current.
	r = open(testrepo.Tree(t, dir))
	c = r.Inventory[0]
	v, err = r.CachedFile(t.Context(), c)
	if err != nil || c.Status != "=" || !slices.Equal(book.MatchingView(c, v), []Note{source}) {
		t.Fatalf("unchanged file: %v, %v, notes %+v", c, err, book.MatchingView(c, v))
	}
	check := func(r *Session, current, other, changed int) {
		t.Helper()
		list, err := book.List(t.Context(), r, r.Inventory, "")
		if err != nil || len(list.Current) != current || len(list.OtherDiffs) != other || list.ChangedFiles != changed {
			t.Fatalf("list = %+v, %v; want %d current, %d historical, %d changed", list, err, current, other, changed)
		}
		if n, err := book.Count(t.Context(), r, r.Inventory); n != current || err != nil {
			t.Fatalf("count = %d, %v; want %d", n, err, current)
		}
	}
	check(r, 1, 1, 0)
	if err := book.Edit(source, c, v, NoteInput{Start: 26, End: 27, Comment: "Revisit last lines", FullFile: true}); err != nil {
		t.Fatal(err)
	}
	if got := book.Notes[1].CreatedAt; got != source.CreatedAt {
		t.Errorf("editing a source note changed its creation time from %v to %v", source.CreatedAt, got)
	}
	if err := book.Edit(patch, c, v, NoteInput{Start: 1, End: 1, Comment: "Wrong anchor", FullFile: true}); err == nil {
		t.Fatal("edited patch note as a source note")
	}
	reopened := openTestNotebook(t, book)
	if !slices.Contains(reopened.Notes, book.Notes[1]) || len(reopened.Skipped) != 0 {
		t.Fatalf("reopened notebook = %+v", reopened)
	}
	testrepo.Write(t, dir, name, work+"\n")
	check(r, 0, 0, 1)
	check(open(tree), 0, 2, 0)
}

func TestSourceNoteRangeAndSide(t *testing.T) {
	t.Parallel()
	book := newTestNotebook(t, "")
	c := Change{Path: "vendor/file.txt", Status: "M"}
	v := sourceView([]byte("one\n\n"))
	for _, input := range []NoteInput{
		{Start: 0, End: 1, Comment: "before"},
		{Start: 1, End: 3, Comment: "past the end"},
		{Old: true, Start: 1, End: 1, Comment: "other side"},
		{Start: 1, End: 1, OtherStart: 1, OtherEnd: 1, Comment: "two sides"},
	} {
		input.FullFile = true
		if err := book.Add(c, v, input); err == nil {
			t.Errorf("accepted %+v", input)
		}
	}
	for _, v := range []View{sourceView(nil), sourceView([]byte{0})} {
		if v.SourceID != "" || book.Add(c, v, NoteInput{Start: 1, End: 1, Comment: "empty or binary", FullFile: true}) == nil {
			t.Errorf("accepted view %+v", v)
		}
	}
	c.Status = "D"
	if err := book.Add(c, v, NoteInput{Old: true, Start: 2, End: 2, Comment: "blank last line", FullFile: true}); err != nil {
		t.Fatal(err)
	}
	n := book.Notes[0]
	if !n.Old || !slices.Equal(book.MatchingView(c, v), []Note{n}) {
		t.Fatalf("deleted-side note = %+v", n)
	}
	c.Status = "A"
	if len(book.MatchingView(c, v)) != 0 || book.Edit(n, c, v, NoteInput{
		Start: 2, End: 2, Comment: "other side", FullFile: true,
	}) == nil {
		t.Fatal("attached deleted-side note to the new side")
	}
	for i, digests := range [][2]string{{"", ""}, {PatchID("patch"), n.Source}, {"", "invalid"}} {
		damaged := n
		damaged.Patch, damaged.Source = digests[0], digests[1]
		data, err := json.Marshal(damaged)
		if err != nil {
			t.Fatal(err)
		}
		writeTestNote(t, book, fmt.Sprintf("bad%d.json", i), string(data))
	}
	reopened := openTestNotebook(t, book)
	if !slices.Equal(reopened.Notes, []Note{n}) || len(reopened.Skipped) != 3 {
		t.Fatalf("reopened notebook = %+v", reopened)
	}
}

func TestNonAIToolNote(t *testing.T) {
	t.Parallel()
	book := newTestNotebook(t, "")
	c := Change{Path: "vendor/example.com/mod/source.go"}
	n, err := (NoteInput{Start: 14, End: 14, Comment: "Check the result."}).Note(c, View{Patch: testrepo.Patch})
	if err != nil {
		t.Fatal(err)
	}
	n.Tool = "staticcheck"
	if got, err := book.AddToolNotes(c, testrepo.Patch, []Note{n}); err != nil || got != 1 {
		t.Fatalf("add staticcheck note: got %d, %v", got, err)
	}
	reopened := openTestNotebook(t, book)
	notes := reopened.For(c, testrepo.Patch)
	if len(notes) != 1 || notes[0].Tool != n.Tool || notes[0].DisplayString() != "[staticcheck] 14: Check the result." {
		t.Fatalf("reopened staticcheck notes: %+v", notes)
	}
}

func TestResolvedToolNote(t *testing.T) {
	t.Parallel()
	book := newTestNotebook(t, "")
	c := Change{Path: "vendor/example.com/mod/source.go"}
	finding, err := (NoteInput{Start: 14, End: 14, Comment: "Verify the caller."}).Note(c, View{Patch: testrepo.Patch})
	if err != nil {
		t.Fatal(err)
	}
	finding.Tool, finding.Model = "codex", "fixture-v1"
	if got, err := book.AddToolNotes(c, testrepo.Patch, []Note{finding}); err != nil || got != 1 {
		t.Fatalf("add tool finding: got %d, %v", got, err)
	}
	original := book.Notes[0]
	if original.CreatedAt.IsZero() || original.CreatedAt.Location() != time.UTC {
		t.Fatalf("tool finding creation time = %v, want a UTC timestamp", original.CreatedAt)
	}
	stale := openTestNotebook(t, book)
	if err := book.SetResolved(original, true); err != nil {
		t.Fatal(err)
	}
	if err := stale.Edit(original, c, View{Patch: testrepo.Patch}, NoteInput{Start: 15, End: 15, Comment: "stale edit"}); err == nil {
		t.Fatal("stale edit overwrote resolution")
	}
	checkRerun := func(want Note) {
		t.Helper()
		if got, err := stale.AddToolNotes(c, testrepo.Patch, []Note{finding}); err != nil || got != 0 {
			t.Fatalf("repeat of resolved finding added %d: %v", got, err)
		}
		b := openTestNotebook(t, book)
		if !slices.Equal(b.Notes, []Note{want}) {
			t.Fatalf("repeat of resolved finding changed saved note: %+v", b)
		}
	}
	want := original
	want.Resolved = true
	checkRerun(want)
	if got := book.Notes[0].DisplayString(); got != "[resolved] [codex · fixture-v1] 14: Verify the caller." {
		t.Fatalf("resolved note display: %q", got)
	}
	if err := book.Edit(book.Notes[0], c, View{Patch: testrepo.Patch}, NoteInput{
		Start: 15, End: 15, Comment: "Verified the caller.",
	}); err != nil {
		t.Fatal(err)
	}
	want.Start, want.End, want.Comment, want.Edited = 15, 15, "Verified the caller.", true
	checkRerun(want)
	if err := book.SetResolved(book.Notes[0], false); err != nil {
		t.Fatal(err)
	}
	want.Resolved = false
	checkRerun(want)
}

func TestCodexModelAliasRerun(t *testing.T) {
	t.Parallel()
	book := newTestNotebook(t, "")
	c := Change{Path: "vendor/example.com/mod/source.go"}
	v := View{Patch: testrepo.Patch, PatchID: PatchID(testrepo.Patch)}
	add := func(n Note, want int) {
		t.Helper()
		if got, err := book.AddToolNotesForView(c, v, []Note{n}); err != nil || got != want {
			t.Fatalf("adding %+v: added %d, want %d, err = %v", n, got, want, err)
		}
	}
	// Older Codex notes only recorded the requested model.
	n := Note{Path: c.Path, Patch: v.PatchID, Tool: "codex", Model: "alias", Start: 14, End: 14,
		Comment: "Verify the caller.", Assessment: Assessment{RedFlag: true}}
	add(n, 1)
	if err := book.SetResolved(book.Notes[0], true); err != nil {
		t.Fatal(err)
	}
	resolved := book.Notes[0]
	n.ModelAlias, n.Model = n.Model, "snapshot-1"
	add(n, 0)
	if saved := openTestNotebook(t, book); !slices.Equal(saved.Notes, []Note{resolved}) {
		t.Fatalf("rerun changed resolved note: %+v", saved.Notes)
	}

	// Different selections stay distinct even if both resolve to the same snapshot.
	n.ModelAlias = "other-alias"
	add(n, 1)
	if err := book.Edit(book.Notes[1], c, v, NoteInput{Start: 15, End: 15, Comment: "Verified."}); err != nil {
		t.Fatal(err)
	}
	book = openTestNotebook(t, book)
	n.Model = "snapshot-2"
	add(n, 0)
	if !slices.ContainsFunc(book.Notes, func(saved Note) bool {
		return saved.Edited && saved.Comment == "Verified." && saved.Model == "snapshot-1" && saved.ModelAlias == "other-alias"
	}) {
		t.Fatalf("lost edited note or its original model: %+v", book.Notes)
	}

	editedSource := Note{Path: c.Path, Source: PatchID("source-a"), Tool: "codex", Model: "snapshot-1", ModelAlias: "alias", Edited: true}
	otherSource := Note{Path: c.Path, Source: PatchID("source-b"), Tool: "codex", Model: "snapshot-1", ModelAlias: "alias"}
	if editedSource.sameFinding(otherSource) {
		t.Fatal("sameFinding matched edited source notes with different source digests")
	}

	// Reject invalid modelAlias provenance on both write and read.
	badBook := newTestNotebook(t, "")
	invalidNotes := []Note{
		{Path: c.Path, Patch: v.PatchID, Tool: "claude", Model: "snapshot-1", ModelAlias: "alias", Start: 14, End: 14, Comment: "Bad tool."},
		{Path: c.Path, Patch: v.PatchID, Tool: "codex", Model: "", ModelAlias: "alias", Start: 14, End: 14, Comment: "Missing model."},
		{Path: c.Path, Patch: v.PatchID, Tool: "codex", Model: "snapshot-1", ModelAlias: "--invalid", Start: 14, End: 14, Comment: "Invalid alias."},
		{Path: c.Path, Patch: v.PatchID, Tool: "", Model: "", ModelAlias: "alias", Start: 14, End: 14, Comment: "Human note with alias."},
	}
	for i, bad := range invalidNotes {
		if _, err := badBook.AddToolNotesForView(c, v, []Note{bad}); err == nil {
			t.Errorf("case %d: accepted invalid modelAlias note %+v", i, bad)
		}
		data, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		writeTestNote(t, badBook, fmt.Sprintf("invalid-alias-%d.json", i), string(data))
	}
	mixed := fmt.Sprintf(`{"path":%q,"patchSHA256":%q,"start":14,"end":14,"comment":"Mixed","ai":"codex","aiModel":"snapshot-1","modelAlias":"alias"}`, c.Path, v.PatchID)
	writeTestNote(t, badBook, "invalid-alias-mixed.json", mixed)
	reopened := openTestNotebook(t, badBook)
	if len(reopened.Notes) != 0 || len(reopened.Skipped) != len(invalidNotes)+1 {
		t.Fatalf("read invalid modelAlias notes: notes=%+v skipped=%+v", reopened.Notes, reopened.Skipped)
	}
}

func TestPreviouslyDismissedFinding(t *testing.T) {
	t.Parallel()
	seed := newTestNotebook(t, "")
	c := Change{Path: "vendor/example.com/mod/source.go"}
	// The old False positive action also set resolved on disk.
	data := fmt.Sprintf(`{"path":%q,"patchSHA256":%q,"start":14,"end":14,"comment":"Check the result.","tool":"codex","redFlag":true,"category":"Availability","falsePositive":true,"resolved":true}`, c.Path, PatchID(testrepo.Patch))
	writeTestNote(t, seed, "dismissed.json", data)
	book := openTestNotebook(t, seed)
	notes := book.For(c, testrepo.Patch)
	if len(notes) != 1 || !notes[0].Resolved || !notes[0].RedFlag || notes[0].DisplayString() != "[resolved] [Red flag · codex] 14: Check the result." {
		t.Fatalf("previously dismissed finding: %+v", notes)
	}
	if err := book.SetResolved(notes[0], false); err != nil {
		t.Fatal(err)
	}
	if book.Notes[0].Resolved || !book.Notes[0].RedFlag {
		t.Fatalf("reopened finding: %+v", book.Notes[0])
	}
}

func TestLegacyToolNote(t *testing.T) {
	t.Parallel()
	seed := newTestNotebook(t, "")
	c := Change{Path: "vendor/example.com/mod/source.go"}
	n, err := (NoteInput{Start: 14, End: 14, Comment: "Check the result."}).Note(c, View{Patch: testrepo.Patch})
	if err != nil {
		t.Fatal(err)
	}
	n.Tool, n.Model = "codex", "fixture-v1"
	// Older releases named each record from the original finding, before edits.
	filename := "ai-" + PatchID(strings.Join([]string{n.Path, n.Patch, n.Tool, n.String(), n.Model}, "\x00")) + ".json"
	legacy := fmt.Sprintf(`{"path":%q,"patchSHA256":%q,"start":15,"end":15,"comment":"Updated","ai":"codex","aiModel":"fixture-v1","aiEdited":true}`, n.Path, n.Patch)
	writeTestNote(t, seed, filename, legacy)
	book := openTestNotebook(t, seed)
	notes := book.For(c, testrepo.Patch)
	if len(notes) != 1 || notes[0].Tool != n.Tool || notes[0].Model != n.Model || !notes[0].Edited {
		t.Fatalf("legacy attribution: %+v", notes)
	}
	if got, err := book.AddToolNotes(c, testrepo.Patch, []Note{n}); err != nil || got != 0 {
		t.Fatalf("repeat of legacy finding added %d: %v", got, err)
	}
	if err := book.Edit(notes[0], c, View{Patch: testrepo.Patch}, NoteInput{Start: 16, End: 16, Comment: "Reviewed."}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(NotesPath(seed.UserDir, seed.Project), filename))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["tool"] != n.Tool || fields["model"] != n.Model || fields["edited"] != true {
		t.Fatalf("saved tool attribution: %v", fields)
	}
	for _, key := range []string{"ai", "aiModel", "aiEdited"} {
		if _, ok := fields[key]; ok {
			t.Errorf("edited note still has legacy field %q", key)
		}
	}
}

func TestNotebookSkipsDamagedRecords(t *testing.T) {
	t.Parallel()
	c := Change{Path: "vendor/source.go"}
	b := newTestNotebook(t, "")
	if err := b.Add(c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "valid"}); err != nil {
		t.Fatal(err)
	}
	writeTestNote(t, b, "conflict.json", "<<<<<<< HEAD")
	bad := b.Notes[0]
	bad.Start = 0
	data, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	writeTestNote(t, b, "range.json", string(data))
	reopened := openTestNotebook(t, b)
	if !slices.Equal(b.Notes, reopened.Notes) || len(reopened.Skipped) != 2 {
		t.Fatalf("notes %v, skipped %v", reopened.Notes, reopened.Skipped)
	}
	for i, want := range []string{"conflict.json", "range.json"} {
		p := reopened.Skipped[i]
		if p.Filename != want || !strings.Contains(p.Err.Error(), want) {
			t.Errorf("expected diagnostic naming %s, got %v", want, p)
		}
	}
}

func TestNotebookDirectoryAliases(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	confined := &Notebook{UserDir: filepath.Join(repo, ".config"), Repo: repo, Project: repo}
	c := Change{Path: "vendor/file.go"}
	if _, err := OpenNotebook(t.Context(), confined.UserDir, confined.Repo, confined.Project); err == nil {
		t.Fatal("opened a notebook inside the reviewed worktree")
	}
	if err := confined.Add(c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "confined"}); err == nil {
		t.Fatal("wrote a notebook inside the reviewed worktree")
	}
	for _, level := range []string{"vendorseal", "notes"} {
		t.Run(level, func(t *testing.T) {
			b := newTestNotebook(t, "")
			if err := b.Add(c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "first"}); err != nil {
				t.Fatal(err)
			}
			path := NotesPath(b.UserDir, b.Project)
			if level == "vendorseal" {
				path = filepath.Join(b.UserDir, "vendorseal")
			}
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(path)+".saved", path); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			n := b.Notes[0]
			if _, err := OpenNotebook(t.Context(), b.UserDir, b.Repo, b.Project); err == nil {
				t.Error("opened a notebook through a directory alias")
			}
			if err := b.Add(c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "second"}); err == nil {
				t.Error("added a note through a directory alias")
			}
			if err := b.SetResolved(n, true); err == nil {
				t.Error("updated a note through a directory alias")
			}
			if err := b.Delete(n); err == nil {
				t.Error("removed a note through a directory alias")
			}
		})
	}
}

func TestNotebookRecordAlias(t *testing.T) {
	t.Parallel()
	b := newTestNotebook(t, "")
	c := Change{Path: "vendor/file.go"}
	if err := b.Add(c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "first"}); err != nil {
		t.Fatal(err)
	}
	n := b.Notes[0]
	path := filepath.Join(NotesPath(b.UserDir, b.Project), n.filename)
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(n.filename+".saved", path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	reopened := openTestNotebook(t, b)
	if len(reopened.Notes) != 0 || len(reopened.Skipped) != 1 || reopened.Skipped[0].Filename != n.filename {
		t.Fatalf("reopened notebook = %+v", reopened)
	}
	if err := b.SetResolved(n, true); err == nil {
		t.Error("updated a record alias")
	}
	if err := b.Delete(n); err == nil {
		t.Error("deleted a record alias")
	}
}

func TestNotebookRecordSize(t *testing.T) {
	t.Parallel()
	b := newTestNotebook(t, "")
	n := Note{Path: "vendor/file.go", Patch: PatchID(testrepo.Patch), Start: 14, End: 14,
		Comment: strings.Repeat("<", (8<<20)/6+1)}
	if err := b.add(n); err != nil {
		t.Fatal(err)
	}
	dir := NotesPath(b.UserDir, b.Project)
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, maxNoteBytes+1); err != nil {
		t.Fatal(err)
	}
	reopened := openTestNotebook(t, b)
	if !slices.Equal(reopened.Notes, b.Notes) {
		t.Error("a comment escaped to over 8 MiB failed to round-trip")
	}
	if len(reopened.Skipped) != 1 || !errors.Is(reopened.Skipped[0].Err, noteTooLarge) {
		t.Errorf("skipped = %+v", reopened.Skipped)
	}
	n.Comment = strings.Repeat("x", maxNoteBytes+1)
	if err := b.add(n); !errors.Is(err, noteTooLarge) {
		t.Errorf("oversized note write returned %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 || len(b.Notes) != 1 {
		t.Errorf("failed write left %d records and %d entries: %v", len(b.Notes), len(entries), err)
	}
}

func TestNotesWithSameStart(t *testing.T) {
	t.Parallel()
	const patch = "@@ -14,2 +14,5 @@\n shared\n-old\n+one\n+two\n+three\n+four\n"
	c := Change{Path: "vendor/source.go"}
	b := newTestNotebook(t, "")
	for _, tc := range []struct{ file, location, comment string }{
		{"z.json", "14", "one"}, {"a.json", "14", "two"}, {"m.json", "14-18", "range"}, {"y.json", "old 14", "base"},
	} {
		n, err := editorNote(c, View{Patch: patch}, tc.location, tc.comment)
		if err != nil {
			t.Fatal(err)
		}
		n.filename = tc.file
		if err := b.update(tc.file, nil, &n); err != nil {
			t.Fatal(err)
		}
		b.Notes = append(b.Notes, n)
	}
	reopened := openTestNotebook(t, b)
	for _, book := range []*Notebook{b, reopened} {
		var list []NoteIndex
		for i := range book.Notes {
			list = append(list, NoteIndex{File: 0, Note: i})
		}
		book.Sort(list)
		forFile := book.For(c, patch)
		for i, want := range []string{"m.json", "y.json", "a.json", "z.json"} {
			if forFile[i].filename != want || book.Notes[list[i].Note].filename != want {
				t.Fatalf("unexpected order: forFile %v, list %v", forFile, list)
			}
		}
	}
}

func TestEditExistingNote(t *testing.T) {
	t.Parallel()
	seed := newTestNotebook(t, "")
	c := Change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	original, err := (NoteInput{Start: 14, End: 14, Comment: "repeat"}).Note(c, View{Patch: testrepo.Patch})
	if err != nil {
		t.Fatal(err)
	}
	// Existing records have no stored ID. Even identical records can be edited
	// independently, using their filenames as their identity.
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{"a.json", "b.json"} {
		writeTestNote(t, seed, filename, string(data))
	}
	open := func() *Notebook { return openTestNotebook(t, seed) }
	first, second := open(), open()
	target := first.For(c, testrepo.Patch)[1]
	if !target.CreatedAt.IsZero() {
		t.Fatalf("undated note has a creation time: %v", target.CreatedAt)
	}
	if err := first.Edit(target, c, View{Patch: testrepo.Patch}, NoteInput{Start: 61, End: 61, Comment: "outside hunk"}); err == nil {
		t.Fatal("accepted out-of-range edit")
	}
	if err := first.Edit(target, c, View{Patch: testrepo.Patch + "\n"}, NoteInput{
		Start: 14, End: 14, Comment: "different patch",
	}); err == nil {
		t.Fatal("accepted edit to another patch")
	}
	if got := open().For(c, testrepo.Patch)[1]; got != target {
		t.Fatalf("invalid edit changed saved note: %+v", got)
	}
	if err := first.Edit(target, c, View{Patch: testrepo.Patch}, NoteInput{
		Old: true, Start: 4, End: 5, Comment: "old range",
	}); err != nil {
		t.Fatal(err)
	}
	if err := second.Edit(target, c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "stale"}); err == nil {
		t.Fatal("accepted stale edit")
	}
	if err := second.Delete(target); err == nil {
		t.Fatal("deleted a note edited by another session")
	}
	if got := second.For(c, testrepo.Patch)[1]; got != target {
		t.Fatalf("failed edit changed session note: %+v", got)
	}
	want := target
	want.Old, want.Start, want.End, want.Comment = true, 4, 5, "old range"
	for _, b := range []*Notebook{first, open()} {
		got := b.For(c, testrepo.Patch)
		if len(got) != 2 || got[0] != want || got[1].filename != "a.json" || got[1].String() != "14: repeat" {
			t.Errorf("edited notes = %+v", got)
		}
	}
}

func TestNoteCreationTimeWithOffset(t *testing.T) {
	t.Parallel()
	seed := newTestNotebook(t, "")
	for filename, timestamp := range map[string]string{
		"note.json":  "2026-01-02T03:04:05+05:45",
		"early.json": "0000-01-01T00:00:00+01:00",
		"late.json":  "9999-12-31T23:59:59-01:00",
	} {
		record := fmt.Sprintf(`{"path":"vendor/source.go","patchSHA256":%q,"start":1,"end":1,"comment":"check","createdAt":%q}`, PatchID(testrepo.Patch), timestamp)
		writeTestNote(t, seed, filename, record)
	}
	book := openTestNotebook(t, seed)
	if len(book.Notes) != 1 || len(book.Skipped) != 2 {
		t.Fatalf("opening dated note: %+v", book)
	}
	n := book.Notes[0]
	if n.CreatedAt != time.Date(2026, 1, 1, 21, 19, 5, 0, time.UTC) {
		t.Fatalf("creation time = %v, want the UTC instant", n.CreatedAt)
	}
	if err := book.SetResolved(n, true); err != nil {
		t.Fatalf("updating the same record after an independent read: %v", err)
	}
}

func TestDeleteNote(t *testing.T) {
	t.Parallel()
	seed := newTestNotebook(t, "")
	book := openTestNotebook(t, seed)
	c := Change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	for range 2 {
		if err := book.Add(c, View{Patch: testrepo.Patch}, NoteInput{Start: 14, End: 14, Comment: "repeat"}); err != nil {
			t.Fatal(err)
		}
	}
	selected, sibling := book.Notes[0], book.Notes[1]
	lock := filepath.Join(NotesPath(book.UserDir, book.Project), selected.filename+".tmp")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := book.Delete(selected); err == nil || len(book.Notes) != 2 {
		t.Fatal("delete did not respect a concurrent writer")
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	if err := book.Delete(selected); err == nil || !strings.Contains(err.Error(), "lock is 2h") {
		t.Fatalf("expected a conflict reporting the age of the lock, got %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := book.Delete(selected); err != nil {
		t.Fatal(err)
	}
	reopened := openTestNotebook(t, book)
	for _, b := range []*Notebook{book, reopened} {
		if len(b.Notes) != 1 || b.Notes[0] != sibling {
			t.Errorf("remaining notes = %+v, want sibling %+v", b.Notes, sibling)
		}
	}
}
