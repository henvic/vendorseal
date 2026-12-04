package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text passed to the layout has already had terminal controls escaped.
func runeCells(r rune) int {
	if r < 0x300 {
		return 1
	}
	if unicode.In(r, unicode.Mn, unicode.Me) || r >= 0x1160 && r <= 0x11ff || r >= 0xd7b0 && r <= 0xd7fb {
		return 0
	}
	i := sort.Search(len(wideRunes), func(i int) bool { return wideRunes[i][1] >= r })
	if i < len(wideRunes) && wideRunes[i][0] <= r {
		return 2
	}
	return 1
}

func textCells(s string) int {
	width := 0
	for _, r := range s {
		width += runeCells(r)
	}
	return width
}

func tabRuneCells(r rune, column int) int {
	if r == '\t' {
		return 8 - (column & 7)
	}
	return runeCells(r)
}

func tabTextCells(s string, column int) int {
	start := column
	for _, r := range s {
		column += tabRuneCells(r, column)
	}
	return column - start
}

// Tab stops belong to the source line. A gutter or a horizontal scroll can
// put that line out of phase with the terminal's own tab stops.
func panTabs(s string, column, shift, width, screenCol int) (string, int) {
	if !strings.Contains(s, "\t") {
		text := panText(s, shift, width)
		return text, textCells(text)
	}
	if width <= 0 {
		return "", 0
	}
	var out strings.Builder
	used := 0
	if shift > 0 {
		out.WriteRune('‹')
		used++
	}
	end := shift + width - used
	clipped := used < width && tabTextCells(s, column) > end
	if clipped {
		end-- // reserve the last cell for the continuation marker
	}
	pos := 0
	keepMarks := shift == 0
	for _, r := range s {
		n := tabRuneCells(r, column+pos)
		if n == 0 {
			if keepMarks {
				out.WriteRune(r)
			}
			continue
		}
		if pos >= end {
			break
		}
		next := pos + n
		visible := min(next, end) - max(pos, shift)
		keepMarks = visible == n
		if visible > 0 {
			switch {
			case visible < n:
				out.WriteString(strings.Repeat(" ", visible))
			case r == '\t':
				out.WriteByte('\t')
				if tabRuneCells('\t', screenCol+used) != n {
					fmt.Fprintf(&out, "\x1b[%dG", screenCol+used+n+1)
				}
			default:
				out.WriteRune(r)
			}
			used += visible
		}
		pos = next
	}
	if clipped {
		out.WriteRune('›')
		used++
	}
	return out.String(), used
}

func clipText(s string, width int) string {
	return clipTextAt(s, width, 0)
}

func clipTextAt(s string, width, column int) string {
	end := column + width
	for i, r := range s {
		column += tabRuneCells(r, column)
		if column > end {
			return s[:i]
		}
	}
	return s
}

// Terminals differ in how erase-to-end draws reverse video. Paint every cell.
func fitCells(s string, width int) string {
	s = clipText(s, width)
	return s + strings.Repeat(" ", max(0, width-textCells(s)))
}

// Keep trailing combining marks only when their base also fits.
func tailCells(s string, width int) string {
	start := len(s)
	for i := len(s); i > 0; {
		r, n := utf8.DecodeLastRuneInString(s[:i])
		i -= n
		w := runeCells(r)
		if w > width {
			break
		}
		if w > 0 {
			start = i
			width -= w
		}
	}
	return s[start:]
}

// Leave room for a wide glyph and both pan indicators even on narrow screens.
func contentWidth(cols int, prefix string) int {
	return max(min(4, cols), cols-1-textCells(prefix))
}

// A clipped source line can have meaningful text after a long run of spaces.
// Keep an indicator at each clipped edge, even when the viewport contains only whitespace.
func panText(s string, shift, width int) string {
	if width <= 0 || s == "" {
		return ""
	}
	left := ""
	if shift > 0 {
		start := len(s)
		for i, r := range s {
			w := runeCells(r)
			if shift <= 0 && w > 0 {
				start = i
				break
			}
			shift -= w
		}
		s = s[start:]
		left = "‹"
		width--
	}
	visible := clipText(s, width)
	if len(visible) == len(s) || width == 0 {
		return left + visible
	}
	body := clipText(visible, width-1)
	return left + body + strings.Repeat(" ", width-1-textCells(body)) + "›"
}

// Wide and Fullwidth ranges from https://www.unicode.org/Public/17.0.0/ucd/EastAsianWidth.txt,
// merged from ICU 78's UCHAR_EAST_ASIAN_WIDTH property. See LICENSE.unicode at the module root.
// Ambiguous characters occupy one cell in the default terminal layout.
var wideRunes = [...][2]rune{
	{0x1100, 0x115f}, {0x231a, 0x231b}, {0x2329, 0x232a}, {0x23e9, 0x23ec},
	{0x23f0, 0x23f0}, {0x23f3, 0x23f3}, {0x25fd, 0x25fe}, {0x2614, 0x2615},
	{0x2630, 0x2637}, {0x2648, 0x2653}, {0x267f, 0x267f}, {0x268a, 0x268f},
	{0x2693, 0x2693}, {0x26a1, 0x26a1}, {0x26aa, 0x26ab}, {0x26bd, 0x26be},
	{0x26c4, 0x26c5}, {0x26ce, 0x26ce}, {0x26d4, 0x26d4}, {0x26ea, 0x26ea},
	{0x26f2, 0x26f3}, {0x26f5, 0x26f5}, {0x26fa, 0x26fa}, {0x26fd, 0x26fd},
	{0x2705, 0x2705}, {0x270a, 0x270b}, {0x2728, 0x2728}, {0x274c, 0x274c},
	{0x274e, 0x274e}, {0x2753, 0x2755}, {0x2757, 0x2757}, {0x2795, 0x2797},
	{0x27b0, 0x27b0}, {0x27bf, 0x27bf}, {0x2b1b, 0x2b1c}, {0x2b50, 0x2b50},
	{0x2b55, 0x2b55}, {0x2e80, 0x2e99}, {0x2e9b, 0x2ef3}, {0x2f00, 0x2fd5},
	{0x2ff0, 0x303e}, {0x3041, 0x3096}, {0x3099, 0x30ff}, {0x3105, 0x312f},
	{0x3131, 0x318e}, {0x3190, 0x31e5}, {0x31ef, 0x321e}, {0x3220, 0x3247},
	{0x3250, 0xa48c}, {0xa490, 0xa4c6}, {0xa960, 0xa97c}, {0xac00, 0xd7a3},
	{0xf900, 0xfaff}, {0xfe10, 0xfe19}, {0xfe30, 0xfe52}, {0xfe54, 0xfe66},
	{0xfe68, 0xfe6b}, {0xff01, 0xff60}, {0xffe0, 0xffe6}, {0x16fe0, 0x16fe4},
	{0x16ff0, 0x16ff6}, {0x17000, 0x18cd5}, {0x18cff, 0x18d1e}, {0x18d80, 0x18df2},
	{0x1aff0, 0x1aff3}, {0x1aff5, 0x1affb}, {0x1affd, 0x1affe}, {0x1b000, 0x1b122},
	{0x1b132, 0x1b132}, {0x1b150, 0x1b152}, {0x1b155, 0x1b155}, {0x1b164, 0x1b167},
	{0x1b170, 0x1b2fb}, {0x1d300, 0x1d356}, {0x1d360, 0x1d376}, {0x1f004, 0x1f004},
	{0x1f0cf, 0x1f0cf}, {0x1f18e, 0x1f18e}, {0x1f191, 0x1f19a}, {0x1f200, 0x1f202},
	{0x1f210, 0x1f23b}, {0x1f240, 0x1f248}, {0x1f250, 0x1f251}, {0x1f260, 0x1f265},
	{0x1f300, 0x1f320}, {0x1f32d, 0x1f335}, {0x1f337, 0x1f37c}, {0x1f37e, 0x1f393},
	{0x1f3a0, 0x1f3ca}, {0x1f3cf, 0x1f3d3}, {0x1f3e0, 0x1f3f0}, {0x1f3f4, 0x1f3f4},
	{0x1f3f8, 0x1f43e}, {0x1f440, 0x1f440}, {0x1f442, 0x1f4fc}, {0x1f4ff, 0x1f53d},
	{0x1f54b, 0x1f54e}, {0x1f550, 0x1f567}, {0x1f57a, 0x1f57a}, {0x1f595, 0x1f596},
	{0x1f5a4, 0x1f5a4}, {0x1f5fb, 0x1f64f}, {0x1f680, 0x1f6c5}, {0x1f6cc, 0x1f6cc},
	{0x1f6d0, 0x1f6d2}, {0x1f6d5, 0x1f6d8}, {0x1f6dc, 0x1f6df}, {0x1f6eb, 0x1f6ec},
	{0x1f6f4, 0x1f6fc}, {0x1f7e0, 0x1f7eb}, {0x1f7f0, 0x1f7f0}, {0x1f90c, 0x1f93a},
	{0x1f93c, 0x1f945}, {0x1f947, 0x1f9ff}, {0x1fa70, 0x1fa7c}, {0x1fa80, 0x1fa8a},
	{0x1fa8e, 0x1fac6}, {0x1fac8, 0x1fac8}, {0x1facd, 0x1fadc}, {0x1fadf, 0x1faea},
	{0x1faef, 0x1faf8}, {0x20000, 0x2fffd}, {0x30000, 0x3fffd},
}
