// Package display formats review text for display and makes hidden characters visible.
package display

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text escapes hidden characters, including tabs, in single-line labels.
func Text(s string) string {
	return strings.ReplaceAll(Source(s), "\t", "⟦U+0009⟧")
}

// Source preserves horizontal tabs in source and comments. It escapes other control
// characters and the opening bracket reserved for display markers.
func Source(s string) string {
	return escape(s, false)
}

// Diagnostic keeps line breaks and indentation in tool output. Standalone
// carriage returns and other control characters remain visible.
func Diagnostic(s string) string {
	return escape(strings.ReplaceAll(s, "\r\n", "\n"), true)
}

// Multiline keeps line breaks and horizontal tabs in multi-line notes and
// comments while normalizing CRLF to LF and escaping hidden characters.
func Multiline(s string) string {
	return Diagnostic(s)
}

// escape replaces invalid UTF-8 bytes and hidden runes in s with visible bracketed
// markers, preserving tabs and, when multiline is true, line feeds.
func escape(s string, multiline bool) string {
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "⟦0x%02X⟧", s[0])
		case r != '\t' && !(multiline && r == '\n') && escaped(r):
			fmt.Fprintf(&b, "⟦U+%04X⟧", r)
		default:
			b.WriteRune(r)
		}
		s = s[size:]
	}
	return b.String()
}

// escaped reports whether Text renders r as a visible marker.
func escaped(r rune) bool {
	return r == '⟦' || r == '\u2800' || !unicode.IsPrint(r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) || unicode.Is(unicode.Variation_Selector, r)
}
