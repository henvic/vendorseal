package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
)

type moduleColumns struct {
	files, name, version int
}

func versionChange(old, current string) string {
	switch {
	case old == current:
		return current
	case old == "":
		return "added " + current
	case current == "":
		return "removed " + old
	default:
		return old + " → " + current
	}
}

func (m moduleColumns) fit(cols int) moduleColumns {
	// A leading margin, a numeric column, then two cells between fields.
	room := cols - 1 - m.files - 2
	if room < len("Module") {
		return moduleColumns{name: max(0, cols-1)}
	}
	if room < 28 {
		return moduleColumns{files: m.files, name: room}
	}
	room -= 2
	name := min(m.name, max(room*3/5, room-m.version))
	return moduleColumns{files: m.files, name: name, version: room - name}
}

// row keeps counts fixed. Panning reveals the full text of each overflowing
// column and leaves fields that already fit in place.
func (m moduleColumns) row(files, name, version string, shift int) (text string, step, limit int) {
	prefix := " "
	if m.files > 0 {
		prefix += fmt.Sprintf("%*s  ", m.files, files)
	}
	step = 16
	field := func(s string, width int, path bool) string {
		size := textCells(s)
		if size <= width {
			return s
		}
		limit = max(limit, size-max(1, width-1))
		step = min(step, max(1, (width-2)/2))
		if path && shift == 0 {
			return fitPath(s, width, width/2)
		}
		return panText(s, min(shift, size-max(1, width-1)), width)
	}
	if m.version == 0 {
		// On a small terminal the name and version share one pannable field.
		path := name
		if version != "" {
			name += "  " + version
		}
		if m.files == 0 {
			name += "  " + files
		}
		text = prefix + field(name, m.name, false)
		if shift == 0 && textCells(path) > m.name {
			text = prefix + fitPath(path, m.name, m.name/2)
		}
		return text, step, limit
	}
	path := field(name, m.name, true)
	release := field(version, m.version, false)
	return prefix + fitCells(path, m.name) + "  " + release, step, limit
}

func (b *browser) moduleRow(i int) (text string, step, limit int) {
	g := b.groups[i]
	return b.modules.fit(b.cols).row(strconv.Itoa(g.end-g.first), display.Text(g.name), g.version, b.pos[moduleScreen].shift)
}

func (b *browser) moduleHeading() string {
	m := b.modules.fit(b.cols)
	if m.version == 0 {
		if m.files == 0 {
			return " Module"
		}
		return fmt.Sprintf(" %*s  Module", m.files, "Files")
	}
	text, _, _ := m.row("Files", "Module", "Version", 0)
	return text
}

func barEnds(left, right string, width int) string {
	gap := width - textCells(left) - textCells(right)
	if right != "" && gap >= 2 {
		return left + strings.Repeat(" ", gap) + right
	}
	return left
}

func (b *browser) moduleTitle(cols int) string {
	scope := "Changed files"
	if b.allFiles {
		scope = "All files"
	}
	summary := fmt.Sprintf(" Modules %d · %s %d", len(b.groups), scope, len(b.visible))
	title := " vendorseal " + summary
	if textCells(title) > cols {
		title = summary
	}
	if textCells(title) > cols {
		title = fmt.Sprintf(" Modules %d", len(b.groups))
	}
	base, work := b.review.Sources()
	source := display.SourceSummary(base, work)
	if source != "" && textCells(title)+textCells(source)+3 > cols {
		source = fmt.Sprintf("%s → %s", base, work)
		if textCells(title)+textCells(source)+3 > cols && textCells(summary)+textCells(source)+3 <= cols {
			title = summary
		}
	}
	return barEnds(title, source, cols-1)
}

func (b *browser) moduleHint(cols int) string {
	position := ""
	if len(b.groups) > 0 {
		position = fmt.Sprintf("%d/%d", b.pos[moduleScreen].index+1, len(b.groups))
	}
	toggle := ""
	if b.allFiles {
		toggle = "A changed files  "
	} else if len(b.visible) < len(b.files) {
		toggle = "A all files  "
	}
	for _, hint := range []string{
		"n notes   ↑↓ move   → open   <> pan   q quit",
		"n notes  → open  <> pan  q quit",
		"n notes  <> pan", "n notes", "q quit", "q",
	} {
		if textCells(toggle+hint) < cols {
			return barEnds(toggle+hint, position, cols-2)
		}
	}
	return clipText(strings.TrimSpace(toggle), cols)
}
