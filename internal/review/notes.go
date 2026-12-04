package review

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const NotesDir = ".vendorseal/notes"

// Allow room for the web editor's 8 MiB request after JSON escaping.
const maxNoteBytes = 64 << 20
const noteTooLarge = InvalidNoteError("note record exceeds 64 MiB")

// InvalidNoteError describes an invalid note or source range.
type InvalidNoteError string

func (e InvalidNoteError) Error() string { return string(e) }

// NoteConflictError signals that a saved note conflicts with the current review or another writer.
type NoteConflictError string

func (e NoteConflictError) Error() string { return string(e) }

// Assessment records the provider's original security assessment, independent
// of edits to the comment and the reviewer's decision.
type Assessment struct {
	RedFlag  bool   `json:"redFlag,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Check    string `json:"check,omitempty"`
}

// Note annotates a line range in either a particular patch or a complete file.
// For a range crossing diff sides, Old identifies the first selected row's
// side. Start and End cover that side, and OtherStart and OtherEnd cover the
// opposite side. Both ranges are inclusive.
type Note struct {
	Assessment
	filename   string
	Path       string    `json:"path"`
	Patch      string    `json:"patchSHA256,omitempty"`
	Source     string    `json:"sourceSHA256,omitempty"`
	Old        bool      `json:"old,omitempty"`
	Start      int       `json:"start"`
	End        int       `json:"end"`
	OtherStart int       `json:"otherStart,omitempty"`
	OtherEnd   int       `json:"otherEnd,omitempty"`
	Comment    string    `json:"comment"`
	CreatedAt  time.Time `json:"createdAt,omitzero"` // UTC, or zero when unknown.
	Tool       string    `json:"tool,omitempty"`
	RunID      string    `json:"runID,omitempty"`
	Model      string    `json:"model,omitempty"`
	Edited     bool      `json:"edited,omitempty"`
	Resolved   bool      `json:"resolved,omitempty"`
}

var toolIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Brackets appear in Claude's extended-context model aliases.
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+=,\[\]-]{0,127}$`)

func (n Note) validTool() bool {
	return toolIDPattern.MatchString(n.Tool) && (n.Model == "" || modelIDPattern.MatchString(n.Model))
}

func (n Note) Location() string {
	label := lineRange(n.Start, n.End)
	if n.OtherStart > 0 {
		other := lineRange(n.OtherStart, n.OtherEnd)
		if n.Old {
			return "old " + label + " → new " + other
		}
		return "new " + label + " → old " + other
	}
	if n.Old {
		label = "old " + label
	}
	return label
}

func lineRange(start, end int) string {
	if start == end {
		return strconv.Itoa(start)
	}
	return strconv.Itoa(start) + "-" + strconv.Itoa(end)
}

func (n Note) String() string {
	return n.Location() + ": " + n.Comment
}

func (n Note) ToolLabel() string {
	if n.Tool == "" {
		return ""
	}
	label := n.Tool
	if n.RedFlag {
		label = "Red flag · " + label
	}
	if n.Model != "" {
		label += " · " + n.Model
	}
	if n.Edited {
		label += ", edited"
	}
	return label
}

// DisplayComment includes the original evidence without adding it to the editable comment.
func (n Note) DisplayComment() string {
	text := n.Comment
	if n.Evidence != "" {
		text += "\nEvidence: " + n.Evidence
	}
	if n.Check != "" {
		text += "\nCheck: " + n.Check
	}
	return text
}

func (n Note) DisplayString() string {
	text := n.Location() + ": " + n.DisplayComment()
	if label := n.ToolLabel(); label != "" {
		text = "[" + label + "] " + text
	}
	if n.Resolved {
		text = "[resolved] " + text
	}
	return text
}

func (n Note) Covers(oldLine, newLine int) bool {
	first, other := newLine, oldLine
	if n.Old {
		first, other = oldLine, newLine
	}
	return first > 0 && first >= n.Start && first <= n.End ||
		other > 0 && other >= n.OtherStart && other <= n.OtherEnd
}

// SideRange returns the inclusive range on one side, or two zeros if absent.
func (n Note) SideRange(old bool) (start, end int) {
	if old == n.Old {
		return n.Start, n.End
	}
	return n.OtherStart, n.OtherEnd
}

// DiffRange returns the note location between two gutters in one hunk.
// Selections on opposite sides cover every numbered row between the endpoints.
func DiffRange(rows []Row, first, last int, firstOld, lastOld bool) (Note, bool) {
	if first > last {
		first, last, firstOld, lastOld = last, first, lastOld, firstOld
	}
	if first < 0 || last >= len(rows) || rows[first].Number(firstOld) <= 0 || rows[last].Number(lastOld) <= 0 {
		return Note{}, false
	}
	if first == last && firstOld != lastOld {
		firstOld, lastOld = false, false
	}
	n := Note{Old: firstOld, Start: rows[first].Number(firstOld)}
	for _, row := range rows[first : last+1] {
		if strings.HasPrefix(row.Text, "@@") {
			return Note{}, false
		}
		if line := row.Number(firstOld); line > 0 {
			n.End = line
		}
		if line := row.Number(lastOld); firstOld != lastOld && line > 0 {
			if n.OtherStart == 0 {
				n.OtherStart = line
			}
			n.OtherEnd = line
		}
	}
	return n, true
}

func (n Note) Lines() iter.Seq[string] {
	return strings.SplitSeq(strings.ReplaceAll("Note "+n.DisplayString(), "\r\n", "\n"), "\n")
}

type noteAnchor struct {
	old  bool
	line int
}

// SplitDiffNotes separates full-file notes whose first line is outside the diff
// from notes that can be shown inline. Both slices retain their original order.
func SplitDiffNotes(rows []Row, notes []Note) (inline, outside []Note) {
	missing := make(map[noteAnchor]bool)
	for _, n := range notes {
		if n.Source != "" {
			missing[noteAnchor{n.Old, n.Start}] = true
		}
	}
	for _, row := range rows {
		if len(missing) == 0 {
			break
		}
		delete(missing, noteAnchor{true, row.Old})
		delete(missing, noteAnchor{false, row.New})
	}
	if len(missing) == 0 {
		return notes, nil
	}
	for _, n := range notes {
		if n.Source != "" && missing[noteAnchor{n.Old, n.Start}] {
			outside = append(outside, n)
		} else {
			inline = append(inline, n)
		}
	}
	return inline, outside
}

// NoteStarts indexes inline annotations by their first line on the reviewed side.
// Its zero value is an empty index.
type NoteStarts struct {
	byAnchor map[noteAnchor][]Note
	other    map[noteAnchor][]Note
}

// IndexNoteStarts groups notes by start line and side of the diff.
func IndexNoteStarts(notes []Note) NoteStarts {
	starts := NoteStarts{byAnchor: make(map[noteAnchor][]Note)}
	for _, n := range notes {
		if n.Start > 0 {
			key := noteAnchor{old: n.Old, line: n.Start}
			starts.byAnchor[key] = append(starts.byAnchor[key], n)
		}
		if n.OtherStart > 0 {
			if starts.other == nil {
				starts.other = make(map[noteAnchor][]Note)
			}
			key := noteAnchor{old: !n.Old, line: n.OtherStart}
			starts.other[key] = append(starts.other[key], n)
		}
	}
	return starts
}

// Empty reports whether the index contains no notes.
func (starts NoteStarts) Empty() bool { return len(starts.byAnchor) == 0 }

// At returns the notes starting on either side of a displayed row.
func (starts NoteStarts) At(oldLine, newLine int) []Note {
	old := starts.byAnchor[noteAnchor{old: true, line: oldLine}]
	current := starts.byAnchor[noteAnchor{line: newLine}]
	return mergedNotes(old, current)
}

// AtSource returns notes starting on this line of the complete file, including
// notes whose first displayed diff row belongs to the opposite side.
func (starts NoteStarts) AtSource(line int, old bool) []Note {
	key := noteAnchor{old: old, line: line}
	return mergedNotes(starts.byAnchor[key], starts.other[key])
}

func mergedNotes(a, b []Note) []Note {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	both := slices.Concat(a, b)
	slices.SortStableFunc(both, compareNotes)
	return both
}

// Notebook holds the notes read from one project. Its mutation methods also update disk.
type Notebook struct {
	Dir     string
	Notes   []Note
	Skipped []NoteProblem
}

// NoteProblem describes a saved note that could not be loaded.
type NoteProblem struct {
	Filename string
	Err      error
}

func (b *Notebook) Warning() string {
	if b == nil || len(b.Skipped) == 0 {
		return ""
	}
	warning := "Incomplete notes · skipped " + b.Skipped[0].Filename
	if len(b.Skipped) > 1 {
		warning += fmt.Sprintf(" and %d more", len(b.Skipped)-1)
	}
	return warning
}

// Pin each notebook directory before looking up its children. The directory
// entries belong to the checkout and can change between a check and an open.
func openNotesDir(dir string, create bool) (*os.Root, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(NotesDir, "/") {
		child, err := openNotesSubdir(root, name, create)
		root.Close()
		if !create && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		root = child
	}
	return root, nil
}

func openNotesSubdir(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("notebook path %q must be a real directory", name)
	}
	// Opening name as a directory component also avoids blocking on a FIFO
	// substituted between Lstat and OpenRoot on Unix.
	child, err := parent.OpenRoot(name + "/.")
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil {
		child.Close()
		return nil, err
	}
	if !os.SameFile(info, opened) {
		child.Close()
		return nil, fmt.Errorf("notebook directory %q changed while opening", name)
	}
	return child, nil
}

func OpenNotebook(ctx context.Context, dir string) (*Notebook, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := &Notebook{Dir: dir}
	root, err := openNotesDir(dir, false)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return b, nil
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		n, err := readNote(root, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue // another session removed this note after ReadDir
		}
		if err != nil {
			b.Skipped = append(b.Skipped, NoteProblem{entry.Name(), err})
			continue
		}
		b.Notes = append(b.Notes, n)
	}
	return b, nil
}

func readNote(root *os.Root, filename string) (Note, error) {
	path := NotesDir + "/" + filename
	info, err := root.Lstat(filename)
	if err != nil {
		return Note{}, err
	}
	if !info.Mode().IsRegular() {
		return Note{}, fmt.Errorf("%s is not a regular note file", path)
	}
	f, err := root.OpenFile(filename, os.O_RDONLY|noteReadFlags, 0)
	if err != nil {
		return Note{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return Note{}, err
	}
	if !os.SameFile(info, opened) {
		return Note{}, fmt.Errorf("%s changed while opening", path)
	}
	if opened.Size() > maxNoteBytes {
		return Note{}, fmt.Errorf("%s: %w", path, noteTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxNoteBytes+1))
	if err != nil {
		return Note{}, err
	}
	if len(data) > maxNoteBytes {
		return Note{}, fmt.Errorf("%s: %w", path, noteTooLarge)
	}
	// Older notebooks recorded the first tool-generated notes using AI-specific keys.
	var record struct {
		Note
		AI       string `json:"ai"`
		AIModel  string `json:"aiModel"`
		AIEdited bool   `json:"aiEdited"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return Note{}, fmt.Errorf("%s: %w", path, err)
	}
	n := record.Note
	n.filename = filename
	n.CreatedAt = n.CreatedAt.UTC() // Note values are compared across independent reads.
	if year := n.CreatedAt.Year(); year < 0 || year > 9999 {
		return Note{}, fmt.Errorf("%s: creation time outside RFC 3339 year range in UTC", path)
	}
	if record.AI != "" || record.AIModel != "" || record.AIEdited {
		if n.Tool != "" || n.Model != "" || n.Edited {
			return Note{}, fmt.Errorf("%s: mixed tool and legacy AI note provenance", path)
		}
		n.Tool, n.Model, n.Edited = record.AI, record.AIModel, record.AIEdited
	}
	if !strings.HasPrefix(n.Path, "vendor/") || !fs.ValidPath(n.Path) {
		return Note{}, fmt.Errorf("%s: invalid vendored path", path)
	}
	if (n.Patch == "") == (n.Source == "") {
		return Note{}, fmt.Errorf("%s: expected exactly one of patchSHA256 and sourceSHA256", path)
	}
	if digest, err := hex.DecodeString(cmp.Or(n.Patch, n.Source)); err != nil || len(digest) != sha256.Size {
		return Note{}, fmt.Errorf("%s: invalid note SHA-256", path)
	}
	if n.Start < 1 || n.End < n.Start || strings.TrimSpace(n.Comment) == "" ||
		(n.OtherStart != 0 || n.OtherEnd != 0) && (n.Source != "" || n.OtherStart < 1 || n.OtherEnd < n.OtherStart) {
		return Note{}, fmt.Errorf("%s: invalid line range or empty comment", path)
	}
	if (n.Tool != "" || n.Edited || n.Model != "" || n.Assessment != (Assessment{})) && !n.validTool() {
		return Note{}, fmt.Errorf("%s: invalid tool note provenance", path)
	}
	return n, nil
}

func PatchID(patch string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(patch)))
}

func (b *Notebook) For(c Change, patch string) []Note {
	return b.Matching(c.Path, PatchID(patch))
}

func (b *Notebook) Matching(path, id string) []Note {
	return b.MatchingView(Change{Path: path}, View{PatchID: id})
}

func (n Note) matches(c Change, v View) bool {
	if n.Path != c.Path {
		return false
	}
	if n.Source != "" {
		return n.Source == v.SourceID && n.Old == (c.Status == "D")
	}
	return n.Patch != "" && n.Patch == v.PatchID
}

// MatchingView returns notes on the displayed patch or the displayed version of the file.
func (b *Notebook) MatchingView(c Change, v View) []Note {
	var notes []Note
	for _, n := range b.Notes {
		if n.matches(c, v) {
			notes = append(notes, n)
		}
	}
	slices.SortStableFunc(notes, compareNotes)
	return notes
}

func compareNotes(a, b Note) int {
	if order := cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(b.End, a.End)); order != 0 {
		return order
	}
	if a.Old != b.Old {
		if a.Old {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(a.OtherStart, b.OtherStart), cmp.Compare(b.OtherEnd, a.OtherEnd), cmp.Compare(a.filename, b.filename))
}

// NoteIndex identifies a matching annotation within a selected list of files.
type NoteIndex struct {
	File int // index in the file selection passed to List
	Note int // index in Notebook.Notes
}

// NoteList separates annotations on this comparison from those saved on other diffs.
type NoteList struct {
	Current      []NoteIndex
	OtherDiffs   []Note // historical locations, sorted by path and range
	ChangedFiles int    // files modified since the session opened, omitted from both lists
}

// List inspects notes for the selected module (empty for all modules). Files must
// include changed files and unchanged files with source notes in that selection.
// A filtered session needs its Inventory to identify notes on unchanged paths.
// Paths absent from both sides have no recorded module and are visible only in
// an unrestricted review.
func (b *Notebook) List(ctx context.Context, r *Session, files []Change, module string) (NoteList, error) {
	return b.ListWithViews(ctx, r, files, module, nil)
}

// ListWithViews also visits each file's current notes with the same view that
// matched their anchors. The callback may read the indices during the visit.
func (b *Notebook) ListWithViews(ctx context.Context, r *Session, files []Change, module string, current func(View, []NoteIndex)) (NoteList, error) {
	var list NoteList
	remaining, changed, err := b.visitNotes(ctx, r, files, module, func(i int, view View, indices []int) {
		start := len(list.Current)
		for _, j := range indices {
			if b.Notes[j].matches(files[i], view) {
				list.Current = append(list.Current, NoteIndex{File: i, Note: j})
			} else {
				list.OtherDiffs = append(list.OtherDiffs, b.Notes[j])
			}
		}
		if current != nil && start < len(list.Current) {
			current(view, list.Current[start:])
		}
	})
	if err != nil {
		return NoteList{}, err
	}
	list.ChangedFiles = changed
	addOther := func(indices []int) {
		for _, j := range indices {
			list.OtherDiffs = append(list.OtherDiffs, b.Notes[j])
		}
	}
	if len(remaining) > 0 {
		if module == "" {
			for _, indices := range remaining {
				addOther(indices)
			}
		} else {
			for _, c := range r.Inventory {
				if c.Module == module && c.Status == "=" {
					addOther(remaining[c.Path])
				}
			}
		}
	}
	b.Sort(list.Current)
	slices.SortFunc(list.OtherDiffs, func(a, b Note) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), compareNotes(a, b))
	})
	return list, nil
}

// Count returns the number of current notes on the selected files.
func (b *Notebook) Count(ctx context.Context, r *Session, files []Change) (int, error) {
	count := 0
	err := b.VisitCurrent(ctx, r, files, func(Change, Note) { count++ })
	if err != nil {
		return 0, err
	}
	return count, nil
}

// VisitCurrent visits matching notes without building excerpts or sorting history.
func (b *Notebook) VisitCurrent(ctx context.Context, r *Session, files []Change, visit func(Change, Note)) error {
	_, _, err := b.visitNotes(ctx, r, files, "", func(i int, view View, indices []int) {
		for _, j := range indices {
			if b.Notes[j].matches(files[i], view) {
				visit(files[i], b.Notes[j])
			}
		}
	})
	return err
}

// visitNotes checks each selected file with relevant notes once.
// Files that changed during the session cannot be classified until it is reopened.
func (b *Notebook) visitNotes(ctx context.Context, r *Session, files []Change, module string, visit func(int, View, []int)) (map[string][]int, int, error) {
	if err := ctx.Err(); err != nil || len(b.Notes) == 0 {
		return nil, 0, err
	}
	byPath := make(map[string][]int)
	for i, n := range b.Notes {
		byPath[n.Path] = append(byPath[n.Path], i)
	}
	var changed int
	for i, c := range files {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		indices := byPath[c.Path]
		if len(indices) == 0 || module != "" && c.Module != module {
			continue
		}
		if c.Status == "=" && !slices.ContainsFunc(indices, func(j int) bool { return b.Notes[j].Source != "" }) {
			continue
		}
		delete(byPath, c.Path)
		view, err := r.CachedFile(ctx, c)
		if errors.Is(err, ErrChanged) {
			changed++
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		visit(i, view, indices)
	}
	return byPath, changed, ctx.Err()
}

func (b *Notebook) Sort(list []NoteIndex) {
	slices.SortFunc(list, func(a, c NoteIndex) int {
		return cmp.Or(cmp.Compare(a.File, c.File), compareNotes(b.Notes[a.Note], b.Notes[c.Note]))
	})
}

const noteSidePattern = `(?:(old|new)[ \t]+)?([0-9]+)(?:[ \t]*[-–][ \t]*([0-9]+))?`

var (
	noteRangePattern = regexp.MustCompile(`^` + noteSidePattern + `(?:[ \t]*(?:→|->)[ \t]*` + noteSidePattern + `)?`)
	hunkPattern      = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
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

// ParseNoteRange parses a location without a comment. A mixed range must
// explicitly name both sides. ParseNote validates the location against a patch.
func ParseNoteRange(location string) (Note, error) {
	location = strings.Trim(location, " \t")
	m := noteRangePattern.FindStringSubmatch(location)
	if m == nil || m[0] != location {
		return Note{}, InvalidNoteError("enter a line or range, e.g. 14, old 14-18, or old 14-18 → new 22-24")
	}
	return parsedNoteRange(m)
}

func parsedNoteRange(m []string) (Note, error) {
	var n Note
	var err error
	n.Old = m[1] == "old"
	n.Start, n.End, err = parseLineRange(m[2], m[3])
	if err != nil {
		return Note{}, err
	}
	if m[5] != "" {
		if m[1] == "" || m[4] == "" || m[1] == m[4] {
			return Note{}, InvalidNoteError("a mixed range must name both old and new lines")
		}
		n.OtherStart, n.OtherEnd, err = parseLineRange(m[5], m[6])
		if err != nil {
			return Note{}, err
		}
	}
	return n, nil
}

func parseLineRange(from, to string) (start, end int, err error) {
	start, err = strconv.Atoi(from)
	if err != nil || start < 1 {
		return 0, 0, InvalidNoteError("line numbers start at 1 and must fit in an integer")
	}
	end = start
	if to != "" {
		end, err = strconv.Atoi(to)
		if err != nil || end < start {
			return 0, 0, InvalidNoteError("invalid ending line")
		}
	}
	return start, end, nil
}

func parseNoteInput(c Change, input string) (Note, error) {
	input = strings.TrimSpace(input)
	m := noteRangePattern.FindStringSubmatch(input)
	if m == nil || len(input) == len(m[0]) {
		return Note{}, InvalidNoteError("enter a line and comment, e.g. 14: comment or 14-18: comment")
	}
	tail := input[len(m[0]):]
	comment, colon := strings.CutPrefix(strings.TrimLeft(tail, " \t"), ":")
	if !colon && (len(comment) == len(tail) || strings.HasPrefix(comment, "→") || strings.HasPrefix(comment, "->")) {
		return Note{}, InvalidNoteError("enter a line range followed by a comment")
	}
	comment = strings.TrimSpace(comment)
	if comment == "" {
		return Note{}, InvalidNoteError("enter a comment for this range")
	}
	n, err := parsedNoteRange(m)
	if err != nil {
		return Note{}, err
	}
	n.Path, n.Comment = c.Path, comment
	if c.Status == "D" && m[1] == "" {
		n.Old = true
	}
	return n, nil
}

func ParseNote(c Change, patch, input string) (Note, error) {
	n, err := parseNoteInput(c, input)
	if err != nil {
		return Note{}, err
	}
	if n.OtherStart > 0 {
		rows := Rows(patch)
		first := slices.IndexFunc(rows, func(r Row) bool { return r.Number(n.Old) == n.Start })
		last := slices.IndexFunc(rows, func(r Row) bool { return r.Number(!n.Old) == n.OtherEnd })
		span, ok := DiffRange(rows, first, last, n.Old, !n.Old)
		if !ok || span.Old != n.Old || span.Start != n.Start || span.End != n.End || span.OtherStart != n.OtherStart || span.OtherEnd != n.OtherEnd {
			return Note{}, InvalidNoteError("choose a contiguous range in display order within one displayed diff hunk")
		}
		n.Patch = PatchID(patch)
		return n, nil
	}
	for line := range strings.SplitSeq(patch, "\n") {
		from, count, to, size, ok := parseHunk(line)
		if n.Old {
			to, size = from, count
		}
		if ok && n.Start >= to && n.End-to < size {
			n.Patch = PatchID(patch)
			return n, nil
		}
	}
	return Note{}, InvalidNoteError("choose lines within one displayed diff hunk (use 'old ' for base lines)")
}

// ParseSourceNote validates a note against the displayed file contents.
func ParseSourceNote(c Change, v View, input string) (Note, error) {
	n, err := parseNoteInput(c, input)
	if err != nil {
		return Note{}, err
	}
	if v.Binary || v.Source == "" || v.SourceID == "" || n.Old != (c.Status == "D") || n.OtherStart != 0 {
		return Note{}, InvalidNoteError("choose lines in the displayed source file")
	}
	lines := strings.Count(strings.TrimSuffix(v.Source, "\n"), "\n") + 1
	if n.End > lines {
		return Note{}, InvalidNoteError("line range extends past the end of the file")
	}
	n.Source = v.SourceID
	return n, nil
}

func (b *Notebook) Add(c Change, patch, input string) error {
	n, err := ParseNote(c, patch, input)
	if err != nil {
		return err
	}
	return b.add(n)
}

// AddSource saves a note on any line range of the displayed file contents.
func (b *Notebook) AddSource(c Change, v View, input string) error {
	n, err := ParseSourceNote(c, v, input)
	if err != nil {
		return err
	}
	return b.add(n)
}

func (b *Notebook) add(n Note) error {
	n.filename = rand.Text() + ".json"
	if err := b.update(n.filename, nil, &n); err != nil {
		return err
	}
	b.Notes = append(b.Notes, n)
	return nil
}

// The name identifies the original finding, even if a human later edits its
// text or line range. Creating under the note lock also deduplicates across
// separately opened notebooks without replacing another session's edits.
func (b *Notebook) AddToolNotes(c Change, patch string, notes []Note) (int, error) {
	return b.AddToolNotesForView(c, View{PatchID: PatchID(patch)}, notes)
}

// AddToolNotesForView saves findings anchored to the supplied diff or source.
func (b *Notebook) AddToolNotesForView(c Change, v View, notes []Note) (int, error) {
	for _, n := range notes {
		if !n.matches(c, v) || (n.Patch != "" && n.Source != "") || n.OtherStart != 0 || n.OtherEnd != 0 || !n.validTool() || n.Edited || n.Resolved {
			return 0, InvalidNoteError("tool finding does not match this review")
		}
	}
	added := 0
	for _, n := range notes {
		digest := n.Patch
		if n.Source != "" {
			digest = "source:" + n.Source
		}
		identity := strings.Join([]string{n.Path, digest, n.Tool, n.String()}, "\x00")
		if n.Model != "" {
			identity += "\x00" + n.Model
		}
		if n.RedFlag {
			identity += "\x00!red-flag"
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
		b.Notes = append(b.Notes, n)
		added++
	}
	return added, nil
}

func (b *Notebook) Edit(original Note, c Change, patch, input string) error {
	n, err := ParseNote(c, patch, input)
	if err != nil {
		return err
	}
	return b.edit(original, n)
}

// EditSource updates an annotation against the same source version and side.
func (b *Notebook) EditSource(original Note, c Change, v View, input string) error {
	n, err := ParseSourceNote(c, v, input)
	if err != nil {
		return err
	}
	return b.edit(original, n)
}

func (b *Notebook) edit(original, n Note) error {
	if n.Path != original.Path || n.Patch != original.Patch || n.Source != original.Source || n.Source != "" && n.Old != original.Old {
		return NoteConflictError("note no longer matches this review")
	}
	n.filename = original.filename
	n.CreatedAt = original.CreatedAt
	n.RunID = original.RunID
	n.Tool = original.Tool
	n.Model = original.Model
	n.Edited = original.Edited || (n.Tool != "" && n.String() != original.String())
	n.Resolved = original.Resolved
	n.Assessment = original.Assessment
	return b.replace(original, n)
}

func (b *Notebook) SetResolved(original Note, resolved bool) error {
	n := original
	n.Resolved = resolved
	return b.replace(original, n)
}

func (b *Notebook) replace(original, n Note) error {
	i := slices.Index(b.Notes, original)
	if i < 0 || original.filename == "" {
		return NoteConflictError("note no longer matches this review")
	}
	if err := b.update(original.filename, &original, &n); err != nil {
		return err
	}
	b.Notes[i] = n
	return nil
}

func (b *Notebook) Delete(original Note) error {
	i := slices.Index(b.Notes, original)
	if i < 0 || original.filename == "" {
		return NoteConflictError("note no longer matches this review")
	}
	if err := b.update(original.filename, &original, nil); err != nil {
		return err
	}
	b.Notes = slices.Delete(b.Notes, i, i+1)
	return nil
}

func (b *Notebook) update(filename string, original, replacement *Note) error {
	root, err := openNotesDir(b.Dir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	// Edits and deletions take the same exclusive lock before comparing the
	// saved record. A replacement is staged in the lock file and renamed.
	tmp := filename + ".tmp"
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, fs.ErrExist) {
		message := "note update already in progress"
		if info, err := root.Lstat(tmp); err == nil {
			if age := time.Since(info.ModTime()).Truncate(time.Second); age >= time.Minute {
				message += fmt.Sprintf(" (lock is %s old)", age)
			}
		}
		return NoteConflictError(fmt.Sprintf("%s; retry, or remove %s/%s if its writer has exited", message, NotesDir, tmp))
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
			return NoteConflictError("note was removed in another session; reopen the review")
		}
		if err != nil {
			return err
		}
		if current != *original {
			return NoteConflictError("note changed in another session; reopen the review")
		}
	} else if info, err := root.Lstat(filename); err == nil {
		// Tool findings have stable names across runs. Check under the same
		// per-note lock used for edits, so a rerun can never replace an edit.
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s/%s is not a regular note file", NotesDir, filename)
		}
		if replacement.Tool != "" {
			current, err := readNote(root, filename)
			if err != nil {
				return err
			}
			// Compare the finding independently of when or in which run it was saved.
			current.RunID = replacement.RunID
			current.Resolved = false
			// A repeated finding may explain the same risk differently.
			current.Evidence = replacement.Evidence
			current.Check = replacement.Check
			current.CreatedAt = replacement.CreatedAt
			if current.Path != replacement.Path || current.Patch != replacement.Patch || current.Tool != replacement.Tool || current.Model != replacement.Model ||
				(!current.Edited && current != *replacement) {
				return NoteConflictError("existing note conflicts with the original tool finding")
			}
		}
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if replacement == nil {
		return root.Remove(filename)
	}
	if len(replacement.Comment) > maxNoteBytes {
		return noteTooLarge
	}
	if original == nil {
		replacement.CreatedAt = time.Now().UTC()
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(replacement); err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if size > maxNoteBytes {
		return noteTooLarge
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmp, filename); err != nil {
		return err
	}
	published = true
	return nil
}

// Filename identifies a persisted note across reloads.
func (n Note) Filename() string { return n.filename }

// ValidModel reports whether a model identifier can be recorded in a note.
func ValidModel(name string) bool { return modelIDPattern.MatchString(name) }
