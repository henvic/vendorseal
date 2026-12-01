package main

import (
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
)

type screen int

const (
	moduleScreen screen = iota
	fileScreen
	diffScreen
	noteScreen
	sourceScreen
	screenCount
)

type moduleGroup struct {
	name, version string
	first, end    int // indexes into review.Files
}

type diffRow struct {
	text     string
	old, new int // zero for a side that has no source line here
}

func (r diffRow) number(old bool) int {
	if old {
		return r.old
	}
	return r.new
}

func diffRows(patch string) []diffRow {
	var rows []diffRow
	old, next := 0, 0
	for line := range strings.SplitSeq(strings.TrimSuffix(patch, "\n"), "\n") {
		row := diffRow{text: line}
		if a, _, b, _, ok := parseHunk(line); ok {
			old, next = a, b
		} else if old != 0 || next != 0 {
			if strings.HasPrefix(line, "-") || strings.HasPrefix(line, " ") {
				row.old = old
				old++
			}
			if strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ") {
				row.new = next
				next++
			}
		}
		rows = append(rows, row)
	}
	return rows
}

type cursor struct {
	index, offset, shift int
	center               bool // position this jump when the viewport size is known
}

func (p *cursor) jump(index int) {
	p.index, p.shift, p.center = index, 0, true
}

type lineSelection struct {
	anchor int // source line where selection began, zero when inactive
	old    bool
}

type browser struct {
	review    *review
	notes     *notebook
	copyText  func(string) error
	groups    []moduleGroup
	modules   moduleColumns // natural column widths across the review
	view      screen
	cols      int // width of the last rendered frame, for horizontal panning
	pos       [screenCount]cursor
	patch     string
	lines     []diffRow
	comments  []note
	starts    noteStarts
	source    []string
	binary    bool
	selection lineSelection
	providers []aiProvider // shown while choosing a reviewer
	provider  int
	ai        *tuiAIReview
	// Last pair of linked cursors. Headers, removed rows, and unchanged lines
	// outside a hunk do not have an exact counterpart in the other view.
	linkedDiff, linkedSource int
	original                 *note // saved note being edited; nil for a new note
	deleting                 *note // exact record awaiting confirmation
	listOrigin               screen
	allNotes, shownNotes     []reviewNote
	noteFile                 int    // -1 when showing all files
	openedNote               string // filename of the note explicitly opened at a shared line
	editing                  bool
	inputView                cursor // separate viewport so Esc restores the browsing position
	inputTop                 int    // top of the review pane relative to the first row of the draft
	inputRange               note   // source lines joined to the draft's gutter
	shiftEnter               bool   // terminal reports modified Enter distinctly
	input, status            string
	inputPos                 int // byte offset at a rune boundary
	inputColumn              int // preferred cell column during vertical movement
}

func newBrowser(r *review, n *notebook) *browser {
	if r.views == nil {
		r.views = make(map[change]fileView)
	}
	b := &browser{review: r, notes: n, copyText: writeClipboard, status: n.warning()}
	b.modules = moduleColumns{files: len("Files"), name: len("Module"), version: len("Version")}
	for i, c := range r.Files {
		if i == 0 || c.Module != r.Files[i-1].Module {
			version := safeText(versionChange(c.OldVersion, c.NewVersion))
			b.groups = append(b.groups, moduleGroup{name: c.Module, version: version, first: i})
			b.modules.name = max(b.modules.name, textCells(safeText(c.Module)))
			b.modules.version = max(b.modules.version, textCells(version))
		}
		b.groups[len(b.groups)-1].end = i + 1
	}
	for _, group := range b.groups {
		b.modules.files = max(b.modules.files, len(fmt.Sprint(group.end-group.first)))
	}
	return b
}

func (b *browser) group() moduleGroup { return b.groups[b.pos[moduleScreen].index] }
func (b *browser) fileIndex() int     { return b.group().first + b.pos[fileScreen].index }
func (b *browser) file() change       { return b.review.Files[b.fileIndex()] }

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
	default:
		return len(b.shownNotes)
	}
}

func (b *browser) openFile(index int) error {
	if index < 0 || index >= len(b.review.Files) {
		return nil
	}
	c := b.review.Files[index]
	f, err := b.review.File(c)
	if err != nil {
		return err
	}
	group := b.pos[moduleScreen].index
	for index < b.groups[group].first {
		group--
	}
	for index >= b.groups[group].end {
		group++
	}
	if group != b.pos[moduleScreen].index {
		b.pos[moduleScreen].index = group
		b.pos[fileScreen] = cursor{}
	}
	b.pos[fileScreen].index = index - b.groups[group].first
	b.patch, b.lines = f.Patch, diffRows(f.Patch)
	b.refreshNotes(c)
	b.binary, b.source = f.Binary, nil
	if !f.Binary && f.Source != "" {
		b.source = strings.Split(strings.TrimSuffix(f.Source, "\n"), "\n")
	}
	b.pos[diffScreen], b.pos[sourceScreen], b.pos[noteScreen] = cursor{}, cursor{}, cursor{}
	b.openedNote = ""
	b.linkedDiff, b.linkedSource = -1, -1
	if b.view != sourceScreen {
		b.view = diffScreen
	}
	return nil
}

func (b *browser) refreshNotes(c change) {
	b.comments = b.notes.For(c, b.patch)
	b.starts = indexNoteStarts(b.comments)
}

func (b *browser) moveFile(step int) error {
	skipped := 0
	for i := b.fileIndex() + step; i >= 0 && i < len(b.review.Files); i += step {
		err := b.openFile(i)
		if errors.Is(err, errReviewChanged) {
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
		line := row.new
		if deleted {
			line = row.old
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

func (b *browser) diffNoteRow(n note) int {
	return slices.IndexFunc(b.lines, func(row diffRow) bool {
		return n.Start > 0 && row.number(n.Old) == n.Start
	})
}

func (b *browser) jumpToNote(n note) {
	view := diffScreen
	var row int
	if b.view == sourceScreen && n.Old == (b.file().Status == "D") {
		view, row = sourceScreen, n.Start-1
	} else {
		row = b.diffNoteRow(n)
	}
	if row < 0 {
		b.status = "This line is outside the displayed hunks"
		return
	}
	if b.view != view || b.pos[view].index != row {
		b.pos[view].jump(row)
	}
	b.openedNote = n.filename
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
		if n.filename == b.openedNote {
			selected = n
			break
		}
	}
	return slices.Index(b.notes.notes, selected)
}

func (b *browser) openNoteList(file, selected int) error {
	list, changed, err := b.notes.reviewNotes(b.review)
	if err != nil {
		return err
	}
	b.allNotes = list
	b.listOrigin, b.view = b.view, noteScreen
	b.setNoteScope(file, selected)
	b.status = b.notes.warning()
	b.reportSkippedFiles(changed)
	return nil
}

func (b *browser) setNoteScope(file, selected int) {
	b.noteFile, b.shownNotes = file, b.allNotes
	if file >= 0 {
		// Each file occupies a contiguous section of the review-wide list.
		first := sort.Search(len(b.allNotes), func(i int) bool { return b.allNotes[i].file >= file })
		end := sort.Search(len(b.allNotes), func(i int) bool { return b.allNotes[i].file > file })
		b.shownNotes = b.allNotes[first:end]
	}
	b.pos[noteScreen] = cursor{}
	for i, item := range b.shownNotes {
		if item.note == selected {
			b.pos[noteScreen].jump(i)
			return
		}
	}
}

func (b *browser) selectedNote() reviewNote {
	return b.shownNotes[b.pos[noteScreen].index]
}

func (b *browser) scopeFile() int {
	if b.listOrigin != moduleScreen {
		return b.fileIndex()
	}
	if len(b.shownNotes) > 0 {
		return b.selectedNote().file
	}
	return -1
}

func (b *browser) toggleNoteScope() {
	selected := -1
	if len(b.shownNotes) > 0 {
		selected = b.selectedNote().note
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
	if err := b.openFile(item.file); err != nil {
		return err
	}
	b.jumpToNote(b.notes.notes[item.note])
	return nil
}

func (b *browser) chooseFromNotes(key string) error {
	selected := b.cursorNote()
	if err := b.openNoteList(b.fileIndex(), selected); err != nil {
		return err
	}
	if len(b.shownNotes) > 0 && b.selectedNote().note == selected {
		if b.status != "" {
			b.status += "   ·   "
		}
		b.status += "Multiple notes on this line   ·   Select a note and press " + key
	}
	return nil
}

func (b *browser) chooseNote(key string) error {
	var selected note
	switch b.view {
	case noteScreen:
		if len(b.shownNotes) == 0 {
			b.status = "No notes in this list"
			return nil
		}
		selected = b.notes.notes[b.selectedNote().note]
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
	if key == "d" {
		b.deleting = &selected
	} else {
		b.original = &selected
		b.startInput(selected.String(), selected)
	}
	return nil
}

func (b *browser) copySelection() error {
	var span note
	var comments []note
	rows := b.lines
	switch b.view {
	case noteScreen:
		if len(b.shownNotes) == 0 {
			b.status = "No notes to copy"
			return nil
		}
		item := b.selectedNote()
		span = b.notes.notes[item.note]
		patch, err := b.review.Patch(b.review.Files[item.file])
		if err != nil {
			return err
		}
		rows = diffRows(patch)
		comments = []note{span}
	case diffScreen, sourceScreen:
		if b.count() == 0 {
			b.status = "No lines to copy"
			return nil
		}
		i := b.pos[b.view].index
		oldLine, newLine := b.lineNumbers(i)
		if b.view == diffScreen {
			span = b.draftRange()
			if span.Start == 0 {
				return b.copyLines([]string{rows[i].text}, nil)
			}
		} else {
			span = note{Start: i + 1, End: i + 1, Old: newLine == 0}
		}
		if b.selection.anchor != 0 {
			for _, n := range b.comments {
				if n.Old == span.Old && n.Start <= span.End && n.End >= span.Start {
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

	// A diff can interleave both versions. Keep the patch rows for the
	// selected side, including each row's change or context marker.
	var lines []string
	for _, row := range rows {
		if line := row.number(span.Old); line > 0 && line >= span.Start && line <= span.End {
			lines = append(lines, row.text)
		}
	}
	if b.view == sourceScreen && len(lines) == 0 && len(comments) == 0 {
		// The full-file view also includes unchanged lines outside the hunks.
		return b.copyLines([]string{" " + b.source[b.pos[sourceScreen].index]}, nil)
	}
	if len(lines) == 0 || len(lines) != span.End-span.Start+1 {
		return fmt.Errorf("source lines %s are unavailable", span.location())
	}
	return b.copyLines(lines, comments)
}

func (b *browser) copyLines(lines []string, notes []note) error {
	var text strings.Builder
	for _, line := range lines {
		text.WriteString(line)
		text.WriteByte('\n')
	}
	for _, n := range notes {
		for line := range n.lines() {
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

func (b *browser) deleteNote(n note) error {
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
			if entry.note == item.note {
				continue
			}
			if entry.note > item.note {
				entry.note--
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
	file := b.fileIndex()
	if b.view == noteScreen {
		file = b.selectedNote().file
	}
	c := b.review.Files[file]
	patch, err := b.review.Patch(c)
	if err != nil {
		return err
	}
	saved := len(b.notes.notes)
	if b.original == nil {
		err = b.notes.Add(c, patch, b.input)
	} else {
		saved = slices.Index(b.notes.notes, *b.original)
		err = b.notes.Edit(*b.original, c, patch, b.input)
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
		b.notes.sortReviewNotes(b.allNotes)
		b.setNoteScope(b.noteFile, saved)
		if b.pos[noteScreen].index == pos.index {
			b.pos[noteScreen] = pos
		}
		b.original, b.editing, b.status = nil, false, "Note updated"
		return nil
	}
	b.refreshNotes(c)
	b.jumpToNote(b.notes.notes[saved])
	b.status = "Note saved"
	if b.original != nil {
		b.status = "Note updated"
	}
	b.original, b.editing = nil, false
	return nil
}

// seekNote moves to the next annotated row in this file, starting after from.
func (b *browser) seekNote(from, step int) bool {
	if len(b.starts) == 0 {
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
	if len(b.notes.notes) == 0 {
		b.status = "No notes in this review"
		return nil
	}
	paths := make(map[string]bool)
	for _, n := range b.notes.notes {
		paths[n.Path] = true
	}
	skipped := 0
	for index := b.fileIndex() + step; index >= 0 && index < len(b.review.Files); index += step {
		if !paths[b.review.Files[index].Path] {
			continue
		}
		// Keep the current file and cursors intact until a matching note
		// is found. A saved note may belong to an older diff for this path.
		next := *b
		err := next.openFile(index)
		if errors.Is(err, errReviewChanged) {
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
	}
	b.status = noteBoundary(step)
	if b.view == sourceScreen {
		b.status += " in full-file view   ·   f for the diff"
	}
	b.reportSkippedFiles(skipped)
	return nil
}

func (b *browser) startInput(s string, anchor note) {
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
			b.inputView.index = anchor.Start - 1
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
	var n note
	if b.view == diffScreen {
		n = b.draftRange()
	} else {
		line := b.pos[sourceScreen].index + 1
		n = note{Old: b.file().Status == "D", Start: line, End: line}
		if b.diffNoteRow(n) < 0 {
			b.status = "This line is outside the displayed diff hunks   ·   f for the diff"
			return
		}
	}
	var input string
	if n.Start > 0 {
		input = n.location() + ": "
	}
	b.selection = lineSelection{}
	b.original = nil
	b.startInput(input, n)
}

// draftRange uses the working side for context lines. Once selection starts,
// both endpoints use the side of the anchor, even after crossing a replacement.
func (b *browser) draftRange() note {
	row := b.lines[b.pos[diffScreen].index]
	s := b.selection
	if s.anchor == 0 {
		s.old = row.new == 0
		s.anchor = row.number(s.old)
	}
	line := row.number(s.old)
	return note{Old: s.old, Start: min(s.anchor, line), End: max(s.anchor, line)}
}

func (b *browser) selectLines(step int) {
	p := &b.pos[diffScreen]
	if b.selection.anchor == 0 {
		n := b.draftRange()
		if n.Start == 0 {
			b.status = "Move to a numbered line to select a range"
			return
		}
		b.selection = lineSelection{anchor: n.Start, old: n.Old}
	}
	if step == 0 {
		return
	}
	for i := p.index + step; i >= 0 && i < len(b.lines); i += step {
		row := b.lines[i]
		if strings.HasPrefix(row.text, "@@ ") {
			break
		}
		if row.number(b.selection.old) > 0 {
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
	if strings.HasPrefix(rest, "-") {
		label = "lines "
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

// The terminal cursor is hidden while browsing, so draw the draft's caret.
func inputCaret(input string, pos, cols, column int) string {
	left := safeSource(input[:pos])
	right := safeSource(input[pos:]) + " "
	used := tabTextCells(left, column)
	caret, n := utf8.DecodeRuneInString(right)
	w := tabRuneCells(caret, column+used)
	glyph := right[:n]
	afterCaret := ""
	if caret == '\t' && cols > 0 {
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
		width, size := draftRune(text[i:], column+cells)
		if cells > 0 && width > 0 && cells+width > cols {
			d.starts = append(d.starts, i)
			cells = 0
			width, _ = draftRune(text[i:], column)
		}
		i += size
		cells += width
	}
	d.row = sort.Search(len(d.starts), func(i int) bool { return d.starts[i] > pos }) - 1
	return d
}

// Measure a draft rune as it will appear after safeSource escapes it.
func draftRune(s string, column int) (width, size int) {
	if s[0] >= ' ' && s[0] <= '~' {
		return 1, 1
	}
	r, size := utf8.DecodeRuneInString(s)
	switch {
	case r == '\t':
		return tabRuneCells(r, column), size
	case r == utf8.RuneError && size == 1:
		return 6, size // ⟦0xFF⟧
	case escapedRune(r):
		width = 8 // ⟦U+0000⟧, with extra digits for supplementary code points
		for n := r >> 16; n > 0; n >>= 4 {
			width++
		}
		return width, size
	}
	return runeCells(r), size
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
		b.inputColumn = tabTextCells(safeSource(d.text[d.starts[d.row]:d.pos]), column)
	}
	line := d.line(i)
	pos, cells := 0, 0
	for pos < len(line) {
		width, size := draftRune(line[pos:], column+cells)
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
			rows = append(rows, d.gutter+"\x1b[39m"+clipTextAt(safeSource(line), width, column))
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
	if k == "escape" && b.ai != nil {
		b.ai.cancel()
		return false
	}
	var err error
	switch k {
	case "q":
		return true
	case "r":
		if b.view == fileScreen || b.view == diffScreen || b.view == sourceScreen {
			b.chooseProvider()
		}
	case "up", "k":
		p.index--
	case "down", "j":
		p.index++
	case "v", "V", "J", "K", "altDown", "altUp":
		if b.view == diffScreen {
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
		}
	case "escape", "left", "h":
		switch b.view {
		case fileScreen:
			b.view = moduleScreen
		case diffScreen, sourceScreen:
			b.view = fileScreen
		case noteScreen:
			b.view = b.listOrigin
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
	case "e", "d":
		err = b.chooseNote(k)
	case "c":
		err = b.copySelection()
	case "n":
		if b.view == noteScreen {
			b.view = b.listOrigin
		} else {
			err = b.openNoteList(-1, b.cursorNote())
		}
	case "\t":
		if b.view == noteScreen {
			b.toggleNoteScope()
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

func vendorRelative(path string) string {
	return strings.TrimPrefix(path, "vendor/")
}

func notePreview(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", " ↵ ")
}

// Numbered patch lines begin with a diff marker before source column zero.
func (b *browser) rowText(i int, content string) (text string, column int) {
	switch b.view {
	case diffScreen:
		if r := b.lines[i]; r.old != 0 || r.new != 0 {
			return safeSource(content), -1
		}
		return safeSource(content), 0
	case sourceScreen, noteScreen:
		return safeSource(content), 0
	}
	return safeText(content), 0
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
		c := b.review.Files[b.group().first+i]
		path := vendorRelative(c.Path)
		path = strings.TrimPrefix(path, c.Module+"/")
		return c.Status + "  ", path, ""
	case noteScreen:
		return "   ", notePreview(b.notes.notes[b.shownNotes[i].note].displayString()), ""
	default:
		oldLine, newLine := b.lineNumbers(i)
		gutter := noteGutter(b.comments, oldLine, newLine)
		if b.editing && b.inputRange.covers(oldLine, newLine) {
			gutter = noteRule
		}
		if b.view == sourceScreen {
			return fmt.Sprintf("%s%*d│ ", gutter, b.sourceNumberWidth(), i+1), b.source[i], ""
		}
		row := b.lines[i]
		switch {
		case row.new > 0 && row.old == 0:
			color = "\x1b[32m"
		case row.old > 0 && row.new == 0:
			color = "\x1b[31m"
		case strings.HasPrefix(row.text, "@@"):
			color = "\x1b[36m"
		}
		return gutter + lineNumber(row.old) + " " + lineNumber(row.new) + "│ ", row.text, color
	}
}

func (b *browser) lineNumbers(i int) (oldLine, newLine int) {
	switch b.view {
	case diffScreen:
		return b.lines[i].old, b.lines[i].new
	case sourceScreen:
		if b.file().Status == "D" {
			return i + 1, 0
		}
		return 0, i + 1
	default:
		return 0, 0
	}
}

func (b *browser) notesAt(i int) []note {
	return b.starts.at(b.lineNumbers(i))
}

func (b *browser) notesCovering(oldLine, newLine int) []note {
	var covered []note
	for _, n := range b.comments {
		if n.covers(oldLine, newLine) {
			covered = append(covered, n)
		}
	}
	return covered
}

const notePrefix = " " + noteRule + " "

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
	if len(b.starts) == 0 || limit <= 0 {
		return nil
	}
	return wrapNotes(b.notesAt(i), cols, limit)
}

func wrapNotes(notes []note, cols, limit int) []string {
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

func wrappedNoteRows(notes []note, cols int) iter.Seq[string] {
	return func(yield func(string) bool) {
		width := max(1, cols-textCells(notePrefix))
		for _, n := range notes {
			for paragraph := range n.displayLines() {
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
func lastNoteRows(notes []note, cols, limit int) []string {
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
	var before, after []note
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
	if b.noteFile < 0 {
		if file := b.scopeFile(); file >= 0 {
			target := safeText(noteScopePath(b.review.Files, file))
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
	return b.view == noteScreen && i > 0 && b.shownNotes[i].file != b.shownNotes[i-1].file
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
	if b.cols != cols {
		b.inputColumn = -1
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
		hint = "r AI review   " + hint
	}
	if b.view == diffScreen || b.view == sourceScreen {
		title = b.file().Path
		if b.view == diffScreen {
			title += fmt.Sprintf("   ·   Notes %d", len(b.comments))
		}
		hint = noteNavigation + "  c copy  a add  e edit  d delete"
	}
	if b.view == noteScreen {
		hint = "n back  Enter jump  Shift+↑/↓ prev/next  c copy  e edit  d delete  <> pan  q quit"
		for textCells(hint) > cols-1 {
			end := strings.LastIndex(hint, "  ")
			if end < 0 {
				break
			}
			hint = hint[:end]
		}
	}
	var selected note
	if b.selection.anchor != 0 {
		selected = b.draftRange()
		title = "Visual · " + selected.location() + " · " + b.file().Path
		hint = "n notes   ↑↓ extend   c copy   a add note   Esc cancel"
	}
	if b.status != "" {
		if b.view == noteScreen {
			hint = "n back   " + b.status
		} else {
			hint = "n notes   " + b.status
		}
	} else if b.ai != nil {
		hint = "AI review · " + b.ai.provider + " · Esc cancel · " + b.ai.file.Path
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
		title = "Delete note · " + vendorRelative(b.deleting.Path) + " · " + b.deleting.location()
		detail := notePreview(b.deleting.Comment)
		if b.status != "" {
			detail = b.status
		}
		hint = "y delete   n/Esc cancel   " + detail
	}
	header := safeText(" vendorseal  " + title)
	if b.view == moduleScreen {
		header = b.moduleTitle(cols)
	}
	if b.editing {
		header = " " + title
		if rows < 4 && b.status != "" {
			header = " " + safeText(b.status)
		}
	}
	if b.view == noteScreen && !b.editing && b.deleting == nil {
		header = b.noteListTitle(cols)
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
	case diffScreen:
		label = "    Old   New│ Diff"
		if !b.editing {
			label += "    f full file  r AI review  v select  [] files  <> pan  q quit"
		}
	case sourceScreen:
		side := "working tree"
		if b.file().Status == "D" {
			side = "base, deleted"
		}
		label = fmt.Sprintf("  %*s│ Full file (%s)", b.sourceNumberWidth(), "Line", side)
		if !b.editing {
			label += "    f diff  r AI review  [] files  <> pan  ← back  q quit"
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
			if b.view == diffScreen && b.lines[p.index].old == 0 && b.lines[p.index].new == 0 {
				label += "    14: comment  ·  14-18: comment  ·  old 14: comment"
			} else {
				label += "    " + safeText(b.file().Path)
			}
		}
		if b.status != "" {
			label = " " + safeText(b.status)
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
				file = b.shownNotes[p.offset].file
			}
			if file >= 0 {
				frame.WriteString(noteFileHeading(b.review.Files[file].Path, cols))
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
			frame.WriteString(noteFileHeading(b.review.Files[b.shownNotes[i].file].Path, cols) + endRow)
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
			prefix = clipText(safeText(" "+prefix), cols-width)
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
			if line := b.lines[i].number(selected.Old); line >= selected.Start && line <= selected.End {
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
		case b.view == noteScreen && b.noteFile >= 0:
			empty = " No notes for this file"
		case b.view == noteScreen:
			empty = " No notes in this review"
		case b.view == sourceScreen && b.binary:
			empty = " Binary file"
		case b.view == sourceScreen:
			empty = " Empty file"
		}
		frame.WriteString(clipText(empty, cols))
	}
	frame.WriteString(strings.Repeat(endRow, remaining))
	if !b.editing {
		frame.WriteString("\x1b[7m" + fitCells(" "+safeText(hint), cols) + endRow)
	}
	_, err := io.WriteString(out, strings.TrimSuffix(frame.String(), "\r\n\x1b[K"))
	return err
}
