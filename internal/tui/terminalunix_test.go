//go:build unix

package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestRunReportsTerminalRestoreFailure(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case "$1" in
	-g) echo saved-state ;;
	saved-state) echo restored >> "$VENDORSEAL_TEST_RESTORES"; exit 42 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "stty"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	helpers := tool.SearchPath(t.TempDir())
	out, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()

	for _, action := range []string{"quit", "EOF", "suspend", "quit with AI running"} {
		t.Run(action, func(t *testing.T) {
			restores := filepath.Join(t.TempDir(), "restores")
			t.Setenv("VENDORSEAL_TEST_RESTORES", restores)
			in, keys, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			stdin := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = stdin }()
			if action == "EOF" {
				err = keys.Close()
			} else {
				defer keys.Close()
				key := "q"
				if action == "suspend" {
					key = "\x1a"
				}
				_, err = keys.WriteString(key)
			}
			if err != nil {
				t.Fatal(err)
			}
			if action == "quit with AI running" {
				b := newTestBrowser(&review.Session{}, &review.Notebook{})
				b.ai = &aiReview{ctx: t.Context(), done: make(chan aiResult, 1)}
				b.ai.cancel = func() {
					// The provider can take arbitrarily long to finish after cancellation.
					if _, err := os.Stat(restores); err != nil {
						t.Error("AI cleanup started before terminal restoration")
					}
					b.ai.done <- aiResult{}
				}
				err = b.runTerminal(helpers)
			} else {
				err = Run(t.Context(), &review.Session{}, nil, &review.Notebook{}, helpers, "")
			}
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exit.ExitCode() != 42 || errors.Is(err, io.EOF) != (action == "EOF") {
				t.Errorf("Run returned %v", err)
			}
			if data, err := os.ReadFile(restores); err != nil || string(data) != "restored\n" {
				t.Errorf("terminal restore calls = %q, err = %v", data, err)
			}
		})
	}
}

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
		{"\x1b[57399u", "0", false}, {"\x1b[57408;129u", "9", false},
		{"\x1b[57409u", ".", false}, {"\x1b[57410u", "/", false}, {"\x1b[57411u", "*", false},
		{"\x1b[57412u", "-", false}, {"\x1b[57413u", "+", false}, {"\x1b[57415u", "=", false},
		{"\x1b[57416u", ",", false}, {"\x1b[57411;5u", "", false},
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
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/f.go", "line\n")
	session, err := openFixture(t, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	book := &review.Notebook{Dir: dir}
	b := newTestBrowser(session, book)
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
	b.deleting = &review.Note{}
	paste()
	if b.deleting == nil || b.view != diffScreen {
		t.Fatal("paste changed the active view or deletion prompt")
	}
	b.deleting = nil
	b.startInput("1: αω", review.Note{})
	b.handleInputKey("left")
	paste()
	const want = "αfirst\nsecond\nthird\ndyq\x03\t\x1b[Aω"
	if b.input != "1: "+want || b.inputPos != len(b.input)-len("ω") || len(book.Notes) != 0 {
		t.Fatalf("draft %q, caret %d, saved %d notes", b.input, b.inputPos, len(book.Notes))
	}
	b.key("\r", 10)
	if b.editing || len(book.Notes) != 1 || book.Notes[0].Comment != want {
		t.Fatalf("explicit Enter: saved %+v, editing=%t", book.Notes, b.editing)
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

func TestSuspendDuringPaste(t *testing.T) {
	var d keyDecoder
	for _, r := range "\x1b[200~before" {
		d.feed(r, true)
	}
	d.suspend()
	for _, r := range "dyq\x03\r" + pasteEnd {
		if keys, text := d.feed(r, true); len(keys) != 0 || text != "" {
			t.Fatalf("interrupted paste dispatched %q or inserted %q", keys, text)
		}
	}
	if keys, _ := d.feed('j', false); !slices.Equal(keys, []string{"j"}) {
		t.Fatal("input did not resume after the paste's closing marker")
	}
	d.feed('\x1b', false)
	d.suspend()
	if keys := d.flush(); len(keys) > 0 {
		t.Fatalf("suspend preserved partial escape %q", keys)
	}
}

func TestEditorKeysDuringPaste(t *testing.T) {
	const query = "\x1b[>1u\x1b[?u"
	var d keyDecoder
	checkKeys := func(enable bool, want string) {
		t.Helper()
		var out strings.Builder
		if err := d.setEditorKeys(&out, enable); err != nil || out.String() != want {
			t.Fatalf("set editor keys to %t: wrote %q, want %q, err = %v", enable, out.String(), want, err)
		}
	}
	checkKeys(true, query)
	for _, r := range "\x1b[200~draft" + pasteEnd[:3] {
		d.feed(r, true)
		checkKeys(true, "") // An ordinary paste keeps the editor keyboard mode.
	}
	checkKeys(false, "\x1b[<u") // Leave the alternate screen on suspend.
	d.suspend()
	for _, r := range pasteEnd[3:] {
		checkKeys(true, "") // A query reply here would split the closing marker.
		if keys, text := d.feed(r, true); len(keys) != 0 || text != "" {
			t.Fatalf("interrupted paste emitted %q or %q", keys, text)
		}
	}
	checkKeys(true, query)
	for _, r := range "\x1b[?1u" {
		d.feed(r, true)
	}
	if !d.shiftEnter {
		t.Error("resumed editor did not recognize the terminal's reply")
	}
}

func TestPasteLimit(t *testing.T) {
	var d keyDecoder
	for _, r := range "\x1b[200~" + strings.Repeat("é", pasteLimit/2) {
		d.feed(r, true)
	}
	if d.paste.discard != "" {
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
	if err := writeClipboard(tool.SearchPath(t.TempDir()), "text"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled clipboard utility: %v", err)
	}
}

func TestTerminalHelpersUseReviewedWorktree(t *testing.T) {
	repo, installed := testrepo.New(t), t.TempDir()
	module := filepath.Join(repo, "app")
	testrepo.Write(t, module, "go.mod", "module example.org/app\n")
	local := filepath.Join(repo, "bin")
	clipboard := "wl-copy"
	if runtime.GOOS == "darwin" {
		clipboard = "pbcopy"
	} else {
		t.Setenv("WAYLAND_DISPLAY", "test")
	}
	for _, name := range []string{"stty", clipboard} {
		testrepo.Write(t, local, name, "")
		if err := os.Chmod(filepath.Join(local, name), 0700); err != nil {
			t.Fatal(err)
		}
		testrepo.Write(t, installed, name, "#!/bin/sh\nprintf '%s\\n' \"$PATH\" > \"$0.path\"\n")
		if err := os.Chmod(filepath.Join(installed, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", strings.Join([]string{".", local, installed}, string(os.PathListSeparator)))
	helpers := tool.SearchPath(module)
	if _, err := stty(t.Context(), helpers, os.Stdin, "-g"); err != nil {
		t.Fatal(err)
	}
	if err := writeClipboard(helpers, "test"); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(installed)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"stty", clipboard} {
		got, err := os.ReadFile(filepath.Join(installed, name+".path"))
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%s inherited PATH %q, want %q (%v)", name, got, want, err)
		}
	}
}
