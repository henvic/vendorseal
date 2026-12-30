package webui

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
)

func excerptForNote(t *testing.T, v review.View, n review.Note) []excerptLine {
	t.Helper()
	excerpts := make(map[int]*noteExcerpt)
	noteExcerpts(t.Context(), excerpts, v, &review.Notebook{Notes: []review.Note{n}}, []review.NoteIndex{{Note: 0}})
	if excerpts[0] == nil {
		t.Fatal("missing note excerpt")
	}
	return excerpts[0].Lines
}

func TestNoteExcerptSides(t *testing.T) {
	t.Parallel()
	v := review.View{Patch: "@@ -1,3 +1,3 @@\n before\n-\told\n+\tnew\u202e\n after\n"}
	context := excerptLine{1, 1, "context", "before", 1, 1, 0}
	del, add := excerptLine{2, 0, "del", "\told", 2, 1, 2}, excerptLine{0, 2, "add", "\tnew⟦U+202E⟧", 3, 1, 0}
	after := excerptLine{3, 3, "context", "after", 4, 1, 0}
	for _, tc := range []struct {
		location string
		lines    []excerptLine
	}{
		{"old 1-3", []excerptLine{context, del, after}},
		{"1-3", []excerptLine{context, add, after}},
		{"old 1-3 → new 1-3", []excerptLine{context, del, add, after}},
		{"new 1-3 → old 1-3", []excerptLine{context, del, add, after}},
	} {
		input, err := review.ParseNoteInput(review.Change{}, tc.location, "example")
		if err != nil {
			t.Fatal(err)
		}
		n, err := input.Note(review.Change{}, v)
		if err != nil {
			t.Fatal(err)
		}
		got := excerptForNote(t, v, n)
		if !slices.Equal(got, tc.lines) {
			t.Errorf("%s excerpt = %+v, want %v", tc.location, got, tc.lines)
		}
	}
}

func TestNoteExcerptNoFinalNewline(t *testing.T) {
	t.Parallel()
	v := review.View{Patch: "@@ -1 +1 @@\n-old\n\\ No newline at end of file\n+new\n\\ No newline at end of file\n"}
	n, err := (review.NoteInput{Old: true, Start: 1, End: 1, OtherStart: 1, OtherEnd: 1, Comment: "change"}).Note(review.Change{}, v)
	if err != nil {
		t.Fatal(err)
	}
	got := excerptForNote(t, v, n)
	if !slices.Equal(got, []excerptLine{{1, 0, "del", "old", 1, 1, 1}, {0, 1, "add", "new", 2, 1, 0}}) {
		t.Fatalf("mixed excerpt across diff marker = %+v", got)
	}
}

func TestDeletionAfterWorkingLine(t *testing.T) {
	t.Parallel()
	v := review.View{Patch: "@@ -100,2 +78,0 @@\n-first\n-second\n"}
	got := excerptForNote(t, v, review.Note{Old: true, Start: 100, End: 101})
	if len(got) != 2 || got[0].Before != 79 || got[1].Before != 79 {
		t.Errorf("deletions should sort between working lines 78 and 79: %+v", got)
	}
}

func TestNoteExcerpts(t *testing.T) {
	t.Parallel()
	v := review.View{
		Patch:  "@@ -1,2 +1,2 @@\n one\n two\n@@ -8,6 +8,6 @@\n head\n-old\n+new\n ten\n eleven\n twelve\n tail\n",
		Source: "first\n\nsource only\n",
	}
	head := excerptLine{8, 8, "context", "head", 3, 2, 0}
	del := excerptLine{9, 0, "del", "old", 4, 2, 9}
	add := excerptLine{0, 9, "add", "new", 5, 2, 0}
	ten := excerptLine{10, 10, "context", "ten", 6, 2, 0}
	eleven := excerptLine{11, 11, "context", "eleven", 7, 2, 0}
	twelve := excerptLine{12, 12, "context", "twelve", 8, 2, 0}
	tail := excerptLine{13, 13, "context", "tail", 9, 2, 0}
	tests := []struct {
		n     review.Note
		shown []excerptLine
	}{
		{review.Note{Old: true, Start: 8, End: 12}, []excerptLine{head, del, ten, eleven, twelve}},
		{review.Note{Old: true, Start: 8, End: 13}, []excerptLine{head, del, ten, eleven, twelve, tail}},
		{review.Note{Start: 9, End: 9}, []excerptLine{add}},
		{review.Note{Start: 9, End: 12}, []excerptLine{add, ten, eleven, twelve}},
		{review.Note{Start: 9, End: 13}, []excerptLine{add, ten, eleven, twelve, tail}},
		{review.Note{Old: true, Start: 9, End: 11, OtherStart: 9, OtherEnd: 11}, []excerptLine{del, add, ten, eleven}},
		{review.Note{Old: true, Start: 9, End: 12, OtherStart: 9, OtherEnd: 12}, []excerptLine{del, add, ten, eleven, twelve}},
		{review.Note{Old: true, Start: 9, End: 13, OtherStart: 9, OtherEnd: 13}, []excerptLine{del, add, ten, eleven, twelve, tail}},
		{review.Note{Source: "source", Start: 3, End: 3}, []excerptLine{{0, 3, "source", "source only", 3, 0, 0}}},
		// Even a malformed stored range must stop at its original hunk.
		{review.Note{Start: 2, End: 8}, []excerptLine{{2, 2, "context", "two", 2, 1, 0}}},
	}
	book := &review.Notebook{}
	var indices []review.NoteIndex
	for i, tc := range tests {
		book.Notes = append(book.Notes, tc.n)
		indices = append(indices, review.NoteIndex{Note: i})
	}
	excerpts := make(map[int]*noteExcerpt)
	noteExcerpts(t.Context(), excerpts, v, book, indices)
	for i, tc := range tests {
		if got := excerpts[i]; got == nil || !slices.Equal(got.Lines, tc.shown) {
			t.Errorf("%d: excerpt = %+v, want %v", i, got, tc.shown)
		}
	}
}

func TestExcerptRowsCancel(t *testing.T) {
	t.Parallel()
	v := review.View{Patch: "@@ -1 +1 @@\n-old\n+new\n", Source: "a\nb"}
	for _, source := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		count := 0
		for range excerptRows(ctx, v, source, false) {
			count++
			cancel()
		}
		cancel()
		if count != 1 {
			t.Errorf("source %t: read %d rows", source, count)
		}
	}
}

func TestLongNoteExcerpt(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 239) + strings.Repeat("🌱", 1000)
	v := review.View{Source: long + "\n" + strings.Repeat("\n", 99) + "\tlast", SourceID: "base contents"}
	n := review.Note{Old: true, Start: 1, End: 101, Source: v.SourceID}
	lines := excerptForNote(t, v, n)
	if len(lines) != 101 || lines[0].Text != long || lines[99].Text != "" || lines[100] != (excerptLine{101, 0, "source", "\tlast", 101, 0, 0}) {
		t.Fatal("expected all 101 selected rows, including the complete first line, blank lines, and the final line")
	}
}
