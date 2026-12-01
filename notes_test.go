package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const notePatch = `--- a/source.go
+++ b/source.go
@@ -4,2 +14,5 @@
-old
+new
+more
+prelude
 context
+end
@@ -42 +60 @@
-old again
+new again
`

func TestNoteLocations(t *testing.T) {
	c := change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	for _, tc := range []struct{ input, want string }{
		{"14:examine this", "14: examine this"},
		{"14:15 retries is too high", "14: 15 retries is too high"},
		{"14: 15 retries is too high", "14: 15 retries is too high"},
		{"14:8080 is hardcoded", "14: 8080 is hardcoded"},
		{" 14: check why: it matters ", "14: check why: it matters"},
		{"14-18 examine this", "14-18: examine this"},
		{"14-18: first paragraph\n\nsecond paragraph", "14-18: first paragraph\n\nsecond paragraph"},
		{"14-18:15 retries", "14-18: 15 retries"},
		{"old 4:5 seconds", "old 4: 5 seconds"},
		{"old 4:removed check", "old 4: removed check"},
		{"60:second hunk", "60: second hunk"},
	} {
		n, err := parseNote(c, notePatch, tc.input)
		if err != nil || n.String() != tc.want {
			t.Errorf("input %q: got %q, %v; want %q", tc.input, n.String(), err, tc.want)
		}
	}
	for _, input := range []string{"0:no", "14: ", "18-14 backwards", "14-19 too far", "14-60 spans gap", "9999999999999999999999:huge", "4:base line", "old 14:missing"} {
		if _, err := parseNote(c, notePatch, input); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	c.Status = "D"
	n, err := parseNote(c, "@@ -1 +0,0 @@\n-deleted\n", "1:gone")
	if err != nil || !n.Old {
		t.Errorf("deleted line: got %+v, %v", n, err)
	}
}

func TestNotesSurviveSeparateSessions(t *testing.T) {
	dir := t.TempDir()
	open := func() *notebook {
		t.Helper()
		b, err := openNotebook(dir)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first, second := open(), open()
	if _, err := os.Stat(filepath.Join(dir, ".vendorseal")); !os.IsNotExist(err) {
		t.Fatal("opening a notebook should leave an empty project untouched")
	}
	c := change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	for b, input := range map[*notebook]string{first: "14:one", second: "15:two"} {
		if err := b.Add(c, notePatch, input); err != nil {
			t.Fatal(err)
		}
	}
	b := open()
	got := b.For(c, notePatch)
	if len(got) != 2 || got[0].Comment != "one" || got[1].Comment != "two" {
		t.Fatalf("reopened notes = %+v", got)
	}
	if len(b.For(c, notePatch+"+something\n")) != 0 || len(b.For(change{Path: "elsewhere"}, notePatch)) != 0 {
		t.Fatal("notes appeared on a different change")
	}
}

func TestNonAIToolNote(t *testing.T) {
	book := notebook{dir: t.TempDir()}
	c := change{Path: "vendor/example.com/mod/source.go"}
	n, err := parseNote(c, notePatch, "14: Check the result.")
	if err != nil {
		t.Fatal(err)
	}
	n.Tool = "staticcheck"
	if got, err := book.AddToolNotes(c, notePatch, []note{n}); err != nil || got != 1 {
		t.Fatalf("add staticcheck note: got %d, %v", got, err)
	}
	reopened, err := openNotebook(book.dir)
	if err != nil {
		t.Fatal(err)
	}
	notes := reopened.For(c, notePatch)
	if len(notes) != 1 || notes[0].Tool != n.Tool || notes[0].displayString() != "[staticcheck] 14: Check the result." {
		t.Fatalf("reopened staticcheck notes: %+v", notes)
	}
}

func TestResolvedToolNote(t *testing.T) {
	book := notebook{dir: t.TempDir()}
	c := change{Path: "vendor/example.com/mod/source.go"}
	finding, err := parseNote(c, notePatch, "14: Verify the caller.")
	if err != nil {
		t.Fatal(err)
	}
	finding.Tool, finding.Model = "codex", "fixture-v1"
	if got, err := book.AddToolNotes(c, notePatch, []note{finding}); err != nil || got != 1 {
		t.Fatalf("add tool finding: got %d, %v", got, err)
	}
	original := book.notes[0]
	stale, err := openNotebook(book.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.SetResolved(original, true); err != nil {
		t.Fatal(err)
	}
	if err := stale.Edit(original, c, notePatch, "15: stale edit"); err == nil {
		t.Fatal("stale edit overwrote resolution")
	}
	checkRerun := func(want note) {
		t.Helper()
		if got, err := stale.AddToolNotes(c, notePatch, []note{finding}); err != nil || got != 0 {
			t.Fatalf("repeat of resolved finding added %d: %v", got, err)
		}
		b, err := openNotebook(book.dir)
		if err != nil || !slices.Equal(b.notes, []note{want}) {
			t.Fatalf("repeat of resolved finding changed saved note: %+v, %v", b, err)
		}
	}
	want := original
	want.Resolved = true
	checkRerun(want)
	if got := slices.Collect(book.notes[0].lines()); !slices.Equal(got, []string{"Note [resolved] [codex · fixture-v1] 14: Verify the caller."}) {
		t.Fatalf("resolved note lines: %q", got)
	}
	if err := book.Edit(book.notes[0], c, notePatch, "15: Verified the caller."); err != nil {
		t.Fatal(err)
	}
	want.Start, want.End, want.Comment, want.Edited = 15, 15, "Verified the caller.", true
	checkRerun(want)
	if err := book.SetResolved(book.notes[0], false); err != nil {
		t.Fatal(err)
	}
	want.Resolved = false
	checkRerun(want)
}

func TestLegacyToolNote(t *testing.T) {
	dir := t.TempDir()
	c := change{Path: "vendor/example.com/mod/source.go"}
	n, err := parseNote(c, notePatch, "14: Check the result.")
	if err != nil {
		t.Fatal(err)
	}
	n.Tool, n.Model = "codex", "fixture-v1"
	// Older releases named each record from the original finding, before edits.
	filename := "ai-" + patchID(strings.Join([]string{n.Path, n.Patch, n.Tool, n.String(), n.Model}, "\x00")) + ".json"
	legacy := fmt.Sprintf(`{"path":%q,"patchSHA256":%q,"start":15,"end":15,"comment":"Updated","ai":"codex","aiModel":"fixture-v1","aiEdited":true}`, n.Path, n.Patch)
	fixtureFile(t, dir, notesDir+"/"+filename, legacy)
	book, err := openNotebook(dir)
	if err != nil {
		t.Fatal(err)
	}
	notes := book.For(c, notePatch)
	if len(notes) != 1 || notes[0].Tool != n.Tool || notes[0].Model != n.Model || !notes[0].Edited {
		t.Fatalf("legacy attribution: %+v", notes)
	}
	if got, err := book.AddToolNotes(c, notePatch, []note{n}); err != nil || got != 0 {
		t.Fatalf("repeat of legacy finding added %d: %v", got, err)
	}
	if err := book.Edit(notes[0], c, notePatch, "16: Reviewed."); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, notesDir, filename))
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
	dir := t.TempDir()
	c := change{Path: "vendor/source.go"}
	b := &notebook{dir: dir}
	if err := b.Add(c, notePatch, "14:valid"); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, notesDir+"/conflict.json", "<<<<<<< HEAD")
	bad := b.notes[0]
	bad.Start = 0
	data, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, dir, notesDir+"/range.json", string(data))
	reopened, err := openNotebook(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.notes, reopened.notes) || len(reopened.skipped) != 2 {
		t.Fatalf("notes %v, skipped %v", reopened.notes, reopened.skipped)
	}
	for i, want := range []string{"conflict.json", "range.json"} {
		p := reopened.skipped[i]
		if p.filename != want || !strings.Contains(p.err.Error(), want) {
			t.Errorf("expected diagnostic naming %s, got %v", want, p)
		}
	}
	browser := newBrowser(&review{}, reopened)
	for _, key := range []string{"", "n"} {
		if key != "" {
			browser.key(key, 10)
		}
		if !strings.Contains(browser.status, "conflict.json") || !strings.Contains(browser.status, "1 more") {
			t.Fatalf("missing warning on screen %d: %q", browser.view, browser.status)
		}
	}
}

func TestNotesWithSameStart(t *testing.T) {
	dir := t.TempDir()
	const patch = "@@ -14,2 +14,5 @@\n shared\n-old\n+one\n+two\n+three\n+four\n"
	c := change{Path: "vendor/source.go"}
	b := &notebook{dir: dir}
	for _, tc := range []struct{ file, input string }{
		{"z.json", "14:one"}, {"a.json", "14:two"}, {"m.json", "14-18:range"}, {"y.json", "old 14:base"},
	} {
		n, err := parseNote(c, patch, tc.input)
		if err != nil {
			t.Fatal(err)
		}
		n.filename = tc.file
		if err := b.update(tc.file, nil, &n); err != nil {
			t.Fatal(err)
		}
		b.notes = append(b.notes, n)
	}
	reopened, err := openNotebook(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, book := range []*notebook{b, reopened} {
		var list []reviewNote
		for i := range book.notes {
			list = append(list, reviewNote{file: 0, note: i})
		}
		book.sortReviewNotes(list)
		inline := indexNoteStarts(book.For(c, patch)).at(14, 14)
		for i, want := range []string{"m.json", "y.json", "a.json", "z.json"} {
			if inline[i].filename != want || book.notes[list[i].note].filename != want {
				t.Fatalf("unexpected order: inline %v, list %v", inline, list)
			}
		}
	}
}

func TestEditExistingNote(t *testing.T) {
	dir := t.TempDir()
	c := change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	original, err := parseNote(c, notePatch, "14:repeat")
	if err != nil {
		t.Fatal(err)
	}
	// Existing records have no stored ID. Even identical records can be edited
	// independently, using their filenames as their identity.
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, notesDir), 0700); err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{"a.json", "b.json"} {
		if err := os.WriteFile(filepath.Join(dir, notesDir, filename), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	open := func() *notebook {
		t.Helper()
		b, err := openNotebook(dir)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first, second := open(), open()
	target := first.For(c, notePatch)[1]
	if err := first.Edit(target, c, notePatch, "61:outside hunk"); err == nil {
		t.Fatal("accepted out-of-range edit")
	}
	if err := first.Edit(target, c, notePatch+"\n", "14:different patch"); err == nil {
		t.Fatal("accepted edit to another patch")
	}
	if got := open().For(c, notePatch)[1]; got != target {
		t.Fatalf("invalid edit changed saved note: %+v", got)
	}
	if err := first.Edit(target, c, notePatch, "old 4-5 old range"); err != nil {
		t.Fatal(err)
	}
	if err := second.Edit(target, c, notePatch, "14:stale"); err == nil {
		t.Fatal("accepted stale edit")
	}
	if err := second.Delete(target); err == nil {
		t.Fatal("deleted a note edited by another session")
	}
	if got := second.For(c, notePatch)[1]; got != target {
		t.Fatalf("failed edit changed session note: %+v", got)
	}
	want := target
	want.Old, want.Start, want.End, want.Comment = true, 4, 5, "old range"
	for _, b := range []*notebook{first, open()} {
		got := b.For(c, notePatch)
		if len(got) != 2 || got[0] != want || got[1].filename != "a.json" || got[1].String() != "14: repeat" {
			t.Errorf("edited notes = %+v", got)
		}
	}
}

func TestDeleteNote(t *testing.T) {
	dir := t.TempDir()
	book, err := openNotebook(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := change{Path: "vendor/example.com/mod/source.go", Status: "M"}
	for range 2 {
		if err := book.Add(c, notePatch, "14:repeat"); err != nil {
			t.Fatal(err)
		}
	}
	selected, sibling := book.notes[0], book.notes[1]
	lock := filepath.Join(dir, notesDir, selected.filename+".tmp")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := book.Delete(selected); err == nil || len(book.notes) != 2 {
		t.Fatal("delete did not respect a concurrent writer")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := book.Delete(selected); err != nil {
		t.Fatal(err)
	}
	reopened, err := openNotebook(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []*notebook{book, reopened} {
		if len(b.notes) != 1 || b.notes[0] != sibling {
			t.Errorf("remaining notes = %+v, want sibling %+v", b.notes, sibling)
		}
	}
}
