// Package display formats review text for display and makes hidden characters visible.
package display

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text escapes hidden characters, including tabs, in labels and diagnostics.
func Text(s string) string {
	return strings.ReplaceAll(Source(s), "\t", "⟦U+0009⟧")
}

// Source preserves horizontal tabs in source and comments. It escapes other control
// characters and the opening bracket reserved for display markers.
func Source(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "⟦0x%02X⟧", s[0])
		case r != '\t' && Escaped(r):
			fmt.Fprintf(&b, "⟦U+%04X⟧", r)
		default:
			b.WriteRune(r)
		}
		s = s[size:]
	}
	return b.String()
}

// Escaped reports whether Text renders r as a visible marker.
func Escaped(r rune) bool {
	return r == '⟦' || r == '\u2800' || !unicode.IsPrint(r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) || unicode.Is(unicode.Variation_Selector, r)
}

// SourceSummary describes how the two dependency snapshots were obtained.
func SourceSummary(base, work string) string {
	if base == "" {
		return ""
	}
	return fmt.Sprintf("Base: %s · Working tree: %s", base, work)
}
