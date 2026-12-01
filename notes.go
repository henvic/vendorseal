package main

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const notesDir = ".vendorseal/notes"

type invalidNote string

func (e invalidNote) Error() string { return string(e) }

type noteConflict string

func (e noteConflict) Error() string { return string(e) }

type note struct {
	filename string
	Path     string `json:"path"`
	Patch    string `json:"patchSHA256"`
	Old      bool   `json:"old,omitempty"`
	Start    int    `json:"start"`
	End      int    `json:"end"`
	Comment  string `json:"comment"`
	Tool     string `json:"tool,omitempty"`
	Model    string `json:"model,omitempty"`
	Edited   bool   `json:"edited,omitempty"`
	Resolved bool   `json:"resolved,omitempty"`
}

var toolIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Brackets appear in Claude's extended-context model aliases.
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+\[\]-]{0,127}$`)

func (n note) validTool() bool {
	return toolIDPattern.MatchString(n.Tool) && (n.Model == "" || modelIDPattern.MatchString(n.Model))
}

func (n note) location() string {
	label := strconv.Itoa(n.Start)
	if n.Start != n.End {
		label += "-" + strconv.Itoa(n.End)
	}
	if n.Old {
		label = "old " + label
	}
	return label
}

func (n note) String() string {
	return n.location() + ": " + n.Comment
}

func (n note) toolLabel() string {
	if n.Tool == "" {
		return ""
	}
	label := n.Tool
	if n.Model != "" {
		label += " · " + n.Model
	}
	if n.Edited {
		label += ", edited"
	}
	return label
}

func (n note) displayString() string {
	text := n.String()
	if label := n.toolLabel(); label != "" {
		text = "[" + label + "] " + text
	}
	if n.Resolved {
		text = "[resolved] " + text
	}
	return text
}

const noteRule = "│"

func (n note) covers(oldLine, newLine int) bool {
	line := newLine
	if n.Old {
		line = oldLine
	}
	return line > 0 && line >= n.Start && line <= n.End
}

func noteGutter(notes []note, oldLine, newLine int) string {
	for _, n := range notes {
		if n.covers(oldLine, newLine) {
			return noteRule
		}
	}
	return " "
}

func (n note) lines() iter.Seq[string] {
	return strings.SplitSeq(strings.ReplaceAll("Note "+n.displayString(), "\r\n", "\n"), "\n")
}

// Keep intentional line breaks, while escaping terminal controls in each line.
func (n note) displayLines() iter.Seq[string] {
	return func(yield func(string) bool) {
		for line := range n.lines() {
			if !yield(safeSource(line)) {
				return
			}
		}
	}
}

type noteAnchor struct {
	old  bool
	line int
}

// A range has one inline annotation, above its first line on the reviewed side.
type noteStarts map[noteAnchor][]note

func indexNoteStarts(notes []note) noteStarts {
	starts := make(noteStarts)
	for _, n := range notes {
		if n.Start > 0 {
			key := noteAnchor{old: n.Old, line: n.Start}
			starts[key] = append(starts[key], n)
		}
	}
	return starts
}

func (starts noteStarts) at(oldLine, newLine int) []note {
	old := starts[noteAnchor{old: true, line: oldLine}]
	current := starts[noteAnchor{line: newLine}]
	if len(old) == 0 {
		return current
	}
	if len(current) == 0 {
		return old
	}
	both := slices.Concat(old, current)
	slices.SortStableFunc(both, compareNotes)
	return both
}

type notebook struct {
	dir     string
	notes   []note
	skipped []noteProblem
}

type noteProblem struct {
	filename string
	err      error
}

func (b *notebook) warning() string {
	if b == nil || len(b.skipped) == 0 {
		return ""
	}
	warning := "Incomplete notes · skipped " + b.skipped[0].filename
	if len(b.skipped) > 1 {
		warning += fmt.Sprintf(" and %d more", len(b.skipped)-1)
	}
	return warning
}

func openNotebook(dir string) (*notebook, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	b := &notebook{dir: dir}
	entries, err := fs.ReadDir(root.FS(), notesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		n, err := readNote(root, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue // another session removed this note after ReadDir
		}
		if err != nil {
			b.skipped = append(b.skipped, noteProblem{entry.Name(), err})
			continue
		}
		b.notes = append(b.notes, n)
	}
	return b, nil
}

func readNote(root *os.Root, filename string) (note, error) {
	path := notesDir + "/" + filename
	data, err := root.ReadFile(path)
	if err != nil {
		return note{}, err
	}
	// Older notebooks recorded the first tool-generated notes using AI-specific keys.
	var record struct {
		note
		AI       string `json:"ai"`
		AIModel  string `json:"aiModel"`
		AIEdited bool   `json:"aiEdited"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return note{}, fmt.Errorf("%s: %w", path, err)
	}
	n := record.note
	n.filename = filename
	if record.AI != "" || record.AIModel != "" || record.AIEdited {
		if n.Tool != "" || n.Model != "" || n.Edited {
			return note{}, fmt.Errorf("%s: mixed tool and legacy AI note provenance", path)
		}
		n.Tool, n.Model, n.Edited = record.AI, record.AIModel, record.AIEdited
	}
	if !strings.HasPrefix(n.Path, "vendor/") || !fs.ValidPath(n.Path) {
		return note{}, fmt.Errorf("%s: invalid vendored path", path)
	}
	if digest, err := hex.DecodeString(n.Patch); err != nil || len(digest) != sha256.Size {
		return note{}, fmt.Errorf("%s: invalid patchSHA256", path)
	}
	if n.Start < 1 || n.End < n.Start || strings.TrimSpace(n.Comment) == "" {
		return note{}, fmt.Errorf("%s: invalid line range or empty comment", path)
	}
	if (n.Tool != "" || n.Edited || n.Model != "") && !n.validTool() {
		return note{}, fmt.Errorf("%s: invalid tool note provenance", path)
	}
	return n, nil
}

func patchID(patch string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(patch)))
}

func (b *notebook) For(c change, patch string) []note {
	return b.matching(c.Path, patchID(patch))
}

func (b *notebook) matching(path, id string) []note {
	var notes []note
	for _, n := range b.notes {
		if n.Path == path && n.Patch == id {
			notes = append(notes, n)
		}
	}
	slices.SortStableFunc(notes, compareNotes)
	return notes
}

func compareNotes(a, b note) int {
	if order := cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(b.End, a.End)); order != 0 {
		return order
	}
	if a.Old != b.Old {
		if a.Old {
			return -1
		}
		return 1
	}
	return cmp.Compare(a.filename, b.filename)
}

type reviewNote struct {
	file int // index in review.Files
	note int // index in notebook.notes
}

func (b *notebook) reviewNotes(r *review) ([]reviewNote, int, error) {
	byPath := make(map[string][]int)
	for i, n := range b.notes {
		byPath[n.Path] = append(byPath[n.Path], i)
	}
	var list []reviewNote
	var changed int
	for i, c := range r.Files {
		indices := byPath[c.Path]
		if c.Status == "=" || len(indices) == 0 {
			continue
		}
		view, err := r.File(c)
		if errors.Is(err, errReviewChanged) {
			changed++
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		for _, j := range indices {
			if b.notes[j].Patch == view.PatchID {
				list = append(list, reviewNote{file: i, note: j})
			}
		}
	}
	b.sortReviewNotes(list)
	return list, changed, nil
}

func (b *notebook) sortReviewNotes(list []reviewNote) {
	slices.SortFunc(list, func(a, c reviewNote) int {
		return cmp.Or(cmp.Compare(a.file, c.file), compareNotes(b.notes[a.note], b.notes[c.note]))
	})
}

var (
	notePattern = regexp.MustCompile(`(?s)^([0-9]+)(?:-([0-9]+))?(?::|[ \t]+)(.+)$`)
	hunkPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
)

// An omitted count in a unified diff header denotes a single line.
func parseHunk(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	m := hunkPattern.FindStringSubmatch(line)
	if m == nil {
		return
	}
	nums := [4]int{0, 1, 0, 1}
	for i, s := range m[1:] {
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], nums[3], true
}

func parseNote(c change, patch, input string) (note, error) {
	input, old := strings.CutPrefix(strings.TrimSpace(input), "old ")
	m := notePattern.FindStringSubmatch(strings.TrimSpace(input))
	if m == nil || strings.TrimSpace(m[3]) == "" {
		return note{}, invalidNote("enter a line and comment, e.g. 14: comment or 14-18: comment")
	}
	start, err := strconv.Atoi(m[1])
	if err != nil || start < 1 {
		return note{}, invalidNote("line numbers start at 1 and must fit in an integer")
	}
	end := start
	if m[2] != "" {
		end, err = strconv.Atoi(m[2])
		if err != nil || end < start {
			return note{}, invalidNote("invalid ending line")
		}
	}
	n := note{Path: c.Path, Old: old || c.Status == "D", Start: start, End: end, Comment: strings.TrimSpace(m[3])}
	for line := range strings.SplitSeq(patch, "\n") {
		from, count, to, size, ok := parseHunk(line)
		if n.Old {
			to, size = from, count
		}
		if ok && start >= to && end-to < size {
			n.Patch = patchID(patch)
			return n, nil
		}
	}
	return note{}, invalidNote("choose lines within one displayed diff hunk (use 'old ' for base lines)")
}

func (b *notebook) Add(c change, patch, input string) error {
	n, err := parseNote(c, patch, input)
	if err != nil {
		return err
	}
	n.filename = rand.Text() + ".json"
	if err := b.update(n.filename, nil, &n); err != nil {
		return err
	}
	b.notes = append(b.notes, n)
	return nil
}

// The name identifies the original finding, even if a human later edits its
// text or line range. Creating under the note lock also deduplicates across
// separately opened notebooks without replacing another session's edits.
func (b *notebook) AddToolNotes(c change, patch string, notes []note) (int, error) {
	id := patchID(patch)
	for _, n := range notes {
		if n.Path != c.Path || n.Patch != id || !n.validTool() || n.Edited || n.Resolved {
			return 0, invalidNote("tool finding does not match this review")
		}
	}
	added := 0
	for _, n := range notes {
		identity := strings.Join([]string{n.Path, n.Patch, n.Tool, n.String()}, "\x00")
		if n.Model != "" {
			identity += "\x00" + n.Model
		}
		prefix := "tool-"
		switch n.Tool {
		case "codex", "claude", "agy", "agent":
			// These tools already have notes and locks under the original filenames.
			prefix = "ai-"
		}
		n.filename = fmt.Sprintf("%s%x.json", prefix, sha256.Sum256([]byte(identity)))
		if err := b.update(n.filename, nil, &n); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return added, err
		}
		b.notes = append(b.notes, n)
		added++
	}
	return added, nil
}

func (b *notebook) Edit(original note, c change, patch, input string) error {
	n, err := parseNote(c, patch, input)
	if err != nil {
		return err
	}
	if n.Path != original.Path || n.Patch != original.Patch {
		return noteConflict("note no longer matches this review")
	}
	n.filename = original.filename
	n.Tool = original.Tool
	n.Model = original.Model
	n.Edited = original.Edited || (n.Tool != "" && n.String() != original.String())
	n.Resolved = original.Resolved
	return b.replace(original, n)
}

func (b *notebook) SetResolved(original note, resolved bool) error {
	n := original
	n.Resolved = resolved
	return b.replace(original, n)
}

func (b *notebook) replace(original, n note) error {
	i := slices.Index(b.notes, original)
	if i < 0 || original.filename == "" {
		return noteConflict("note no longer matches this review")
	}
	if err := b.update(original.filename, &original, &n); err != nil {
		return err
	}
	b.notes[i] = n
	return nil
}

func (b *notebook) Delete(original note) error {
	i := slices.Index(b.notes, original)
	if i < 0 || original.filename == "" {
		return noteConflict("note no longer matches this review")
	}
	if err := b.update(original.filename, &original, nil); err != nil {
		return err
	}
	b.notes = slices.Delete(b.notes, i, i+1)
	return nil
}

func (b *notebook) update(filename string, original, replacement *note) error {
	root, err := os.OpenRoot(b.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(notesDir, 0700); err != nil {
		return err
	}
	path := notesDir + "/" + filename
	// Edits and deletions take the same exclusive lock before comparing the
	// saved record. A replacement is staged in the lock file and renamed.
	tmp := path + ".tmp"
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, fs.ErrExist) {
		return noteConflict(fmt.Sprintf("note update already in progress; retry, or remove %s if its writer has exited", tmp))
	}
	if err != nil {
		return fmt.Errorf("start note update: %w", err)
	}
	published := false
	defer func() {
		if !published {
			f.Close()
			root.Remove(tmp)
		}
	}()
	if original != nil {
		current, err := readNote(root, filename)
		if errors.Is(err, fs.ErrNotExist) {
			return noteConflict("note was removed in another session; reopen the review")
		}
		if err != nil {
			return err
		}
		if current != *original {
			return noteConflict("note changed in another session; reopen the review")
		}
	} else if info, err := root.Lstat(path); err == nil {
		// Tool findings have stable names across runs. Check under the same
		// per-note lock used for edits, so a rerun can never replace an edit.
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular note file", path)
		}
		if replacement.Tool != "" {
			current, err := readNote(root, filename)
			if err != nil {
				return err
			}
			// Resolution is a reviewer's decision and does not change the original finding.
			current.Resolved = false
			if current.Path != replacement.Path || current.Patch != replacement.Patch || current.Tool != replacement.Tool || current.Model != replacement.Model ||
				(!current.Edited && current != *replacement) {
				return noteConflict("existing note conflicts with the original tool finding")
			}
		}
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if replacement == nil {
		return root.Remove(path)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(replacement); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmp, path); err != nil {
		return err
	}
	published = true
	return nil
}
