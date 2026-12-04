// Package tui provides the terminal interface to a dependency review.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

type screen int

const (
	moduleScreen screen = iota
	fileScreen
	diffScreen
	noteScreen
	sourceScreen
	otherNotesScreen
	otherNoteScreen
	screenCount
)

func (s screen) historical() bool { return s == otherNotesScreen || s == otherNoteScreen }

type moduleGroup struct {
	name, version string
	first, end    int // bounds in browser.visible
}

type cursor struct {
	index, offset, shift int
	center               bool // position this jump when the viewport size is known
}

func (p *cursor) jump(index int) {
	p.index, p.shift, p.center = index, 0, true
}

type lineSelection struct {
	anchor int // one-based row where selection began, zero when inactive
	old    bool
}

const (
	notesAll = iota
	notesOpen
	notesResolved
)

// noteChooser limits the notebook to the notes reached by a file-view action.
type noteChooser struct {
	line    review.Row
	outside bool
}

type browser struct {
	review    *review.Session
	files     []review.Change
	visible   []int // indexes into files, shared by the module and file lists
	allFiles  bool
	module    string // exact module filter for notebook inspection
	ctx       context.Context
	notes     *review.Notebook
	copyText  func(string) error
	groups    []moduleGroup
	modules   moduleColumns // natural column widths across the review
	view      screen
	cols      int // width of the last rendered frame, for horizontal panning
	pos       [screenCount]cursor
	detail    review.View
	lines     []review.Row
	comments  []review.Note
	inline    []review.Note   // notes whose first line is visible in the diff
	outside   map[string]bool // filenames of full-file notes missing from the diff
	starts    review.NoteStarts
	source    []string
	selection lineSelection
	providers []ai.Provider // shown while choosing a reviewer
	provider  int
	ai        *aiReview
	// Last pair of linked cursors. Headers, removed rows, and unchanged lines
	// outside a hunk do not have an exact counterpart in the other view.
	linkedDiff, linkedSource int
	forcedSource             bool         // viewing an unchanged file while browsing diffs
	original                 *review.Note // saved note being edited; nil for a new note
	deleting                 *review.Note // exact record awaiting confirmation
	listOrigin               screen
	allNotes, shownNotes     []review.NoteIndex
	otherNotes               []review.Note // historical records, read-only
	earlierSources           bool          // history includes notes on earlier file contents
	otherNoteRows            []string      // selected historical note at the current width
	noteFile                 int           // -1 when showing all files
	noteStatus               int
	noteHumanOnly            bool
	chooser                  *noteChooser
	openedNote               string // filename of the note explicitly opened at a shared line
	editing                  bool
	inputView                cursor      // separate viewport so Esc restores the browsing position
	inputTop                 int         // top of the review pane relative to the first row of the draft
	inputRange               review.Note // source lines joined to the draft's gutter
	shiftEnter               bool        // terminal reports modified Enter distinctly
	input, status            string
	inputPos                 int // byte offset at a rune boundary
	inputColumn              int // preferred cell column during vertical movement
}

func newBrowser(ctx context.Context, r *review.Session, files []review.Change, n *review.Notebook, copyText func(string) error) *browser {
	b := &browser{ctx: ctx, review: r, files: files, notes: n, copyText: copyText, status: n.Warning()}
	b.setFileScope(len(files) > 0 && !slices.ContainsFunc(files, func(c review.Change) bool { return c.Status != "=" }))
	return b
}

func (b *browser) setFileScope(all bool) {
	b.allFiles = all
	b.visible, b.groups = nil, nil
	b.pos[moduleScreen], b.pos[fileScreen] = cursor{}, cursor{}
	b.modules = moduleColumns{files: len("Files"), name: len("Module"), version: len("Version")}
	for index, c := range b.files {
		if !all && c.Status == "=" {
			continue
		}
		i := len(b.visible)
		b.visible = append(b.visible, index)
		if len(b.groups) == 0 || c.Module != b.groups[len(b.groups)-1].name {
			version := display.Text(versionChange(c.OldVersion, c.NewVersion))
			b.groups = append(b.groups, moduleGroup{name: c.Module, version: version, first: i})
			b.modules.name = max(b.modules.name, textCells(display.Text(c.Module)))
			b.modules.version = max(b.modules.version, textCells(version))
		}
		b.groups[len(b.groups)-1].end = i + 1
	}
	for _, group := range b.groups {
		b.modules.files = max(b.modules.files, len(fmt.Sprint(group.end-group.first)))
	}
}

func (b *browser) group() moduleGroup  { return b.groups[b.pos[moduleScreen].index] }
func (b *browser) fileIndex() int      { return b.visible[b.group().first+b.pos[fileScreen].index] }
func (b *browser) file() review.Change { return b.files[b.fileIndex()] }

func (b *browser) count() int {
	switch b.view {
	case moduleScreen:
		return len(b.groups)
	case fileScreen:
		return b.group().end - b.group().first
	case diffScreen:
		return len(b.lines)
	case sourceScreen:
		return len(b.source)
	case otherNotesScreen:
		return len(b.otherNotes)
	case otherNoteScreen:
		return len(b.otherNoteRows)
	default:
		return len(b.shownNotes)
	}
}

func (b *browser) openFile(index int) error {
	if index < 0 || index >= len(b.files) {
		return nil
	}
	c := b.files[index]
	f, err := b.review.CachedFile(b.ctx, c)
	if err != nil {
		return err
	}
	row, found := slices.BinarySearch(b.visible, index)
	if !found {
		b.setFileScope(true) // a note can open an unchanged file from the global list
		row = index
	}
	group := b.pos[moduleScreen].index
	for row < b.groups[group].first {
		group--
	}
	for row >= b.groups[group].end {
		group++
	}
	if group != b.pos[moduleScreen].index {
		b.pos[moduleScreen].index = group
		b.pos[fileScreen] = cursor{}
	}
	b.pos[fileScreen].index = row - b.groups[group].first
	b.detail, b.lines = f, review.Rows(f.Patch)
	b.refreshNotes(c)
	b.source = nil
	if f.Source != "" {
		b.source = strings.Split(strings.TrimSuffix(f.Source, "\n"), "\n")
	}
	b.pos[diffScreen], b.pos[sourceScreen], b.pos[noteScreen] = cursor{}, cursor{}, cursor{}
	b.openedNote = ""
	b.linkedDiff, b.linkedSource = -1, -1
	preferSource := b.view == sourceScreen && !b.forcedSource
	b.forcedSource = c.Status == "=" && !preferSource
	if c.Status == "=" || preferSource {
		b.view = sourceScreen
	} else {
		b.view = diffScreen
	}
	return nil
}

func (b *browser) refreshNotes(c review.Change) {
	b.comments = b.notes.MatchingView(c, b.detail)
	b.starts = review.IndexNoteStarts(b.comments)
	inline, outside := review.SplitDiffNotes(b.lines, b.comments)
	b.inline = inline
	b.outside = nil
	if len(outside) > 0 {
		b.outside = make(map[string]bool, len(outside))
	}
	for _, n := range outside {
		b.outside[n.Filename()] = true
	}
}

func (b *browser) visibleNotes() []review.Note {
	if b.view == diffScreen && len(b.outside) > 0 {
		return b.inline
	}
	return b.comments
}

func (b *browser) moveFile(step int) error {
	skipped := 0
	for i := b.group().first + b.pos[fileScreen].index + step; i >= 0 && i < len(b.visible); i += step {
		err := b.openFile(b.visible[i])
		if errors.Is(err, review.ErrChanged) {
			skipped++
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	b.reportSkippedFiles(skipped)
	return nil
}

// Match cursors by source line on the visible side. For diff headers and
// removed lines in a modification, open the nearest row with working text.
func (b *browser) toggleFile() {
	if b.file().Status == "=" {
		b.status = "Unchanged file"
		return
	}
	diff, source := &b.pos[diffScreen], &b.pos[sourceScreen]
	fromDiff := b.view == diffScreen
	if fromDiff {
		b.view = sourceScreen
	} else {
		b.view = diffScreen
	}
	if fromDiff && b.linkedDiff == diff.index || !fromDiff && b.linkedSource == source.index {
		return
	}
	deleted := b.file().Status == "D"
	best := math.MaxInt
	for i, row := range b.lines {
		line := row.New
		if deleted {
			line = row.Old
		}
		if line < 1 || line > len(b.source) {
			continue
		}
		at, target := line-1, source.index
		if fromDiff {
			at, target = i, diff.index
		}
		distance := max(at, target) - min(at, target)
		if distance > best || (distance == best && !fromDiff) {
			continue
		}
		best = distance
		if fromDiff {
			source.index = line - 1
		} else {
			diff.index = i
		}
		if best == 0 {
			break
		}
	}
	if best != math.MaxInt {
		b.pos[b.view].center = true
	}
	b.linkedDiff, b.linkedSource = diff.index, source.index
}

func (b *browser) diffNoteRow(n review.Note) int {
	return slices.IndexFunc(b.lines, func(row review.Row) bool {
		return n.Start > 0 && row.Number(n.Old) == n.Start
	})
}

func (b *browser) jumpToNote(n review.Note) {
	view := diffScreen
	var start int
	if b.view == sourceScreen || n.Source != "" {
		start, _ = n.SideRange(b.file().Status == "D")
	}
	var row int
	if start > 0 {
		view, row = sourceScreen, start-1
	} else {
		row = b.diffNoteRow(n)
	}
	if view == sourceScreen && (row < 0 || row >= len(b.source)) {
		b.status = "This line is outside the full file"
		return
	}
	if row < 0 {
		b.status = "This line is outside the displayed hunks"
		return
	}
	if b.view != view || b.pos[view].index != row {
		b.pos[view].jump(row)
	}
	b.openedNote = n.Filename()
	b.linkedDiff, b.linkedSource = -1, -1
	b.view = view
}

func (b *browser) cursorNote() int {
	if (b.view != diffScreen && b.view != sourceScreen) || b.count() == 0 {
		return -1
	}
	i := b.pos[b.view].index
	notes := b.notesAt(i)
	if len(notes) == 0 {
		notes = b.notesCovering(b.lineNumbers(i))
	}
	if len(notes) == 0 {
		return -1
	}
	selected := notes[0]
	for _, n := range notes {
		if n.Filename() == b.openedNote {
			selected = n
			break
		}
	}
	return slices.Index(b.notes.Notes, selected)
}

func (b *browser) openNoteList(file, selected int, chooser *noteChooser) error {
	list, err := b.notes.List(b.ctx, b.review, b.files, b.module)
	if err != nil {
		return err
	}
	b.allNotes, b.otherNotes = list.Current, list.OtherDiffs
	b.earlierSources = slices.ContainsFunc(b.otherNotes, func(n review.Note) bool { return n.Source != "" })
	b.pos[otherNotesScreen] = cursor{}
	b.chooser = chooser
	b.listOrigin, b.view = b.view, noteScreen
	b.setNoteScope(file, selected)
	b.status = b.notes.Warning()
	b.reportSkippedFiles(list.ChangedFiles)
	return nil
}

func (b *browser) noteMatchesFilter(n review.Note) bool {
	if c := b.chooser; c != nil {
		if c.outside {
			return b.outside[n.Filename()]
		}
		return n.Covers(c.line.Old, c.line.New) && (b.listOrigin != diffScreen || !b.outside[n.Filename()])
	}
	if b.noteHumanOnly && n.Tool != "" {
		return false
	}
	switch b.noteStatus {
	case notesOpen:
		return !n.Resolved
	case notesResolved:
		return n.Resolved
	default:
		return true
	}
}

func (b *browser) setNoteScope(file, selected int) {
	b.noteFile = file
	scoped := b.allNotes
	if file >= 0 {
		// Each file occupies a contiguous section of the review-wide list.
		first := sort.Search(len(b.allNotes), func(i int) bool { return b.allNotes[i].File >= file })
		end := sort.Search(len(b.allNotes), func(i int) bool { return b.allNotes[i].File > file })
		scoped = b.allNotes[first:end]
	}
	if b.chooser == nil && b.noteStatus == notesAll && !b.noteHumanOnly {
		b.shownNotes = scoped
	} else {
		b.shownNotes = make([]review.NoteIndex, 0, len(scoped))
		for _, item := range scoped {
			if b.noteMatchesFilter(b.notes.Notes[item.Note]) {
				b.shownNotes = append(b.shownNotes, item)
			}
		}
	}
	b.pos[noteScreen] = cursor{}
	for i, item := range b.shownNotes {
		if item.Note == selected {
			b.pos[noteScreen].jump(i)
			return
		}
	}
}

func (b *browser) selectedNote() review.NoteIndex {
	return b.shownNotes[b.pos[noteScreen].index]
}

func (b *browser) scopeFile() int {
	if b.listOrigin != moduleScreen {
		return b.fileIndex()
	}
	if len(b.shownNotes) > 0 {
		return b.selectedNote().File
	}
	return -1
}

func (b *browser) toggleNoteScope() {
	b.chooser = nil
	selected := -1
	if len(b.shownNotes) > 0 {
		selected = b.selectedNote().Note
	}
	file := -1
	if b.noteFile < 0 {
		file = b.scopeFile()
	}
	b.setNoteScope(file, selected)
}

func (b *browser) openSelectedNote() error {
	if len(b.shownNotes) == 0 {
		return nil
	}
	item := b.selectedNote()
	if err := b.openFile(item.File); err != nil {
		return err
	}
	b.jumpToNote(b.notes.Notes[item.Note])
	return nil
}

func (b *browser) chooseFromNotes(key string) error {
	selected := b.cursorNote()
	old, current := b.lineNumbers(b.pos[b.view].index)
	if err := b.openNoteList(b.fileIndex(), selected, &noteChooser{line: review.Row{Old: old, New: current}}); err != nil {
		return err
	}
	if len(b.shownNotes) > 0 && b.selectedNote().Note == selected {
		if b.status != "" {
			b.status += "   ·   "
		}
		b.status += "Multiple notes on this line   ·   Select a note and press " + key
	}
	return nil
}

func (b *browser) chooseNote(key string) error {
	var selected review.Note
	switch b.view {
	case noteScreen:
		if len(b.shownNotes) == 0 {
			b.status = "No notes in this list"
			return nil
		}
		selected = b.notes.Notes[b.selectedNote().Note]
	case diffScreen, sourceScreen:
		if b.count() == 0 {
			b.status = "No notes in this view"
			return nil
		}
		notes := b.notesCovering(b.lineNumbers(b.pos[b.view].index))
		if len(notes) == 0 {
			b.status = "No note on this line   ·   Shift+↓ for the next note"
			return nil
		}
		if len(notes) > 1 {
			return b.chooseFromNotes(key)
		}
		selected = notes[0]
	default:
		return nil
	}
	switch key {
	case "d":
		b.deleting = &selected
	case "x":
		return b.toggleResolved(selected)
	default:
		b.original = &selected
		b.startInput(selected.String(), selected)
	}
	return nil
}

func (b *browser) toggleResolved(n review.Note) error {
	resolved := !n.Resolved
	if err := b.notes.SetResolved(n, resolved); err != nil {
		return err
	}
	if b.view != noteScreen || b.listOrigin == sourceScreen || b.listOrigin == diffScreen {
		b.refreshNotes(b.file())
	}
	if b.view == noteScreen && b.chooser == nil && b.noteStatus != notesAll {
		// Changing status removes the selected note from this filter.
		pos := b.pos[noteScreen]
		b.setNoteScope(b.noteFile, -1)
		pos.index = max(0, min(pos.index, len(b.shownNotes)-1))
		pos.offset = min(pos.offset, pos.index)
		b.pos[noteScreen] = pos
	}
	if resolved {
		b.status = "Note resolved"
	} else {
		b.status = "Note reopened"
	}
	return nil
}

func noteRangesOverlap(a, b review.Note) bool {
	for _, old := range [...]bool{false, true} {
		start, end := a.SideRange(old)
		from, to := b.SideRange(old)
		if start > 0 && from > 0 && start <= to && end >= from {
			return true
		}
	}
	return false
}

func (b *browser) copySelection() error {
	var span review.Note
	var comments []review.Note
	rows := b.lines
	source := b.source
	switch b.view {
	case noteScreen:
		if len(b.shownNotes) == 0 {
			b.status = "No notes to copy"
			return nil
		}
		item := b.selectedNote()
		span = b.notes.Notes[item.Note]
		v, err := b.review.CachedFile(b.ctx, b.files[item.File])
		if err != nil {
			return err
		}
		rows = review.Rows(v.Patch)
		if span.Source != "" {
			source = strings.Split(strings.TrimSuffix(v.Source, "\n"), "\n")
		}
		comments = []review.Note{span}
	case diffScreen, sourceScreen:
		if b.count() == 0 {
			b.status = "No lines to copy"
			return nil
		}
		i := b.pos[b.view].index
		oldLine, newLine := b.lineNumbers(i)
		span = b.draftRange()
		if span.Start == 0 {
			return b.copyLines([]string{rows[i].Text}, nil)
		}
		if b.selection.anchor != 0 {
			for _, n := range b.visibleNotes() {
				if noteRangesOverlap(n, span) {
					comments = append(comments, n)
				}
			}
		} else {
			comments = b.notesCovering(oldLine, newLine)
			if len(comments) > 1 {
				return b.chooseFromNotes("c")
			}
			if len(comments) == 1 {
				span = comments[0]
			}
		}
	default:
		return nil
	}

	// Copy a mixed note in patch order, including shared context just once.
	var lines []string
	if span.OtherStart != 0 {
		for _, row := range rows {
			if span.Covers(row.Old, row.New) {
				lines = append(lines, row.Text)
			}
		}
		if len(lines) == 0 {
			return fmt.Errorf("source lines %s are unavailable", span.Location())
		}
		return b.copyLines(lines, comments)
	}
	fullRange := (b.view == sourceScreen || span.Source != "") && span.Start > 0 && span.End <= len(source)
	if fullRange {
		lines = make([]string, span.End-span.Start+1)
	}
	for _, row := range rows {
		if line := row.Number(span.Old); line > 0 && line >= span.Start && line <= span.End {
			if fullRange {
				lines[line-span.Start] = row.Text
			} else {
				lines = append(lines, row.Text)
			}
		}
	}
	if fullRange {
		for i, line := range lines {
			if line == "" { // outside a diff hunk
				lines[i] = " " + source[span.Start-1+i]
			}
		}
	}
	if len(lines) == 0 || len(lines) != span.End-span.Start+1 {
		return fmt.Errorf("source lines %s are unavailable", span.Location())
	}
	return b.copyLines(lines, comments)
}

func (b *browser) copyLines(lines []string, notes []review.Note) error {
	var text strings.Builder
	for _, line := range lines {
		text.WriteString(line)
		text.WriteByte('\n')
	}
	for _, n := range notes {
		for line := range n.Lines() {
			text.WriteByte('|')
			if line != "" {
				text.WriteByte(' ')
				text.WriteString(line)
			}
			text.WriteByte('\n')
		}
	}
	if err := b.copyText(text.String()); err != nil {
		return fmt.Errorf("copy failed: %w", err)
	}
	b.status = "Copied to clipboard"
	return nil
}

func (b *browser) deleteNote(n review.Note) error {
	if err := b.notes.Delete(n); err != nil {
		return err
	}
	if b.view == noteScreen {
		item := b.selectedNote()
		pos := b.pos[noteScreen]
		// List entries index the notebook slice. Removing a record shifts
		// all higher indices, including records outside the visible scope.
		kept := b.allNotes[:0]
		for _, entry := range b.allNotes {
			if entry.Note == item.Note {
				continue
			}
			if entry.Note > item.Note {
				entry.Note--
			}
			kept = append(kept, entry)
		}
		b.allNotes = kept
		b.setNoteScope(b.noteFile, -1)
		pos.index = max(0, min(pos.index, len(b.shownNotes)-1))
		pos.offset = min(pos.offset, pos.index)
		b.pos[noteScreen] = pos
	}
	if b.view != noteScreen || b.listOrigin == sourceScreen || b.listOrigin == diffScreen {
		b.refreshNotes(b.file())
	}
	return nil
}

func (b *browser) saveInput() error {
	var file int
	if b.view == noteScreen {
		file = b.selectedNote().File
	} else {
		file = b.fileIndex()
	}
	c := b.files[file]
	v, err := b.review.CachedFile(b.ctx, c)
	if err != nil {
		return err
	}
	saved := len(b.notes.Notes)
	if b.original != nil {
		saved = slices.Index(b.notes.Notes, *b.original)
	}
	switch {
	case b.original != nil && b.original.Source != "":
		err = b.notes.EditSource(*b.original, c, v, b.input)
	case b.original != nil:
		err = b.notes.Edit(*b.original, c, v.Patch, b.input)
	case b.view == sourceScreen:
		err = b.notes.AddSource(c, v, b.input)
	default:
		err = b.notes.Add(c, v.Patch, b.input)
	}
	if err != nil {
		return err
	}
	if b.view == noteScreen {
		// Editing another file from the list leaves the original pane intact.
		if (b.listOrigin == diffScreen || b.listOrigin == sourceScreen) && file == b.fileIndex() {
			b.refreshNotes(c)
		}
		pos := b.pos[noteScreen]
		b.notes.Sort(b.allNotes)
		b.setNoteScope(b.noteFile, saved)
		if b.pos[noteScreen].index == pos.index {
			b.pos[noteScreen] = pos
		}
		b.original, b.editing, b.status = nil, false, "Note updated"
		return nil
	}
	b.refreshNotes(c)
	b.jumpToNote(b.notes.Notes[saved])
	b.status = "Note saved"
	if b.original != nil {
		b.status = "Note updated"
	}
	b.original, b.editing = nil, false
	return nil
}

// seekNote moves to the next annotated row in this file, starting after from.
func (b *browser) seekNote(from, step int) bool {
	if b.starts.Empty() {
		return false
	}
	for i := from + step; i >= 0 && i < b.count(); i += step {
		if len(b.notesAt(i)) > 0 {
			b.pos[b.view].jump(i)
			b.openedNote = ""
			b.linkedDiff, b.linkedSource = -1, -1
			return true
		}
	}
	return false
}

func (b *browser) reportSkippedFiles(count int) {
	if count == 0 {
		return
	}
	if b.status != "" {
		b.status += "   ·   "
	}
	b.status += fmt.Sprintf("Files changed on disk: %d skipped   ·   Reopen to refresh", count)
}

func noteBoundary(step int) string {
	if step < 0 {
		return "No previous note"
	}
	return "No next note"
}

func (b *browser) moveNote(step int) error {
	if b.seekNote(b.pos[b.view].index, step) {
		return nil
	}
	if len(b.notes.Notes) == 0 {
		b.status = "No notes in this review"
		return nil
	}
	paths := make(map[string]bool)
	for _, n := range b.notes.Notes {
		paths[n.Path] = true
	}
	skipped := 0
	var outsideAhead bool
	for index := b.fileIndex() + step; index >= 0 && index < len(b.files); index += step {
		if !paths[b.files[index].Path] {
			continue
		}
		// Keep the current file and cursors intact until a matching note
		// is found. A saved note may belong to an older diff for this path.
		next := *b
		err := next.openFile(index)
		if errors.Is(err, review.ErrChanged) {
			skipped++
			continue
		}
		if err != nil {
			return err
		}
		from := -1
		if step < 0 {
			from = next.count()
		}
		if next.seekNote(from, step) {
			*b = next
			b.reportSkippedFiles(skipped)
			return nil
		}
		if next.view == diffScreen && len(next.outside) > 0 {
			outsideAhead = true
		}
	}
	b.status = noteBoundary(step)
	switch {
	case b.view == sourceScreen && b.file().Status == "=":
		b.status += "   ·   n for all notes"
	case b.view == sourceScreen:
		b.status += " in full-file view   ·   f for the diff"
	case len(b.outside) > 0:
		b.status += " in diff view   ·   o for notes outside this diff"
	case outsideAhead:
		b.status += " in diff view   ·   n for all notes"
	}
	b.reportSkippedFiles(skipped)
	return nil
}

func (b *browser) startInput(s string, anchor review.Note) {
	b.editing, b.input, b.inputPos = true, s, len(s)
	b.inputColumn = -1
	b.inputView = b.pos[b.view]
	b.inputTop = -math.MaxInt
	b.inputRange = anchor
	if anchor.Start > 0 {
		switch b.view {
		case diffScreen:
			if i := b.diffNoteRow(anchor); i >= 0 {
				b.inputView.index = i
			}
		case sourceScreen:
			start, _ := anchor.SideRange(b.file().Status == "D")
			b.inputView.index = start - 1
		}
	}
	if b.inputView.index != b.pos[b.view].index {
		b.inputView.shift = 0
	}
}

func (b *browser) addNote() {
	if b.count() == 0 {
		b.status = "No line to annotate"
		return
	}
	n := b.draftRange()
	var input string
	if n.Start > 0 {
		input = n.Location() + ": "
	}
	b.selection = lineSelection{}
	b.original = nil
	b.startInput(input, n)
}

// Context rows prefer the working side, or the anchor's side during selection.
func (b *browser) draftRange() review.Note {
	i := b.pos[b.view].index
	old, current := b.lineNumbers(i)
	if b.selection.anchor == 0 {
		line := current
		if current == 0 {
			line = old
		}
		return review.Note{Old: current == 0, Start: line, End: line}
	}
	first := b.selection.anchor - 1
	if b.view == sourceScreen {
		return review.Note{Old: b.selection.old, Start: min(first, i) + 1, End: max(first, i) + 1}
	}
	lastOld := current == 0 || old != 0 && b.selection.old
	n, _ := review.DiffRange(b.lines, first, i, b.selection.old, lastOld)
	return n
}

func (b *browser) selectLines(step int) {
	if b.count() == 0 {
		b.status = "No line to select"
		return
	}
	p := &b.pos[b.view]
	if b.selection.anchor == 0 {
		n := b.draftRange()
		if n.Start == 0 {
			b.status = "Move to a numbered line to select a range"
			return
		}
		b.selection = lineSelection{anchor: p.index + 1, old: n.Old}
	}
	if step == 0 {
		return
	}
	if b.view == sourceScreen {
		p.index = max(0, min(p.index+step, len(b.source)-1))
		return
	}
	for i := p.index + step; i >= 0 && i < len(b.lines); i += step {
		row := b.lines[i]
		if strings.HasPrefix(row.Text, "@@ ") {
			break
		}
		if row.Old > 0 || row.New > 0 {
			p.index = i
			return
		}
	}
	b.status = "Selection stops at the edge of this hunk"
}

func (b *browser) pasteNote(text string) bool {
	if !b.editing || text == "" {
		return false
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	b.input = b.input[:b.inputPos] + text + b.input[b.inputPos:]
	b.inputPos += len(text)
	b.inputColumn = -1
	b.status = ""
	return true
}

func (b *browser) handleInputKey(k string) {
	if k == "up" || k == "down" {
		b.moveInput(k)
		return
	}
	b.inputColumn = -1
	left, right := b.input[:b.inputPos], b.input[b.inputPos:]
	_, prev := utf8.DecodeLastRuneInString(left)
	_, next := utf8.DecodeRuneInString(right)
	switch k {
	case "newline":
		b.pasteNote("\n")
	case "left":
		b.inputPos -= prev
	case "right":
		b.inputPos += next
	case "home", "\x01": // Home or Ctrl-A
		b.inputPos = 0
	case "end", "\x05": // End or Ctrl-E
		b.inputPos = len(b.input)
	case "\x7f", "\b":
		b.inputPos -= prev
		b.input = left[:b.inputPos] + right
	case "delete", "\x04": // Delete or Ctrl-D
		b.input = left + right[next:]
	case "\x15": // Ctrl-U
		b.input, b.inputPos = "", 0
	default:
		r, size := utf8.DecodeRuneInString(k)
		if size == len(k) && unicode.IsGraphic(r) && size > 0 {
			b.input = left + k + right
			b.inputPos += size
		}
	}
}

// The label is displayed before the line number, after an optional "old ".
func noteInputLabel(input string) (at int, label string) {
	location := strings.TrimLeftFunc(input, unicode.IsSpace)
	if rest, old := strings.CutPrefix(location, "old "); old {
		location = strings.TrimLeftFunc(rest, unicode.IsSpace)
	}
	rest := strings.TrimLeft(location, "0123456789")
	if location != "" && len(rest) == len(location) {
		return 0, ""
	}
	label = "line "
	rest = strings.TrimLeft(rest, " \t")
	dash, size := utf8.DecodeRuneInString(rest)
	if dash == '–' || dash == '-' && !strings.HasPrefix(rest, "->") {
		label = "lines "
		end := strings.TrimLeft(rest[size:], " \t")
		rest = strings.TrimLeft(strings.TrimLeft(end, "0123456789"), " \t")
	}
	if strings.HasPrefix(rest, "→") || strings.HasPrefix(rest, "->") {
		return 0, "" // The mixed range already labels both sides.
	}
	return len(input) - len(location), label
}

func labeledNoteInput(input string, pos int) (string, int) {
	at, label := noteInputLabel(input)
	if pos >= at {
		pos += len(label)
	}
	return input[:at] + label + input[at:], pos
}

// Give leading combining marks a cell of their own beside the editor gutter.
func withMarkBase(text string) string {
	if first, _ := utf8.DecodeRuneInString(text); runeCells(first) == 0 {
		return "◌" + text
	}
	return text
}

// The terminal cursor is hidden while browsing, so draw the draft's caret.
func inputCaret(input string, pos, cols, column int) string {
	if cols <= 0 {
		return ""
	}
	left := display.Source(input[:pos])
	right := display.Source(input[pos:]) + " "
	caret, n := utf8.DecodeRuneInString(right)
	glyph := right[:n]
	if runeCells(caret) == 0 && textCells(left) == 0 {
		// Paint the base even when the caret is on a later mark of the run.
		glyph = withMarkBase(left + glyph)
		caret, left = '◌', ""
	}
	left = withMarkBase(left)
	used := tabTextCells(left, column)
	w := tabRuneCells(caret, column+used)
	afterCaret := ""
	if caret == '\t' {
		// HT moves the terminal cursor without painting a caret cell.
		glyph = " "
		if w > 1 && w <= cols {
			afterCaret = "\t"
		}
		w = min(cols, w)
	}
	if w > cols {
		return ""
	}
	room := cols - w
	if used > room {
		if strings.Contains(left, "\t") {
			left, used = panTabs(left, column, used-room+1, room, column)
		} else {
			left = tailCells(left, room)
			used = textCells(left)
		}
	}
	if w == 0 && left == "" {
		return "" // The caret's base rune is wider than the available space.
	}
	return left + "\x1b[4;7m" + glyph + "\x1b[24;27m" + afterCaret + clipTextAt(right[n:], room-used, column+used+w)
}

// A row starts at a byte boundary in the labeled draft. Explicit newlines
// end a row without being rendered, while soft wraps consume no input.
type draftLayout struct {
	text   string
	pos    int
	starts []int
	row    int
	gutter string
}

func (b *browser) layoutInput() draftLayout {
	text, pos := labeledNoteInput(b.input, b.inputPos)
	d := draftLayout{text: text, pos: pos, starts: make([]int, 1, 1+strings.Count(text, "\n"))}
	if b.cols >= 4 {
		d.gutter = notePrefix
	}
	// Leave room for the gutter and the caret after the last character.
	column := textCells(d.gutter)
	cols := max(1, b.cols-column-1)
	cells := 0
	for i := 0; i < len(text); {
		if text[i] == '\n' {
			i++
			d.starts = append(d.starts, i)
			cells = 0
			continue
		}
		width, size := draftRune(text[i:], column, cells)
		if cells > 0 && width > 0 && cells+width > cols {
			d.starts = append(d.starts, i)
			cells = 0
			width, _ = draftRune(text[i:], column, cells)
		}
		i += size
		cells += width
	}
	d.row = sort.Search(len(d.starts), func(i int) bool { return d.starts[i] > pos }) - 1
	return d
}

// Measure a draft rune as it will appear in the editor.
func draftRune(s string, column, cells int) (width, size int) {
	if s[0] >= ' ' && s[0] <= '~' {
		return 1, 1
	}
	r, size := utf8.DecodeRuneInString(s)
	switch {
	case r == '\t':
		return tabRuneCells(r, column+cells), size
	case r == utf8.RuneError && size == 1:
		return 6, size // ⟦0xFF⟧
	case display.Escaped(r):
		width = 8 // ⟦U+0000⟧, with extra digits for supplementary code points
		for n := r >> 16; n > 0; n >>= 4 {
			width++
		}
		return width, size
	}
	width = runeCells(r)
	if cells == 0 {
		width = max(1, width) // withMarkBase supplies a base at the start of the row.
	}
	return width, size
}

func (d draftLayout) line(i int) string {
	end := len(d.text)
	if i+1 < len(d.starts) {
		end = d.starts[i+1]
	}
	return strings.TrimSuffix(d.text[d.starts[i]:end], "\n")
}

func (b *browser) moveInput(key string) {
	d := b.layoutInput()
	i := d.row + 1
	if key == "up" {
		i = d.row - 1
	}
	if i < 0 || i >= len(d.starts) {
		return
	}
	column := textCells(d.gutter)
	if b.inputColumn < 0 {
		b.inputColumn = tabTextCells(withMarkBase(display.Source(d.text[d.starts[d.row]:d.pos])), column)
	}
	line := d.line(i)
	pos, cells := 0, 0
	for pos < len(line) {
		width, size := draftRune(line[pos:], column, cells)
		if cells+width > b.inputColumn {
			break
		}
		if i+1 < len(d.starts) && d.starts[i]+pos+size == d.starts[i+1] {
			break // The end of a soft wrap belongs to the next row.
		}
		pos += size
		cells += width
	}
	pos += d.starts[i]
	at, label := noteInputLabel(b.input)
	b.inputPos = pos - min(max(0, pos-at), len(label))
}

func (d draftLayout) rows(first, height, cols int) []string {
	const activeLine = "\x1b[38;5;235;48;5;153m\x1b[K" // dark text on pale blue to the right margin
	column := textCells(d.gutter)
	width := max(0, cols-column)
	end := min(first+height, len(d.starts))
	rows := make([]string, 0, end-first)
	for i := first; i < end; i++ {
		line := d.line(i)
		if i == d.row {
			rows = append(rows, d.gutter+activeLine+inputCaret(line, d.pos-d.starts[i], width, column))
		} else {
			rows = append(rows, d.gutter+"\x1b[39m"+clipTextAt(withMarkBase(display.Source(line)), width, column))
		}
	}
	return rows
}

// key consumes a terminal key. Named keys are multi-character strings, whereas
// typed text arrives one rune at a time, including while editing a note.
func (b *browser) key(k string, page int) (quit bool) {
	if k == "newline" && !b.editing {
		return false
	}
	if k == "\x03" || k == "\x04" && !b.editing && b.deleting == nil {
		return true
	}
	b.status = ""
	if b.providers != nil {
		return b.providerKey(k)
	}
	if b.deleting != nil {
		switch k {
		case "y", "Y":
			err := b.deleteNote(*b.deleting)
			b.deleting = nil
			b.status = "Note deleted"
			if err != nil {
				b.status = err.Error()
			}
		case "n", "N", "escape":
			b.deleting = nil
			b.status = "Deletion canceled"
		}
		return false
	}
	if b.editing {
		switch k {
		case "escape":
			b.original, b.editing = nil, false
		case "\n", "\r":
			if err := b.saveInput(); err != nil {
				b.status = err.Error()
			}
		default:
			b.handleInputKey(k)
		}
		return false
	}
	p := &b.pos[b.view]
	if b.selection.anchor != 0 {
		switch k {
		case "j", "down":
			k = "J"
		case "k", "up":
			k = "K"
		case "escape", "v", "V":
			b.selection = lineSelection{}
			return false
		case "a", "c", "J", "K", "altDown", "altUp", "<", ">":
			// These act on the selection or pan without moving it.
		default:
			b.selection = lineSelection{}
		}
	}
	if k == "escape" && b.ai != nil && !b.view.historical() {
		b.ai.cancel()
		return false
	}
	var err error
	switch k {
	case "q":
		return true
	case "A":
		if b.view == moduleScreen && (b.allFiles || len(b.visible) < len(b.files)) {
			b.setFileScope(!b.allFiles)
		}
	case "r":
		if b.view == fileScreen || b.view == diffScreen || b.view == sourceScreen {
			b.chooseProvider()
		}
	case "up", "k":
		p.index--
	case "down", "j":
		p.index++
	case "v", "V", "J", "K", "altDown", "altUp":
		if b.view == diffScreen || b.view == sourceScreen {
			switch k {
			case "J", "altDown":
				b.selectLines(1)
			case "K", "altUp":
				b.selectLines(-1)
			default:
				b.selectLines(0)
			}
		}
	case "pageUp":
		p.index -= page
	case "pageDown":
		p.index += page
	case "home", "g":
		p.index = 0
	case "end", "G":
		p.index = b.count() - 1
	case "right", "l", "\r", "\n":
		switch b.view {
		case moduleScreen:
			if len(b.groups) > 0 {
				b.view, b.pos[fileScreen] = fileScreen, cursor{}
			}
		case fileScreen:
			err = b.openFile(b.fileIndex())
		case noteScreen:
			err = b.openSelectedNote()
		case otherNotesScreen:
			if len(b.otherNotes) > 0 {
				b.otherNoteRows = b.inspectOtherNote(b.cols)
				b.view, b.pos[otherNoteScreen] = otherNoteScreen, cursor{}
			}
		}
	case "escape", "left", "h":
		switch b.view {
		case fileScreen:
			b.view = moduleScreen
		case diffScreen, sourceScreen:
			b.view = fileScreen
		case noteScreen:
			b.view = b.listOrigin
		case otherNotesScreen:
			b.view = noteScreen
		case otherNoteScreen:
			b.view = otherNotesScreen
		}
	case "f":
		if b.view == diffScreen || b.view == sourceScreen {
			b.toggleFile()
		}
	case "[", "]":
		if b.view == diffScreen || b.view == sourceScreen {
			delta := 1
			if k == "[" {
				delta = -1
			}
			err = b.moveFile(delta)
		}
	case "shiftUp", "shiftDown":
		step := 1
		if k == "shiftUp" {
			step = -1
		}
		if b.view == diffScreen || b.view == sourceScreen {
			err = b.moveNote(step)
		} else if b.view == noteScreen && b.count() > 0 {
			if index := p.index + step; index >= 0 && index < b.count() {
				p.jump(index)
			} else {
				b.status = noteBoundary(step)
			}
		}
	case "<", ">":
		if b.count() > 0 {
			var step, limit int
			if b.view == moduleScreen {
				_, step, limit = b.moduleRow(p.index)
			} else {
				prefix, content, _ := b.row(p.index)
				width := contentWidth(b.cols, prefix)
				step = max(1, min(16, width-3))
				content, column := b.rowText(p.index, content)
				if cells := tabTextCells(content, column); width > 0 && cells > width {
					limit = cells - max(1, width-1)
				}
			}
			if k == "<" {
				p.shift = max(0, p.shift-step)
			} else {
				p.shift = max(p.shift, min(p.shift+step, limit))
			}
		}
	case "a":
		if b.view == diffScreen || b.view == sourceScreen {
			b.addNote()
		}
	case "e", "d", "x":
		err = b.chooseNote(k)
	case "c":
		err = b.copySelection()
	case "n":
		switch b.view {
		case otherNoteScreen:
			b.view = otherNotesScreen
		case otherNotesScreen:
			b.view = noteScreen
		case noteScreen:
			b.view = b.listOrigin
		default:
			err = b.openNoteList(-1, b.cursorNote(), nil)
		}
	case "o":
		if b.view == diffScreen && len(b.outside) > 0 {
			err = b.openNoteList(b.fileIndex(), -1, &noteChooser{outside: true})
		} else if b.view == noteScreen && b.noteFile < 0 && b.chooser == nil && len(b.otherNotes) > 0 {
			b.view = otherNotesScreen
		}
	case "\t":
		if b.view == noteScreen {
			b.toggleNoteScope()
		}
	case "s", "H":
		if b.view == noteScreen && b.chooser == nil {
			selected := -1
			if len(b.shownNotes) > 0 {
				selected = b.selectedNote().Note
			}
			if k == "s" {
				b.noteStatus = (b.noteStatus + 1) % (notesResolved + 1)
			} else {
				b.noteHumanOnly = !b.noteHumanOnly
			}
			b.setNoteScope(b.noteFile, selected)
		}
	}
	if err != nil {
		b.status = err.Error()
	}
	b.pos[b.view].index = max(0, min(b.pos[b.view].index, b.count()-1))
	return false
}

func lineNumber(n int) string {
	if n == 0 {
		return "     "
	}
	return fmt.Sprintf("%5d", n)
}

func notePreview(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", " ↵ ")
}

// inspectOtherNote renders only the saved record. Its line range belongs to
// the original patch, including when a file with the same path exists today.
func (b *browser) inspectOtherNote(cols int) []string {
	n := b.otherNotes[b.pos[otherNotesScreen].index]
	side := "working"
	if n.Old {
		side = "base"
	}
	location := fmt.Sprintf("Original %s line %d", side, n.Start)
	if n.Start != n.End {
		location = fmt.Sprintf("Original %s lines %d–%d", side, n.Start, n.End)
	}
	if n.OtherStart > 0 {
		location = "Original " + n.Location()
	}
	state := "Open"
	if n.Resolved {
		state = "Resolved"
	}
	author := n.ToolLabel()
	if author == "" {
		author = "Human"
	}
	identity := "Original diff SHA-256  " + display.Text(n.Patch)
	if n.Source != "" {
		identity = "Original file SHA-256  " + display.Text(n.Source)
	}
	rows := []string{
		display.Text(review.VendorRelative(n.Path)),
		location + " · " + state + " · " + display.Text(author),
		identity,
		"",
	}
	for paragraph := range strings.SplitSeq(strings.ReplaceAll(n.DisplayComment(), "\r\n", "\n"), "\n") {
		text := display.Source(paragraph)
		for {
			line, rest := wrapNoteLine(text, max(1, cols-3))
			rows = append(rows, line)
			if rest == "" {
				break
			}
			text = rest
		}
	}
	return rows
}

// Numbered patch lines begin with a diff marker before source column zero.
func (b *browser) rowText(i int, content string) (text string, column int) {
	switch b.view {
	case diffScreen:
		if r := b.lines[i]; r.Old != 0 || r.New != 0 {
			return display.Source(content), -1
		}
		return display.Source(content), 0
	case sourceScreen, noteScreen:
		return display.Source(content), 0
	case otherNoteScreen:
		return content, textCells(notePrefix) // match the tab stops used by wrapNoteLine
	}
	return display.Text(content), 0
}

func (b *browser) sourceNumberWidth() int {
	return max(4, len(strconv.Itoa(len(b.source))))
}

func (b *browser) row(i int) (prefix, content, color string) {
	switch b.view {
	case moduleScreen:
		text, _, _ := b.moduleRow(i)
		return "", text, ""
	case fileScreen:
		c := b.files[b.visible[b.group().first+i]]
		path := review.VendorRelative(c.Path)
		path = strings.TrimPrefix(path, c.Module+"/")
		return c.Status + "  ", path, ""
	case noteScreen:
		return "   ", notePreview(b.notes.Notes[b.shownNotes[i].Note].DisplayString()), ""
	case otherNotesScreen:
		n := b.otherNotes[i]
		prefix := "Other diff · "
		if n.Source != "" {
			prefix = "Earlier file version · "
		}
		return prefix, review.VendorRelative(n.Path) + " · " + notePreview(n.DisplayString()), ""
	case otherNoteScreen:
		return "  ", b.otherNoteRows[i], ""
	default:
		oldLine, newLine := b.lineNumbers(i)
		gutter := b.noteGutter(oldLine, newLine)
		if b.view == sourceScreen {
			return fmt.Sprintf("%s%*d│ ", gutter, b.sourceNumberWidth(), i+1), b.source[i], ""
		}
		row := b.lines[i]
		switch {
		case row.New > 0 && row.Old == 0:
			color = "\x1b[32m"
		case row.Old > 0 && row.New == 0:
			color = "\x1b[31m"
		case strings.HasPrefix(row.Text, "@@"):
			color = "\x1b[36m"
		}
		return gutter + lineNumber(row.Old) + " " + lineNumber(row.New) + "│ ", row.Text, color
	}
}

func (b *browser) lineNumbers(i int) (oldLine, newLine int) {
	switch b.view {
	case diffScreen:
		return b.lines[i].Old, b.lines[i].New
	case sourceScreen:
		if b.file().Status == "D" {
			return i + 1, 0
		}
		return 0, i + 1
	default:
		return 0, 0
	}
}

func (b *browser) notesAt(i int) []review.Note {
	if b.view == sourceScreen {
		return b.starts.AtSource(i+1, b.file().Status == "D")
	}
	return b.starts.At(b.lineNumbers(i))
}

func (b *browser) notesCovering(oldLine, newLine int) []review.Note {
	var covered []review.Note
	for _, n := range b.visibleNotes() {
		if n.Covers(oldLine, newLine) {
			covered = append(covered, n)
		}
	}
	return covered
}

func (b *browser) noteGutter(oldLine, newLine int) string {
	if b.editing && b.inputRange.Covers(oldLine, newLine) {
		return noteRule
	}
	for _, n := range b.visibleNotes() {
		if n.Covers(oldLine, newLine) {
			return noteRule
		}
	}
	return " "
}

const (
	noteRule   = "│"
	notePrefix = " " + noteRule + " "
)

// Break at a word boundary when possible, or within a word wider than the pane.
func wrapNoteLine(s string, width int) (line, rest string) {
	column := textCells(notePrefix)
	indent := len(s) - len(strings.TrimLeft(s, " "))
	first, _ := utf8.DecodeRuneInString(s[indent:])
	if indent+tabRuneCells(first, column+indent) > width {
		s, indent = s[indent:], 0
	}
	space, cells := 0, 0
	for i, r := range s {
		cells += tabRuneCells(r, column+cells)
		if cells > width && i > 0 {
			if r != ' ' && space > 0 {
				i = space
			}
			return strings.TrimRight(s[:i], " "), strings.TrimLeft(s[i:], " ")
		}
		if r == ' ' && i >= indent {
			space = i + 1
		}
	}
	return s, ""
}

// inlineNotes returns at most limit display rows above a source or diff row.
// These rows consume terminal space but never become cursor positions.
func (b *browser) inlineNotes(i, cols, limit int) []string {
	if b.starts.Empty() || limit <= 0 {
		return nil
	}
	return wrapNotes(b.notesAt(i), cols, limit)
}

func wrapNotes(notes []review.Note, cols, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var lines []string
	for line := range wrappedNoteRows(notes, cols) {
		lines = append(lines, line)
		if len(lines) == limit {
			break
		}
	}
	return lines
}

func wrappedNoteRows(notes []review.Note, cols int) iter.Seq[string] {
	return func(yield func(string) bool) {
		width := max(1, cols-textCells(notePrefix))
		for _, n := range notes {
			for raw := range n.Lines() {
				paragraph := display.Source(raw)
				for {
					line, rest := wrapNoteLine(paragraph, width)
					if !yield(clipText(strings.TrimRight(notePrefix+line, " "), cols)) {
						return
					}
					if rest == "" {
						break
					}
					paragraph = rest
				}
			}
		}
	}
}

// Only the final screenful of a preceding annotation can appear above the caret.
func lastNoteRows(notes []review.Note, cols, limit int) []string {
	if limit == 0 || len(notes) == 0 {
		return nil
	}
	var rows []string
	next := 0
	for line := range wrappedNoteRows(notes, cols) {
		if len(rows) < limit {
			rows = append(rows, line)
		} else {
			rows[next] = line
			next = (next + 1) % limit
		}
	}
	if next > 0 {
		return slices.Concat(rows[next:], rows[:next])
	}
	return rows
}

// Keep the top of the document steady until the caret crosses an edge.
// A negative top leaves room for notes and code preceding the draft.
func (b *browser) editViewport(body int) (draft, topNotes []string) {
	d := b.layoutInput()
	p := &b.inputView
	var before, after []review.Note
	if b.view != noteScreen {
		before = b.notesAt(p.index)
		if b.original != nil {
			if i := slices.Index(before, *b.original); i >= 0 {
				before, after = before[:i], before[i+1:]
			}
		}
	}
	first := 0
	if b.inputTop == -math.MaxInt {
		first = b.pos[b.view].offset
	}
	b.inputTop = max(d.row-body+1, min(b.inputTop, d.row))

	// A shorter draft or a larger terminal can expose the end of the file.
	// Fill unused rows from above, as in the browsing viewport.
	trailing := wrapNotes(after, b.cols, body)
	spare := body + b.inputTop - len(d.starts) - len(trailing)
	if b.view != noteScreen {
		spare-- // source row at the anchor
	}
	for i := p.index + 1; spare > 0 && i < b.count(); i++ {
		if b.startsNoteFile(i) {
			spare--
		}
		spare -= 1 + len(b.inlineNotes(i, b.cols, spare-1))
	}
	b.inputTop -= max(0, spare)

	p.offset = p.index
	if room := -b.inputTop; room > 0 {
		draft = lastNoteRows(before, b.cols, room)
		room -= len(draft)
		for i := p.index - 1; room > 0 && i >= first; i-- {
			if b.startsNoteFile(i + 1) {
				if room == 1 {
					break // The sticky heading already identifies the first visible file.
				}
				room--
			}
			p.offset = i
			topNotes = lastNoteRows(b.notesAt(i), b.cols, room-1)
			room -= len(topNotes) + 1
		}
		b.inputTop += room
	}
	draft = append(draft, d.rows(max(0, b.inputTop), body-len(draft), b.cols)...)
	draft = append(draft, trailing[:min(len(trailing), body-len(draft))]...)
	return draft, topNotes
}

func (b *browser) noteListTitle(cols int) string {
	scope, action := "All files", ""
	if b.noteFile >= 0 {
		scope, action = "This file", "Tab → All files"
	}
	title := fmt.Sprintf(" Notes · %s (%d)", scope, b.count())
	var filters []string
	if b.chooser != nil {
		scope := "This line"
		if b.chooser.outside {
			scope = "Outside this diff"
		}
		title = fmt.Sprintf(" Notes · %s (%d)", scope, b.count())
	} else {
		switch b.noteStatus {
		case notesOpen:
			filters = append(filters, "Open")
		case notesResolved:
			filters = append(filters, "Resolved")
		}
		if b.noteHumanOnly {
			filters = append(filters, "Human")
		}
	}
	if len(filters) > 0 {
		title += " · " + strings.Join(filters, ", ")
	}
	if b.noteFile < 0 {
		if file := b.scopeFile(); file >= 0 {
			target := display.Text(noteScopePath(b.files, file))
			prompt := "Tab → Only "
			if textCells(title+"   "+prompt+target) > cols {
				prompt = "Tab → "
			}
			room := cols - textCells(title+"   "+prompt)
			if room > 0 {
				action = prompt + fitPath(target, room, room/2)
			}
		}
	}
	if action != "" && textCells(title+"   "+action) <= cols {
		title += "   " + action
	}
	if textCells(" vendorseal "+title) <= cols {
		title = " vendorseal " + title
	}
	return title
}

func (b *browser) startsNoteFile(i int) bool {
	return b.view == noteScreen && i > 0 && b.shownNotes[i].File != b.shownNotes[i-1].File
}

// viewportTop fits complete rows above index, including inline comments and
// file headings. A long annotation can use the budget up to its source line.
func (b *browser) viewportTop(index, first, rows, cols int) int {
	top := index
	for i := index; i >= first && rows > 0; i-- {
		height := 1 + len(b.inlineNotes(i, cols, rows))
		if i < index && b.startsNoteFile(i+1) {
			height++
		}
		if i != index && height > rows {
			break
		}
		top = i
		rows -= height
	}
	return top
}

func (b *browser) render(out io.Writer, rows, cols int) error {
	if rows <= 0 || cols <= 0 {
		return nil
	}
	if b.cols != cols {
		b.inputColumn = -1
		if b.view == otherNoteScreen {
			b.otherNoteRows = b.inspectOtherNote(cols)
			b.pos[otherNoteScreen].index = min(b.pos[otherNoteScreen].index, len(b.otherNoteRows)-1)
		}
	}
	b.cols = cols
	if b.providers != nil {
		return b.renderProviders(out, rows, cols)
	}
	const noteNavigation = "n notes  Shift+↑ prev note  Shift+↓ next note"
	var title string
	hint := "n notes   ↑↓ move   → open   ← back   q quit"
	if b.view == moduleScreen {
		hint = b.moduleHint(cols)
	}
	if b.view == fileScreen {
		title = b.group().name
		if b.file().Status != "=" {
			hint = "r AI review   " + hint
		}
	}
	if b.view == diffScreen || b.view == sourceScreen {
		title = b.file().Path
		if b.view == diffScreen {
			title += fmt.Sprintf("   ·   Inline notes %d", len(b.visibleNotes()))
		}
		hint = noteNavigation + "  c copy  a add  e edit  x resolve  d delete"
	}
	if b.view == noteScreen {
		jump := "Enter jump"
		if b.chooser != nil && b.chooser.outside {
			jump = "Enter open in Full file"
		}
		hint = "n back  " + jump + "  Shift+↑/↓ prev/next  c copy  e edit  x resolve  d delete"
		if b.noteFile < 0 && b.chooser == nil && len(b.otherNotes) > 0 {
			history := "other diffs"
			if b.earlierSources {
				history = "earlier reviews"
			}
			hint = fmt.Sprintf("o %s (%d)  ", history, len(b.otherNotes)) + hint
		}
		if b.chooser == nil {
			hint += "  s status  H human"
		}
		hint += "  <> pan  q quit"
		for textCells(hint) > cols-1 {
			end := strings.LastIndex(hint, "  ")
			if end < 0 {
				break
			}
			hint = hint[:end]
		}
	}
	var selected review.Note
	if b.selection.anchor != 0 {
		selected = b.draftRange()
		title = "Visual · " + selected.Location() + " · " + b.file().Path
		hint = "n notes   ↑↓ extend   c copy   a add note   Esc cancel"
	}
	if b.status != "" {
		if b.view == noteScreen {
			hint = "n back   " + b.status
		} else {
			hint = "n notes   " + b.status
		}
	}
	if b.ai != nil && !b.editing && b.selection.anchor == 0 && b.deleting == nil {
		detail := b.ai.file.Path
		if b.status != "" {
			detail = b.status
		}
		hint = "AI review · " + b.ai.provider + " · Esc cancel · " + detail
		if b.ai.ctx.Err() != nil {
			hint = "Canceling AI review · " + b.ai.file.Path
		}
	}
	if b.editing {
		title = "Add note"
		if b.original != nil {
			title = "Edit note"
		}
		newline := "Alt+Enter"
		if b.shiftEnter {
			newline = "Shift+Enter"
		}
		if b.view == noteScreen {
			if b.noteFile >= 0 {
				title += "   ·   This file"
			} else {
				title += "   ·   All files"
			}
		}
		title += "   " + newline + " new line   Enter save   Esc cancel"
	}
	if b.deleting != nil {
		title = "Delete note · " + review.VendorRelative(b.deleting.Path) + " · " + b.deleting.Location()
		detail := notePreview(b.deleting.Comment)
		if b.status != "" {
			detail = b.status
		}
		hint = "y delete   n/Esc cancel   " + detail
	}
	header := display.Text(" vendorseal  " + title)
	if b.view == moduleScreen {
		header = b.moduleTitle(cols)
	}
	if b.editing {
		header = " " + title
		if rows < 4 && b.status != "" {
			header = " " + display.Text(b.status)
		}
	}
	if b.view == noteScreen && !b.editing && b.deleting == nil {
		header = b.noteListTitle(cols)
	}
	if b.view.historical() {
		short := "Other diff"
		if b.view == otherNotesScreen {
			title := "Notes from other diffs"
			if b.earlierSources {
				title, short = "Notes from earlier reviews", "Earlier review"
			}
			header = fmt.Sprintf(" %s (%d) · Read-only", title, len(b.otherNotes))
			hint = "Enter inspect   ↑↓ move   Esc back   <> pan   q quit"
		} else {
			header = " Note from another diff · Read-only"
			if b.otherNotes[b.pos[otherNotesScreen].index].Source != "" {
				header, short = " Note from an earlier file version · Read-only", "Earlier version"
			}
			hint = "↑↓ scroll   Esc back   <> pan   q quit"
		}
		if textCells(header) > cols {
			header = " " + short + " · Read-only"
		}
		if rows < 3 {
			hint = short + " · Read-only   " + hint
		}
	}
	var frame strings.Builder
	// With autowrap disabled the cursor stays on the last cell. Erasing after
	// drawing would erase a continuation marker written there.
	const endRow = "\x1b[0m\r\n\x1b[K"
	frame.WriteString("\x1b[H\x1b[K")
	if rows >= 3 {
		frame.WriteString("\x1b[7m" + fitCells(header, cols) + endRow)
	}
	var label string
	switch b.view {
	case moduleScreen:
		label = b.moduleHeading()
	case fileScreen:
		label = " Δ  File"
	case otherNotesScreen:
		label = " Original file, range and comment"
	case otherNoteScreen:
		label = " Original note location"
	case diffScreen:
		label = "    Old   New│ Diff"
		if !b.editing {
			if len(b.outside) > 0 {
				label += fmt.Sprintf("    o notes outside this diff (%d)", len(b.outside))
			}
			label += "    f full file  r AI review  v select  [] files  <> pan  q quit"
		}
	case sourceScreen:
		side := "working tree"
		if b.file().Status == "D" {
			side = "base, deleted"
		}
		label = fmt.Sprintf("  %*s│ Full file (%s)", b.sourceNumberWidth(), "Line", side)
		if !b.editing {
			if b.file().Status != "=" {
				label += "    f diff  r AI review"
			}
			label += "  v select  [] files  <> pan  ← back  q quit"
		}
	}
	headings := min(2, max(0, rows-2))
	body := rows - headings
	p := &b.pos[b.view]
	var draft, topNotes []string
	if b.editing {
		p = &b.inputView
		draft, topNotes = b.editViewport(body)
		if b.view != noteScreen {
			if b.view == diffScreen && b.lines[p.index].Old == 0 && b.lines[p.index].New == 0 {
				label += "    14: comment  ·  14-18: comment  ·  old 14: comment"
			} else {
				label += "    " + display.Text(b.file().Path)
			}
		}
		if b.status != "" {
			label = " " + display.Text(b.status)
		}
	} else {
		body-- // browsing shortcuts and status
	}
	if !b.editing && b.count() > 0 {
		if p.center {
			p.offset = b.viewportTop(p.index, 0, (body+1)/2, cols)
			p.center = false
		}
		// Fill the last page when possible. Note blocks and group headings
		// can make its first row much later than count-body.
		if p.offset > max(0, b.count()-body) {
			p.offset = min(p.offset, b.viewportTop(b.count()-1, 0, body, cols))
		}
		p.offset = b.viewportTop(p.index, p.offset, body, cols)
	}

	const noteColor = "\x1b[33m"
	if rows >= 4 {
		if b.view == noteScreen && !(b.editing && b.status != "") {
			file := b.noteFile
			if len(b.shownNotes) > 0 {
				file = b.shownNotes[p.offset].File
			}
			if file >= 0 {
				frame.WriteString(noteFileHeading(b.files[file].Path, cols))
			}
		} else {
			frame.WriteString("\x1b[1m" + clipText(label, cols))
		}
		frame.WriteString(endRow)
	}
	remaining := body
	for i := p.offset; i < b.count() && remaining > 0; i++ {
		if i > p.offset && b.startsNoteFile(i) {
			if remaining < 2 {
				break // Keep the heading with its first visible note.
			}
			frame.WriteString(noteFileHeading(b.files[b.shownNotes[i].File].Path, cols) + endRow)
			remaining--
		}
		active := b.editing && i == p.index
		var lines []string
		if active {
			lines = draft[:min(len(draft), remaining)]
		} else if b.editing && i == p.offset {
			lines = topNotes
		} else {
			limit := remaining
			if i == p.index {
				limit-- // Keep the selected code line visible even for a very long note.
			}
			lines = b.inlineNotes(i, cols, limit)
		}
		for _, line := range lines {
			frame.WriteString(noteColor + line + endRow)
			remaining--
		}
		if remaining == 0 {
			break
		}
		if active && b.view == noteScreen {
			continue // the draft occupies the selected entry
		}
		prefix, content, color := b.row(i)
		if b.view != moduleScreen {
			width := contentWidth(cols, prefix)
			prefix = clipText(display.Text(" "+prefix), cols-width)
			text, column := b.rowText(i, content)
			content, _ = panTabs(text, column, p.shift, width, textCells(prefix))
		}
		if i == p.index && !b.editing {
			color = "\x1b[7m"
			if strings.Contains(content, "\t") {
				// HT moves the cursor without applying reverse video to skipped cells.
				frame.WriteString(color + strings.Repeat(" ", cols) + "\r\x1b[0m")
			} else {
				content = fitCells(content, cols-textCells(prefix))
			}
		}
		if rest, marked := strings.CutPrefix(prefix, " "+noteRule); marked {
			frame.WriteString(" " + noteColor + noteRule + "\x1b[0m")
			prefix = rest
		}
		if selected.Start > 0 && i != p.index {
			if old, current := b.lineNumbers(i); selected.Covers(old, current) {
				frame.WriteString("\x1b[7m" + prefix + "\x1b[0m")
				prefix = ""
			}
		}
		frame.WriteString(color + prefix + content + endRow)
		remaining--
	}
	if b.count() == 0 && remaining > 0 {
		var empty string
		switch {
		case b.view == moduleScreen:
			empty = " No changed files"
		case b.view == noteScreen && b.chooser != nil:
			empty = " No notes left on this line"
			if b.chooser.outside {
				empty = " No notes outside this diff"
			}
		case b.view == noteScreen && b.noteFile >= 0:
			empty = " No notes for this file"
		case b.view == noteScreen && len(b.otherNotes) > 0:
			empty = " No notes on this diff"
			if b.earlierSources {
				empty = " No notes on this review"
			}
		case b.view == noteScreen:
			empty = " No notes in this review"
		case b.view == sourceScreen && b.detail.Binary:
			empty = " Binary file"
		case b.view == sourceScreen:
			empty = " Empty file"
		}
		frame.WriteString(clipText(empty, cols))
	}
	frame.WriteString(strings.Repeat(endRow, remaining))
	if !b.editing {
		frame.WriteString("\x1b[7m" + fitCells(" "+display.Text(hint), cols) + endRow)
	}
	_, err := io.WriteString(out, strings.TrimSuffix(frame.String(), "\r\n\x1b[K"))
	return err
}
