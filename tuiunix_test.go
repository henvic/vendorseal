//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestTerminalKeys(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{"λ", []string{"λ"}},
		{"\x1b", []string{"escape"}},
		{"\x1b\x1b", []string{"escape", "escape"}},
		{"\x1bx", []string{"escape", "x"}},
		{"\x1b\r", []string{"escape", "\r"}},
		{"\x1b[13;2u", nil},
		{"\x1b[27;3;13~", nil},
		{"\x1b\x1b\x1bx", []string{"escape", "escape", "escape", "x"}},
		{"\x1bOA", []string{"up"}},
		{"\x1b[1;2B", []string{"shiftDown"}},
		{"\x1b[1;3A", []string{"altUp"}},
		{"\x1b\x1b[B", []string{"altDown"}},
		{"\x1b\x1bOA", []string{"altUp"}},
		{"\x1b\x1b[C", []string{"escape", "right"}},
		{"\x1b\x1bOD", []string{"escape", "left"}},
		{"\x1b\x1b[1;2B", []string{"escape", "shiftDown"}},
		{"\x1b\x1b[6~", []string{"escape", "pageDown"}},
		{"\x1b[", nil},
		{"\x1b[1;2", nil},
		{"\x1b[15~c", []string{"c"}},
		{"\x1b[2 q", nil},
		{"\x1b[" + strings.Repeat("9", 100) + "~c", []string{"c"}},
		{"\x1b[2\x03", []string{"\x03"}},
		{"\x1b[1;\x1b[A", []string{"up"}},
	} {
		var decoder keyDecoder
		var got []string
		for _, r := range tc.input {
			keys, pasted := decoder.feed(r, false)
			if pasted != "" {
				t.Fatalf("input %q produced paste %q", tc.input, pasted)
			}
			got = append(got, keys...)
		}
		got = append(got, decoder.flush()...)
		if !slices.Equal(got, tc.want) {
			t.Errorf("input %q: got %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestEditorMetaKeys(t *testing.T) {
	var decoder keyDecoder
	for _, r := range "bfd\u00a0\u3000\x7f\b" {
		for _, ch := range []rune{'\x1b', r} {
			keys, pasted := decoder.feed(ch, true)
			if len(keys) > 0 || pasted != "" {
				t.Fatalf("Meta+%q dispatched %q, paste %q", r, keys, pasted)
			}
		}
	}
	if keys := decoder.flush(); len(keys) > 0 {
		t.Fatalf("Meta key left pending keys %q", keys)
	}
}

func TestNoteEditorTerminalKeys(t *testing.T) {
	for _, tc := range []struct {
		sequence string
		key      string
		shift    bool
	}{
		{"\r", "\r", false}, {"\n", "\n", false},
		{"\x1b\r", "newline", false}, {"\x1b\n", "newline", false},
		{"\x1b[13;2u", "newline", true}, {"\x1b[13;3u", "newline", false},
		{"\x1b[27;2;13~", "newline", true}, {"\x1b[27;3;13~", "newline", false},
		{"\x1b[13;194u", "newline", true}, {"\x1b[57414;2u", "newline", true},
		{"\x1b[?1u", "", true}, {"\x1b[?0u", "", false},
		{"\x1b[13u", "\r", false}, {"\x1b[27u", "escape", false},
		{"\x1b[13;5u", "", false}, {"\x1b[27;5;13~", "", false},
		{"\x1b[99;5u", "\x03", false}, {"\x1b[100;5u", "\x04", false},
		{"\x1b[117;69u", "\x15", false}, {"\x1b[122;5u", "\x1a", false},
		{"\x1b[100;3u", "", false}, {"\x1b[13;2:3u", "", false},
		{"\x1b[1;65D", "left", false}, {"\x1b[3;129~", "delete", false},
		{"\x1b[57418;65u", "right", false}, {"\x1b[127;5u", "\b", false},
	} {
		var d keyDecoder
		var keys []string
		for _, r := range tc.sequence {
			k, text := d.feed(r, true)
			if text != "" {
				t.Fatalf("%q produced paste %q", tc.sequence, text)
			}
			keys = append(keys, k...)
		}
		keys = append(keys, d.flush()...)
		if len(keys) > 1 || strings.Join(keys, "") != tc.key || d.shiftEnter != tc.shift {
			t.Errorf("%q: keys %q, shift %v; want %q, %v", tc.sequence, keys, d.shiftEnter, tc.key, tc.shift)
		}
	}
}

func TestBracketedPaste(t *testing.T) {
	const start, end = "\x1b[200~", "\x1b[201~"
	const payload = "first\r\nsecond\rthird\ndyq\x03\t\x1b[A"
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/f.go", "line\n")
	review, err := loadReview(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	book := &notebook{dir: dir}
	b := newBrowser(review, book)
	if err := b.openFile(0); err != nil {
		t.Fatal(err)
	}
	var decoder keyDecoder
	paste := func() {
		t.Helper()
		var inserted int
		for _, r := range start + payload + end {
			keys, text := decoder.feed(r, b.editing)
			if len(keys) != 0 {
				t.Fatalf("paste dispatched keys %q", keys)
			}
			if b.pasteNote(text) {
				inserted++
			}
		}
		if b.editing && inserted != 1 || !b.editing && inserted != 0 {
			t.Fatalf("paste inserted %d times, editing=%t", inserted, b.editing)
		}
	}
	paste()
	b.deleting = &note{}
	paste()
	if b.deleting == nil || b.view != diffScreen {
		t.Fatal("paste changed the active view or deletion prompt")
	}
	b.deleting = nil
	b.startInput("1: αω", note{})
	b.handleInputKey("left")
	paste()
	const want = "αfirst\nsecond\nthird\ndyq\x03\t\x1b[Aω"
	if b.input != "1: "+want || b.inputPos != len(b.input)-len("ω") || len(book.notes) != 0 {
		t.Fatalf("draft %q, caret %d, saved %d notes", b.input, b.inputPos, len(book.notes))
	}
	b.key("\r", 10)
	if b.editing || len(book.notes) != 1 || book.notes[0].Comment != want {
		t.Fatalf("explicit Enter: saved %+v, editing=%t", book.notes, b.editing)
	}
}

func TestInterruptedPaste(t *testing.T) {
	var d keyDecoder
	feed := func(s string) string {
		t.Helper()
		var result string
		for _, r := range s {
			keys, pasted := d.feed(r, true)
			if len(keys) > 0 {
				t.Fatalf("paste dispatched %q", keys)
			}
			result += pasted
		}
		return result
	}
	feed("\x1b[200~first")
	d.flush()
	const tail = "\x03\x03\x1b[99;5udy\nq\x04\x1a\x1b\r\x1b[13;2u\x1b[20"
	if got := feed(tail + pasteEnd); got != "first"+tail {
		t.Fatalf("resumed paste %q", got)
	}
	for _, interrupt := range []string{"\x03", "\x03\x03", "\x1b[99;5u", "\x1b[99;69u\x1b[99;69u", "\x03\x1b[99;5u\x03"} {
		d = keyDecoder{}
		feed("\x1b[200~unfinished")
		d.flush()
		feed(interrupt)
		if got := d.flush(); !slices.Equal(got, []string{"\x03"}) {
			t.Fatalf("interrupting a stalled paste with %q: %q", interrupt, got)
		}
	}
}

func TestPasteLimit(t *testing.T) {
	var d keyDecoder
	for _, r := range "\x1b[200~" + strings.Repeat("é", pasteLimit/2) {
		d.feed(r, true)
	}
	if d.paste.oversized {
		t.Fatal("discarded a paste at the limit")
	}
	for _, r := range "\x1b[20q\x03\n" + pasteEnd {
		keys, text := d.feed(r, true)
		if len(keys) > 0 || text != "" {
			t.Fatalf("oversized paste produced keys %q and %d bytes", keys, len(text))
		}
	}
	if keys, _ := d.feed('q', false); !slices.Equal(keys, []string{"q"}) {
		t.Fatal("keyboard still in paste mode after its closing marker")
	}
}

func TestClipboardTimeout(t *testing.T) {
	name := "pbcopy"
	if runtime.GOOS != "darwin" {
		name = "wl-copy"
		t.Setenv("WAYLAND_DISPLAY", "test")
		t.Setenv("DISPLAY", "")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexec sleep 10\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if err := writeClipboard("text"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled clipboard utility: %v", err)
	}
}
