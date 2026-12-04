package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

func printReview(ctx context.Context, out io.Writer, r *review.Session, files []review.Change, notes *review.Notebook) error {
	w := bufio.NewWriter(out)
	for i, c := range files {
		view, err := r.File(ctx, c)
		if err != nil {
			return err
		}
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "[%s] %s  %s\n", display.Text(c.Module), display.Text(c.Status), display.Text(c.Path))
		printPatch(w, view.Patch, notes.MatchingView(c, view))
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func printPatch(w *bufio.Writer, patch string, notes []review.Note) {
	if len(notes) == 0 {
		for line := range strings.SplitSeq(strings.TrimSuffix(patch, "\n"), "\n") {
			fmt.Fprintln(w, display.Source(line))
		}
		return
	}
	rows := review.Rows(patch)
	inline, outside := review.SplitDiffNotes(rows, notes)
	starts := review.IndexNoteStarts(inline)
	for _, row := range rows {
		for _, n := range starts.At(row.Old, row.New) {
			printNote(w, n)
		}
		if len(inline) > 0 && (row.Old != 0 || row.New != 0) {
			fmt.Fprint(w, noteGutter(inline, row.Old, row.New), " ")
		}
		fmt.Fprintln(w, display.Source(row.Text))
	}
	if len(outside) > 0 {
		fmt.Fprintln(w, "\nNotes outside this diff")
		for _, n := range outside {
			printNote(w, n)
		}
	}
}

func printNote(w *bufio.Writer, n review.Note) {
	for line := range n.Lines() {
		if line != "" {
			line = "   " + display.Source(line)
		}
		fmt.Fprintln(w, noteRule+line)
	}
}

const noteRule = "│"

func noteGutter(notes []review.Note, oldLine, newLine int) string {
	for _, n := range notes {
		if n.Covers(oldLine, newLine) {
			return noteRule
		}
	}
	return " "
}
