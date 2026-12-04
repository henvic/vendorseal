package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestTUIAIReview(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	b.key("r", 10)
	if len(b.providers) == 0 || b.ai != nil {
		t.Fatal("r should open the provider picker without launching a review")
	}
	b.providers = []ai.Provider{{ID: "codex", Name: "Codex", Unavailable: "unavailable"}, {ID: "claude", Name: "Claude", Auth: "CLI sign-in"}}
	b.provider = 0
	frame := strings.Join(noteFrame(t, b, 12, 72), "\n")
	if !strings.Contains(frame, "Enter sends diff") || !strings.Contains(frame, b.file().Path) || !strings.Contains(frame, "Claude · CLI sign-in") {
		t.Fatalf("provider picker: %s", frame)
	}
	b.key("\r", 10)
	if b.ai != nil || b.providers == nil || !strings.Contains(b.status, "unavailable") {
		t.Fatal("unavailable reviewer launched or picker closed")
	}
	b.key("down", 10)
	if b.provider != 1 {
		t.Fatal("Down did not select the next provider")
	}
	b.key("escape", 10)
	if b.providers != nil || b.ai != nil || b.view != diffScreen {
		t.Fatal("Escape should dismiss the picker without sending the diff")
	}

	// Complete while the user is editing an unrelated human note. The note
	// list must incorporate and sort findings without changing the draft.
	check := func(ctx context.Context, dir string, opts ai.Options, file review.Change, v review.View, _ []string) ([]review.Note, string, error) {
		n, err := review.ParseNote(file, v.Patch, "2: Check the configured timeout.")
		n.Tool = opts.Provider
		return []review.Note{n}, "", err
	}
	if err := b.startAI("claude", check); err != nil {
		t.Fatal(err)
	}
	b.key("n", 10)
	b.key("down", 10) // The incoming line 2 finding sorts ahead of this line 3 note.
	b.key("e", 10)
	before := b.input
	edited := b.selectedNote()
	result := <-b.aiResults()
	b.finishAI(result)
	if b.ai != nil || !b.editing || b.selectedNote() != edited || b.input != before {
		t.Fatal("AI review completion disturbed the editor")
	}
	if b.inputView.index != b.pos[noteScreen].index || b.inputView.offset > b.inputView.index {
		t.Fatalf("editor viewport after inserting a finding: %+v", b.inputView)
	}
	if !slices.ContainsFunc(b.comments, func(n review.Note) bool { return n.Tool == "claude" }) {
		t.Fatal("inline notes behind the list did not refresh")
	}
	frame = strings.Join(noteFrame(t, b, 15, 80), "\n")
	if strings.Count(frame, "current range") != 1 || !strings.Contains(frame, "Check the configured timeout.") {
		t.Fatalf("draft and incoming note after sorting:\n%s", frame)
	}
	b.pasteNote(" updated")
	b.key("\r", 10)
	if b.editing || book.Notes[edited.Note].Comment != "current range updated" {
		t.Fatalf("saved draft to wrong note: %+v", book.Notes[edited.Note])
	}
	b.pos[noteScreen].index = slices.IndexFunc(b.shownNotes, func(r review.NoteIndex) bool { return book.Notes[r.Note].Tool == "claude" })
	if b.pos[noteScreen].index < 0 {
		t.Fatal("AI note missing from list")
	}
	_, row, _ := b.row(b.pos[noteScreen].index)
	if !strings.Contains(row, "[claude]") {
		t.Fatalf("unlabeled AI note in list: %q", row)
	}
	var copied string
	b.copyText = func(text string) error { copied = text; return nil }
	b.key("c", 10)
	if !strings.Contains(copied, "[claude]") {
		t.Fatalf("clipboard note: %q", copied)
	}
	b.key("e", 10)
	if b.input != "2: Check the configured timeout." {
		t.Fatalf("AI provenance in editable text: %q", b.input)
	}
}

func TestTUIAIReviewCancelAndRevalidate(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	initial := len(book.Notes)
	run := func(ctx context.Context, dir string, opts ai.Options, file review.Change, v review.View, _ []string) ([]review.Note, string, error) {
		n, err := review.ParseNote(file, v.Patch, "2: Review this change.")
		n.Tool = opts.Provider
		return []review.Note{n}, "", err
	}
	if err := b.startAI("codex", run); err != nil {
		t.Fatal(err)
	}
	result := <-b.aiResults()
	b.key("escape", 10)
	b.finishAI(result)
	if !strings.Contains(b.status, "canceled") || len(book.Notes) != initial || b.view != diffScreen {
		t.Fatal("completed output was used after cancel")
	}
	if err := b.startAI("codex", run); err != nil {
		t.Fatal(err)
	}
	result = <-b.aiResults()
	testrepo.Write(t, r.Dir, b.file().Path, "changed while reviewer was running\n")
	b.finishAI(result)
	if !strings.Contains(b.status, "discarded") || len(book.Notes) != initial {
		t.Fatal("saved findings after the file changed on disk")
	}
}

func TestTUIQuitDuringAIReview(t *testing.T) {
	r, book, _ := noteReview(t)
	b := newTestBrowser(r, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	b.key("G", 10)
	exited := make(chan struct{})
	run := func(ctx context.Context, dir string, opts ai.Options, file review.Change, v review.View, _ []string) ([]review.Note, string, error) {
		defer close(exited)
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	if err := b.startAI("codex", run); err != nil {
		t.Fatal(err)
	}
	ctx := b.ai.ctx
	// Moving to a note in another file replaces the browser state while the
	// worker is running. The worker must own its inputs by this point.
	b.key("shiftDown", 10)
	if b.file().Path != navDeleted {
		t.Fatalf("next note opened %s", b.file().Path)
	}
	b.status = "Copied to clipboard"
	if frame := strings.Join(noteFrame(t, b, 12, 72), "\n"); !strings.Contains(frame, "Esc cancel") || !strings.Contains(frame, b.status) {
		t.Fatalf("running review lost its cancel hint or status: %s", frame)
	}
	if !b.key("q", 10) {
		t.Fatal("q failed to quit")
	}
	b.stopAI()
	select {
	case <-exited:
	default:
		t.Fatal("shutdown returned while the reviewer was running")
	}
	if b.ai != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("review still active after shutdown")
	}
}
