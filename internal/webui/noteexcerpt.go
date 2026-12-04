package webui

import (
	"context"
	"iter"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

type excerptLine struct {
	Old      int    `json:"old"`
	New      int    `json:"new"`
	Kind     string `json:"kind"` // add, del, context, or source
	Text     string `json:"text"`
	Position int    `json:"position"`         // 1-based among numbered rows of this patch or full file
	Hunk     int    `json:"hunk,omitempty"`   // 1-based for diff rows
	Before   int    `json:"before,omitempty"` // working-tree insertion point for a deletion
}

type noteExcerpt struct {
	Lines []excerptLine `json:"lines"` // selected rows, in display order
}

type listedNote struct {
	webNote
	Excerpt *noteExcerpt `json:"excerpt,omitempty"`
}

type locatedRow struct {
	review.Row
	position, hunk int
}

// excerptRows yields numbered rows and unnumbered hunk headers. Other diff
// metadata, including a missing newline marker between selected rows, is skipped.
func excerptRows(ctx context.Context, v review.View, source, old bool) iter.Seq[locatedRow] {
	return func(yield func(locatedRow) bool) {
		if source {
			if v.Source == "" {
				return
			}
			line := 0
			for text := range strings.SplitSeq(strings.TrimSuffix(v.Source, "\n"), "\n") {
				line++
				row := review.Row{Text: text, New: line}
				if old {
					row.Old, row.New = line, 0
				}
				if ctx.Err() != nil || !yield(locatedRow{Row: row, position: line}) {
					return
				}
			}
			return
		}
		var hunk, position int
		for row := range review.PatchRows(v.Patch) {
			if ctx.Err() != nil {
				return
			}
			switch {
			case row.Old != 0 || row.New != 0:
				position++
				row.Text = row.Text[1:] // unified diff prefix
			case strings.HasPrefix(row.Text, "@@ "):
				hunk++
			default:
				continue
			}
			if !yield(locatedRow{Row: row, position: position, hunk: hunk}) {
				return
			}
		}
	}
}

func (row locatedRow) display(text string) excerptLine {
	kind := "source"
	if row.hunk != 0 {
		switch {
		case row.Old == 0:
			kind = "add"
		case row.New == 0:
			kind = "del"
		default:
			kind = "context"
		}
	}
	return excerptLine{
		Old: row.Old, New: row.New, Kind: kind, Text: display.Source(text),
		Position: row.position, Hunk: row.hunk, Before: row.Before,
	}
}

func lastSelectedRow(n review.Note, row review.Row) bool {
	if n.OtherStart > 0 {
		return row.Number(!n.Old) == n.OtherEnd
	}
	return row.Number(n.Old) == n.End
}

type excerptAnchor struct {
	old  bool
	line int
}

// noteExcerpts walks each representation at most once for all notes in a file.
func noteExcerpts(ctx context.Context, out map[int]*noteExcerpt, v review.View, book *review.Notebook, indices []review.NoteIndex) {
	for _, source := range [...]bool{false, true} {
		starts := make(map[excerptAnchor][]int)
		var oldSource bool
		for _, index := range indices {
			n := book.Notes[index.Note]
			if (n.Source != "") != source {
				continue
			}
			key := excerptAnchor{n.Old, n.Start}
			starts[key] = append(starts[key], index.Note)
			oldSource = n.Old // current full-file notes always share the displayed side
		}
		if len(starts) > 0 {
			collectExcerpts(out, book, starts, excerptRows(ctx, v, source, oldSource))
		}
	}
}

func collectExcerpts(out map[int]*noteExcerpt, book *review.Notebook, starts map[excerptAnchor][]int, rows iter.Seq[locatedRow]) {
	// Single-sided selections skip an intervening block on the opposite side.
	// Mixed selections consume each numbered row exactly once.
	var old, current, mixed []int
	for row := range rows {
		if row.Old == 0 && row.New == 0 {
			old, current, mixed = nil, nil, nil
			continue
		}
		for _, key := range [...]excerptAnchor{{true, row.Old}, {false, row.New}} {
			for _, i := range starts[key] {
				out[i] = &noteExcerpt{}
				n := book.Notes[i]
				switch {
				case n.OtherStart > 0:
					mixed = append(mixed, i)
				case n.Old:
					old = append(old, i)
				default:
					current = append(current, i)
				}
			}
			delete(starts, key)
		}
		var line excerptLine
		advance := func(active []int) []int {
			next := active[:0]
			for _, i := range active {
				n := book.Notes[i]
				if !n.Covers(row.Old, row.New) {
					continue
				}
				if line.Kind == "" {
					line = row.display(row.Text)
				}
				p := out[i]
				p.Lines = append(p.Lines, line)
				if !lastSelectedRow(n, row.Row) {
					next = append(next, i)
				}
			}
			return next
		}
		if row.Old > 0 {
			old = advance(old)
		}
		if row.New > 0 {
			current = advance(current)
		}
		mixed = advance(mixed)
		if len(starts) == 0 && len(old)+len(current)+len(mixed) == 0 {
			break
		}
	}
}
