//go:build unix

package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

func writeClipboard(path tool.Path, text string) error {
	var commands [][]string
	if runtime.GOOS == "darwin" {
		commands = [][]string{{"pbcopy"}}
	} else {
		if os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("WAYLAND_SOCKET") != "" {
			commands = append(commands, []string{"wl-copy"})
		}
		if os.Getenv("DISPLAY") != "" {
			commands = append(commands, []string{"xclip", "-selection", "clipboard"}, []string{"xsel", "--clipboard", "--input"})
		}
		if len(commands) == 0 {
			return errors.New("clipboard requires a Wayland or X11 session")
		}
	}
	var failures []string
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, args := range commands {
		cmd, err := path.HelperCommand(ctx, args[0], args[1:]...)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		cmd.WaitDelay = 250 * time.Millisecond
		cmd.Stdin = strings.NewReader(text)
		// Clipboard owners may fork and keep their output descriptors open.
		// Leave stdout and stderr on the null device so Run can return.
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("clipboard timed out: %w", ctx.Err())
			}
			failures = append(failures, fmt.Sprintf("%s: %v", args[0], err))
			continue
		}
		return nil
	}
	return fmt.Errorf("copy to clipboard: %s", strings.Join(failures, "; "))
}

// TerminalDevices reports whether standard input and output are character devices.
func TerminalDevices() bool {
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		info, err := f.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false
		}
	}
	return true
}

// Interactive reports whether standard input and output support terminal controls.
// It runs stty using the trusted helper path for the reviewed repository.
func Interactive(ctx context.Context, path tool.Path) bool {
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		if _, err := stty(ctx, path, f, "-g"); err != nil {
			return false
		}
	}
	return true
}

func stty(ctx context.Context, path tool.Path, f *os.File, args ...string) (string, error) {
	cmd, err := path.HelperCommand(ctx, "stty", args...)
	if err != nil {
		return "", err
	}
	cmd.Stdin = f
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

var terminalKeys = map[string]string{
	"[A": "up", "[B": "down", "[C": "right", "[D": "left",
	"[1;2A": "shiftUp", "[1;2B": "shiftDown",
	"[1;3A": "altUp", "[1;3B": "altDown",
	"\x1b[A": "altUp", "\x1b[B": "altDown", "\x1bOA": "altUp", "\x1bOB": "altDown",
	"OA": "up", "OB": "down", "OC": "right", "OD": "left",
	"[H": "home", "[F": "end", "OH": "home", "OF": "end",
	"[1~": "home", "[4~": "end", "[7~": "home", "[8~": "end", "[5~": "pageUp", "[6~": "pageDown",
	"[3~": "delete",
}

type keyDecoder struct {
	pending    string
	paste      *bracketedPaste
	shiftEnter bool
	editorKeys bool
}

// Request disambiguated Enter only in the editor. After resume, wait for
// an interrupted paste to end before the terminal can reply to our query.
func (d *keyDecoder) setEditorKeys(w io.Writer, enable bool) error {
	if d.editorKeys == enable || enable && d.paste != nil {
		return nil
	}
	d.editorKeys = enable
	seq := "\x1b[<u"
	if enable {
		seq = "\x1b[>1u\x1b[?u"
	}
	_, err := io.WriteString(w, seq)
	return err
}

// Kitty CSI-u and xterm modifyOtherKeys both identify a key and its modifiers.
// Caps Lock and Num Lock can accompany any key in the kitty protocol.
func reportedKey(seq string) (code int, mods int, final byte) {
	if len(seq) < 3 || seq[0] != '[' {
		return 0, 0, 0
	}
	final = seq[len(seq)-1]
	key, modifier, _ := strings.Cut(seq[1:len(seq)-1], ";")
	if key == "27" && final == '~' {
		modifier, key, _ = strings.Cut(modifier, ";")
		final = 'u'
	}
	code, err := strconv.Atoi(key)
	if err != nil {
		return 0, 0, 0
	}
	if modifier != "" {
		m, err := strconv.Atoi(modifier)
		if err != nil || m < 1 {
			return 0, 0, 0
		}
		mods = (m - 1) &^ (64 | 128)
	}
	return code, mods, final
}

func (d *keyDecoder) reported(seq string, editing bool) string {
	if key := terminalKeys[seq]; key != "" {
		return key
	}
	if strings.HasPrefix(seq, "[?") && strings.HasSuffix(seq, "u") {
		flags, err := strconv.Atoi(seq[2 : len(seq)-1])
		if err == nil && flags&1 != 0 {
			d.shiftEnter = true
		}
		return ""
	}
	code, mods, final := reportedKey(seq)
	if final == 0 {
		return ""
	}
	if final != 'u' {
		// Lock modifiers can change a left arrow from CSI D to CSI 1;65D.
		param := strconv.Itoa(code)
		if mods != 0 {
			param += ";" + strconv.Itoa(mods+1)
		} else if code == 1 && final != '~' {
			param = ""
		}
		return terminalKeys["["+param+string(final)]
	}
	switch mods {
	case 0:
		// Kitty's keypad block runs from KP_0 through KP_SEPARATOR.
		const keypad = "0123456789./*-+\r=,"
		if code >= 57399 && code < 57399+len(keypad) {
			return string(keypad[code-57399])
		}
		switch code {
		case 13:
			return "\r"
		case 27:
			return "escape"
		case 9, 127:
			return string(rune(code))
		case 57417, 57418, 57419, 57420, 57421, 57422, 57423, 57424: // keypad navigation
			return [...]string{"left", "right", "up", "down", "pageUp", "pageDown", "home", "end"}[code-57417]
		case 57426:
			return "delete"
		}
	case 1, 2: // Shift or Alt
		if editing && (code == 13 || code == 57414) {
			d.shiftEnter = d.shiftEnter || mods == 1
			return "newline"
		}
	case 4: // Ctrl
		switch {
		case code >= 'a' && code <= 'z':
			return string(rune(code - 'a' + 1))
		case code == '[':
			return "escape"
		case code == 127:
			return "\b"
		}
	}
	return ""
}

const pasteLimit = 1 << 20 // bytes
const pasteEnd = "\x1b[201~"

type bracketedPaste struct {
	text      strings.Builder
	end       int    // matched bytes of pasteEnd
	discard   string // status to display when discarded paste ends
	idle      bool
	interrupt bool   // Ctrl+C after a pause; wait for more paste data before quitting
	probe     string // possible CSI-u Ctrl+C after a pause
}

func (p *bracketedPaste) feed(r rune) bool {
	switch {
	case p.probe != "":
		p.probe += string(r)
		if p.probe != "\x1b[" && !(len(p.probe) < 20 && (r >= '0' && r <= '9' || r == ';')) {
			code, mods, final := reportedKey(p.probe[1:])
			p.interrupt = final == 'u' && code == 'c' && mods == 4
			p.probe = ""
		}
	case (p.idle || p.interrupt) && r == '\x1b':
		p.probe = "\x1b"
	default:
		p.interrupt = (p.idle || p.interrupt) && r == '\x03'
	}
	p.idle = false
	if r == rune(pasteEnd[p.end]) {
		p.end++
	} else if r == '\x1b' {
		p.end = 1
	} else {
		p.end = 0
	}
	if p.discard == "" {
		p.text.WriteRune(r)
		if p.text.Len()-p.end > pasteLimit {
			p.text.Reset()
			p.discard = "Paste exceeded 1 MiB and was discarded"
		}
	}
	return p.end == len(pasteEnd)
}

// Drop interrupted input on suspend. A paste already in progress can still
// deliver its tail after resume, so consume through its closing marker.
func (d *keyDecoder) suspend() {
	d.pending = ""
	if p := d.paste; p != nil {
		d.paste = &bracketedPaste{end: p.end, idle: true, discard: "Interrupted paste discarded"}
	}
}

// A timeout distinguishes one or two Escape presses from the prefix of a
// terminal key. Inside a paste, only an isolated Ctrl+C can interrupt it.
func (d *keyDecoder) flush() []string {
	if d.paste != nil {
		if d.paste.interrupt {
			return []string{"\x03"}
		}
		d.paste.probe = ""
		d.paste.idle = true
		return nil
	}
	seq := d.pending
	d.pending = ""
	switch seq {
	case "\x1b":
		return []string{"escape"}
	case "\x1b\x1b":
		return []string{"escape", "escape"}
	}
	return nil
}

// feed returns completed keystrokes or the text of a completed bracketed paste.
// Paste text stays out of key dispatch, even when it contains terminal controls.
func (d *keyDecoder) feed(r rune, editing bool) (keys []string, pasted string) {
	if p := d.paste; p != nil {
		if p.feed(r) {
			d.paste = nil
			return nil, strings.TrimSuffix(p.text.String(), pasteEnd)
		}
		return nil, ""
	}
	if r == '\x1b' {
		switch d.pending {
		case "\x1b":
			d.pending += "\x1b"
		case "\x1b\x1b":
			return []string{"escape"}, "" // the last two may still introduce an Alt key
		default:
			d.pending = "\x1b"
		}
		return nil, ""
	}
	switch d.pending {
	case "":
		return []string{string(r)}, ""
	case "\x1b", "\x1b\x1b":
		if r == '[' || r == 'O' {
			d.pending += string(r)
			return nil, ""
		}
		if editing && d.pending == "\x1b" && (r == '\r' || r == '\n') {
			d.pending = ""
			return []string{"newline"}, ""
		}
		if editing && d.pending == "\x1b" && (unicode.IsGraphic(r) || r == '\x7f' || r == '\b') {
			// Some terminals encode Meta+letter and Meta+Backspace as Esc
			// followed by the ordinary character. Keep the draft open.
			d.pending = ""
			return nil, ""
		}
		return append(d.flush(), string(r)), ""
	}
	// Consume parameter and intermediate bytes through the final byte,
	// even when the sequence is longer than any recognized key.
	if r >= ' ' && r <= '?' {
		if len(d.pending) < 24 {
			d.pending += string(r)
		}
		return nil, ""
	}
	seq := d.pending[1:] + string(r)
	d.pending = ""
	if r < ' ' || r > '~' {
		return []string{string(r)}, ""
	}
	if strings.HasPrefix(seq, "\x1b") {
		if key := terminalKeys[seq]; key != "" { // legacy Alt+arrow
			return []string{key}, ""
		}
	}
	seq, escaped := strings.CutPrefix(seq, "\x1b")
	if seq == "[200~" {
		d.paste = new(bracketedPaste)
		if escaped {
			return []string{"escape"}, ""
		}
	} else if key := d.reported(seq, editing); key != "" {
		if escaped {
			return []string{"escape", key}, ""
		}
		return []string{key}, ""
	}
	return nil, ""
}

// Run browses the selected files and their notes in an interactive terminal.
func Run(ctx context.Context, r *review.Session, files []review.Change, notes *review.Notebook, helpers tool.Path, module string) error {
	b := newBrowser(ctx, r, files, notes, func(text string) error { return writeClipboard(helpers, text) })
	b.module = module
	if (len(files) == 0 || b.allFiles) && len(notes.Notes) > 0 {
		if err := b.openNoteList(-1, -1, nil); err != nil {
			return err
		}
		if len(b.allNotes) == 0 && len(b.otherNotes) > 0 {
			b.view = otherNotesScreen
		} else if len(b.allNotes) == 0 {
			b.view = moduleScreen
		}
	}
	return b.runTerminal(helpers)
}

func (b *browser) runTerminal(helpers tool.Path) (err error) {
	ctx := b.ctx
	// Restore the terminal before waiting for a provider to shut down.
	defer b.stopAI()
	state, err := stty(ctx, helpers, os.Stdin, "-g")
	if err != nil {
		return fmt.Errorf("read terminal settings: %w", err)
	}
	stop, resize, suspend := make(chan os.Signal, 1), make(chan os.Signal, 1), make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGHUP)
	signal.Notify(resize, syscall.SIGWINCH)
	signal.Notify(suspend, syscall.SIGTSTP)
	defer signal.Stop(stop)
	defer signal.Stop(resize)
	defer signal.Stop(suspend)
	var decoder keyDecoder
	var active bool
	enter := func() error {
		active = true
		if _, err := stty(ctx, helpers, os.Stdin, "-icanon", "-echo", "-isig", "-ixon", "-icrnl", "-inlcr", "-igncr", "-opost", "min", "1", "time", "0"); err != nil {
			return err
		}
		_, err := fmt.Fprint(os.Stdout, "\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[?2004h\x1b[2J")
		return err
	}
	leave := func() error {
		if !active {
			return nil
		}
		active = false
		keysErr := decoder.setEditorKeys(os.Stdout, false)
		_, screenErr := fmt.Fprint(os.Stdout, "\x1b[?2004l\x1b[0m\x1b[?25h\x1b[?7h\x1b[?1049l")
		_, ttyErr := stty(context.WithoutCancel(ctx), helpers, os.Stdin, state)
		return errors.Join(keysErr, screenErr, ttyErr)
	}
	defer func() {
		if restoreErr := leave(); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore terminal: %w", restoreErr))
		}
	}()
	if err := enter(); err != nil {
		return err
	}

	rows, cols := 24, 80
	measure := func() {
		size, err := stty(ctx, helpers, os.Stdout, "size")
		var h, w int
		if n, _ := fmt.Sscan(size, &h, &w); err == nil && n == 2 && h > 0 && w > 0 {
			rows, cols = h, w
		}
	}
	measure()

	keys := make(chan rune, 64)
	failed := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	reader := bufio.NewReader(os.Stdin)
	go func() {
		for {
			r, _, err := reader.ReadRune()
			if err != nil {
				failed <- err
				return
			}
			select {
			case keys <- r:
			case <-done:
				return
			}
		}
	}()

	const escDelay = 150 * time.Millisecond
	const pasteDelay = 2 * time.Second
	timer := time.NewTimer(escDelay)
	timer.Stop()
	defer timer.Stop()
	var timeout <-chan time.Time
	redraw := true
	for {
		if err := decoder.setEditorKeys(os.Stdout, b.editing); err != nil {
			return err
		}
		if redraw {
			if err := b.render(os.Stdout, rows, cols); err != nil {
				return err
			}
			redraw = false
		}
		var decoded []string
		select {
		case result := <-b.aiResults():
			b.finishAI(result)
			redraw = true
		case <-ctx.Done():
			return ctx.Err()
		case sig := <-stop:
			return fmt.Errorf("received %s", sig)
		case <-suspend:
			decoded = []string{"\x1a"} // handle SIGTSTP just like Ctrl+Z
		case <-resize:
			measure()
			redraw = true
		case err := <-failed:
			return err
		case <-timeout:
			decoded = decoder.flush()
			if decoder.paste != nil && decoder.paste.idle {
				b.status = "Waiting for end of paste   ·   Ctrl+C to quit"
				redraw = true
			}
			timeout = nil
		case r := <-keys:
			paste := decoder.paste
			wasInterrupt := paste != nil && paste.interrupt
			if paste != nil && paste.idle {
				b.status = ""
				redraw = true
			}
			var pasted string
			decoded, pasted = decoder.feed(r, b.editing)
			if b.shiftEnter != decoder.shiftEnter {
				b.shiftEnter = decoder.shiftEnter
				redraw = true
			}
			if b.pasteNote(pasted) {
				redraw = true
			}
			if paste != nil && paste.discard != "" && decoder.paste == nil {
				b.status = paste.discard
				redraw = true
			}
			if decoder.pending != "" || decoder.paste != nil {
				delay := escDelay
				if decoder.paste != nil && !decoder.paste.interrupt {
					delay = pasteDelay
				}
				if !(wasInterrupt && paste.interrupt) {
					timer.Reset(delay)
				}
				timeout = timer.C
			} else if timeout != nil {
				timer.Stop()
				timeout = nil
			}
		}
		for _, key := range decoded {
			if key == "\x1a" {
				timer.Stop()
				timeout = nil
				decoder.suspend()
				if err := suspendProcess(ctx, stop, leave); err != nil {
					return err
				}
				if err := enter(); err != nil {
					return err
				}
				measure()
				if decoder.paste != nil {
					b.status = "Waiting for end of interrupted paste   ·   Ctrl+C to quit"
				}
				redraw = true
				continue
			}
			if b.key(key, max(1, rows-3)) {
				return nil
			}
			redraw = true
		}
	}
}

// Wait for signal delivery as well as rescheduling. When a job is terminated
// while stopped, the shell also sends SIGCONT so it can process the shutdown.
func suspendProcess(ctx context.Context, hangup <-chan os.Signal, leave func() error) error {
	// Observe termination directly while leaving the terminal and while
	// stopped. The context's signal goroutine may still be waiting to run.
	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(shutdown)
	interrupted := func() error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sig := <-hangup:
			return fmt.Errorf("received %s", sig)
		case sig := <-shutdown:
			return fmt.Errorf("received %s", sig)
		default:
			return nil
		}
	}
	if err := leave(); err != nil {
		return err
	}
	if err := interrupted(); err != nil {
		return err
	}
	continued := make(chan os.Signal, 1)
	signal.Notify(continued, syscall.SIGCONT)
	defer signal.Stop(continued)
	if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
		return err
	}
	<-continued
	// Finish delivery of pending shutdown signals before re-entering the TUI.
	signal.Stop(shutdown)
	return interrupted()
}
