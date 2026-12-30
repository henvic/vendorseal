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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxNoteBytes limits a serialized note file to 64 MiB, leaving room for the
// web editor's 8 MiB request after JSON escaping.
const maxNoteBytes = 64 << 20

// noteTooLarge is returned when a note file or comment exceeds maxNoteBytes.
const noteTooLarge = InvalidNoteError("note record exceeds 64 MiB")

// InvalidNoteError describes an invalid note or source range.
type InvalidNoteError string

// Error implements the error interface.
func (e InvalidNoteError) Error() string { return string(e) }

// NoteConflictError signals that a saved note conflicts with the current review or another writer.
type NoteConflictError string

// Error implements the error interface.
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
	ModelAlias string    `json:"modelAlias,omitempty"` // Requested ID when Codex reports a different model.
	Edited     bool      `json:"edited,omitempty"`
	Resolved   bool      `json:"resolved,omitempty"`
}

// toolIDPattern validates tool provenance identifiers stored in notes.
var toolIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// modelIDPattern validates model identifiers stored in notes; brackets appear
// in Claude's extended-context model aliases.
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+=,\[\]-]{0,127}$`)

// validRange reports whether n's primary and optional opposite-side line bounds are well-formed.
func (n Note) validRange() bool {
	return n.Start > 0 && n.End >= n.Start &&
		(n.OtherStart == 0 && n.OtherEnd == 0 || n.OtherStart > 0 && n.OtherEnd >= n.OtherStart)
}

// validTool reports whether n has valid tool, model, and alias provenance identifiers.
func (n Note) validTool() bool {
	if n.ModelAlias != "" && (n.Tool != "codex" || n.Model == "" || !ValidModel(n.ModelAlias)) {
		return false
	}
	return toolIDPattern.MatchString(n.Tool) && (n.Model == "" || modelIDPattern.MatchString(n.Model))
}

// Location formats the note's line range, including mixed old-to-new selections.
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

// lineRange formats an inclusive line span as "N" or "start-end".
func lineRange(start, end int) string {
	if start == end {
		return strconv.Itoa(start)
	}
	return strconv.Itoa(start) + "-" + strconv.Itoa(end)
}

// String formats the note's location and comment for display and deduplication.
func (n Note) String() string {
	return n.Location() + ": " + n.Comment
}

// ToolLabel returns a display badge describing the originating tool, model, and edit state.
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

// DisplayString formats the full note including tool, resolution, and evidence metadata.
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

// Covers reports whether the note's range includes oldLine or newLine.
func (n Note) Covers(oldLine, newLine int) bool {
	first, other := newLine, oldLine
	if n.Old {
		first, other = oldLine, newLine
	}
	return first > 0 && first >= n.Start && first <= n.End ||
		other > 0 && other >= n.OtherStart && other <= n.OtherEnd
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

// Notebook holds the notes read from one project's private local store.
// Its mutation methods also update disk.
type Notebook struct {
	UserDir string // OS user configuration directory
	Repo    string // worktree boundary; private state cannot live inside it
	Project string // physical path of the reviewed module or workspace
	Notes   []Note
	Skipped []NoteProblem
}

// NoteProblem describes a saved note that could not be loaded.
type NoteProblem struct {
	Filename string
	Err      error
}

// Warning summarizes any unreadable note files skipped when loading the notebook.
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

// openDir opens the project's private notes directory under UserDir, creating
// it when create is true.
func (b *Notebook) openDir(create bool) (*os.Root, error) {
	repo := cmp.Or(b.Repo, b.Project)
	if repo == "" || b.Project == "" {
		return nil, fs.ErrPermission
	}
	return OpenPrivateDir(b.UserDir, repo, filepath.Join("reviews", ProjectKey(b.Project), "notes"), create)
}

// OpenNotebook loads private review notes for project under userDir.
func OpenNotebook(ctx context.Context, userDir, repo, project string) (*Notebook, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := &Notebook{UserDir: userDir, Repo: repo, Project: project}
	root, err := b.openDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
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

// readNote opens, validates, and decodes a regular JSON note file under root,
// migrating legacy AI provenance keys.
func readNote(root *os.Root, filename string) (Note, error) {
	path := filename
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
		if n.Tool != "" || n.Model != "" || n.ModelAlias != "" || n.Edited {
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
	if !n.validRange() || strings.TrimSpace(n.Comment) == "" || n.Source != "" && n.OtherStart != 0 {
		return Note{}, fmt.Errorf("%s: invalid line range or empty comment", path)
	}
	if (n.Tool != "" || n.Edited || n.Model != "" || n.ModelAlias != "" || n.Assessment != (Assessment{})) && !n.validTool() {
		return Note{}, fmt.Errorf("%s: invalid tool note provenance", path)
	}
	return n, nil
}

// PatchID returns the SHA-256 hex digest identifying a diff patch or source text.
func PatchID(patch string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(patch)))
}

// For returns saved notes matching c and patch.
func (b *Notebook) For(c Change, patch string) []Note {
	return b.Matching(c.Path, PatchID(patch))
}

// Matching returns saved diff notes matching path and patch digest id.
func (b *Notebook) Matching(path, id string) []Note {
	return b.MatchingView(Change{Path: path}, View{PatchID: id})
}

// matches reports whether n is anchored to c and the displayed source or patch in v.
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

// compareNotes orders notes by start line, descending end line, old-before-new
// side, opposite-side range, and filename.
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

// Sort orders list by file index and then by note line position.
func (b *Notebook) Sort(list []NoteIndex) {
	slices.SortFunc(list, func(a, c NoteIndex) int {
		return cmp.Or(cmp.Compare(a.File, c.File), compareNotes(b.Notes[a.Note], b.Notes[c.Note]))
	})
}

// noteSidePattern matches one optional side qualifier and a single line or inclusive range.
const noteSidePattern = `(?:(old|new)[ \t]+)?([0-9]+)(?:[ \t]*[-–][ \t]*([0-9]+))?`

var (
	// noteRangePattern matches a single-side or mixed old/new note line range.
	noteRangePattern = regexp.MustCompile(`^` + noteSidePattern + `(?:[ \t]*(?:→|->)[ \t]*` + noteSidePattern + `)?$`)
	// hunkPattern parses unified diff @@ hunk headers.
	hunkPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
)

// parseHunk parses a unified diff @@ header; an omitted line count denotes a single line.
func parseHunk(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	m := hunkPattern.FindStringSubmatch(line)
	if m == nil {
		return 0, 0, 0, 0, false
	}
	nums := [4]int{0, 1, 0, 1}
	for i, s := range m[1:] {
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], nums[3], true
}

// NoteInput contains only the selection and text a reviewer can change.
type NoteInput struct {
	Old, FullFile        bool
	Start, End           int
	OtherStart, OtherEnd int
	Comment              string
}

// ParseNoteInput parses the editor's range separately from its free-form comment.
// An unqualified range refers to the old side for a deleted file.
func ParseNoteInput(c Change, location, comment string) (NoteInput, error) {
	m := noteRangePattern.FindStringSubmatch(strings.Trim(location, " \t"))
	if m == nil {
		return NoteInput{}, InvalidNoteError("enter a line or range, e.g. 14, old 14-18, or old 14-18 → new 22-24")
	}
	n := NoteInput{Old: m[1] == "old" || m[1] == "" && c.Status == "D", Comment: strings.TrimSpace(comment)}
	var err error
	n.Start, n.End, err = parseLineRange(m[2], m[3])
	if err != nil {
		return NoteInput{}, err
	}
	if m[5] != "" {
		if m[1] == "" || m[4] == "" || m[1] == m[4] {
			return NoteInput{}, InvalidNoteError("a mixed range must name both old and new lines")
		}
		n.OtherStart, n.OtherEnd, err = parseLineRange(m[5], m[6])
		if err != nil {
			return NoteInput{}, err
		}
	}
	if n.Comment == "" {
		return NoteInput{}, InvalidNoteError("enter a comment")
	}
	return n, nil
}

// parseLineRange parses a 1-based start line and optional inclusive end line.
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

// Note validates the selection against the displayed diff or full file.
func (in NoteInput) Note(c Change, v View) (Note, error) {
	n := Note{
		Path: c.Path, Comment: strings.TrimSpace(in.Comment),
		Old: in.Old, Start: in.Start, End: in.End,
		OtherStart: in.OtherStart, OtherEnd: in.OtherEnd,
	}
	if !n.validRange() || n.Comment == "" {
		return Note{}, InvalidNoteError("invalid line range or empty comment")
	}
	if in.FullFile {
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
	if err := n.validatePatch(v.Patch); err != nil {
		return Note{}, err
	}
	n.Patch = v.PatchID
	if n.Patch == "" {
		n.Patch = PatchID(v.Patch)
	}
	return n, nil
}

// validatePatch verifies that n's line range lies contiguously within one
// displayed hunk of patch.
func (n Note) validatePatch(patch string) error {
	if n.OtherStart > 0 {
		rows := Rows(patch)
		first := slices.IndexFunc(rows, func(r Row) bool { return r.Number(n.Old) == n.Start })
		last := slices.IndexFunc(rows, func(r Row) bool { return r.Number(!n.Old) == n.OtherEnd })
		span, ok := DiffRange(rows, first, last, n.Old, !n.Old)
		if !ok || span.Old != n.Old || span.Start != n.Start || span.End != n.End || span.OtherStart != n.OtherStart || span.OtherEnd != n.OtherEnd {
			return InvalidNoteError("choose a contiguous range in display order within one displayed diff hunk")
		}
		return nil
	}
	for line := range strings.SplitSeq(patch, "\n") {
		from, count, to, size, ok := parseHunk(line)
		if n.Old {
			to, size = from, count
		}
		if ok && n.Start >= to && n.End-to < size {
			return nil
		}
	}
	return InvalidNoteError("choose lines within one displayed diff hunk (use 'old ' for base lines)")
}

// Add validates and persists a new human review note.
func (b *Notebook) Add(c Change, v View, input NoteInput) error {
	n, err := input.Note(c, v)
	if err != nil {
		return err
	}
	return b.add(n)
}

// add assigns a random filename to n, persists it to disk, and appends it to b.Notes.
func (b *Notebook) add(n Note) error {
	n.filename = rand.Text() + ".json"
	if err := b.update(n.filename, nil, &n); err != nil {
		return err
	}
	b.Notes = append(b.Notes, n)
	return nil
}

// AddToolNotes saves findings anchored to patch, deduplicating by original
// finding identity across sessions without overwriting subsequent human edits.
func (b *Notebook) AddToolNotes(c Change, patch string, notes []Note) (int, error) {
	return b.AddToolNotesForView(c, View{PatchID: PatchID(patch)}, notes)
}

// modelKey returns the model identifier used for finding deduplication,
// preferring ModelAlias so Codex findings keep one identity across API snapshots.
func (n Note) modelKey() string { return cmp.Or(n.ModelAlias, n.Model) }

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
		if model := n.modelKey(); model != "" {
			identity += "\x00" + model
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

// Edit validates and updates an existing note in place while preserving provenance.
func (b *Notebook) Edit(original Note, c Change, v View, input NoteInput) error {
	n, err := input.Note(c, v)
	if err != nil {
		return err
	}
	if n.Path != original.Path || n.Patch != original.Patch || n.Source != original.Source || n.Source != "" && n.Old != original.Old {
		return NoteConflictError("note no longer matches this review")
	}
	n.filename = original.filename
	n.CreatedAt = original.CreatedAt
	n.RunID = original.RunID
	n.Tool = original.Tool
	n.Model = original.Model
	n.ModelAlias = original.ModelAlias
	n.Edited = original.Edited || (n.Tool != "" && n.String() != original.String())
	n.Resolved = original.Resolved
	n.Assessment = original.Assessment
	return b.replace(original, n)
}

// SetResolved updates the resolved state of original.
func (b *Notebook) SetResolved(original Note, resolved bool) error {
	n := original
	n.Resolved = resolved
	return b.replace(original, n)
}

// replace atomically overwrites original with n on disk and in b.Notes.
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

// Delete removes original from the notebook on disk and in memory.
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

// update performs a locked create, compare-and-swap replace, or delete of
// filename in the notebook directory.
func (b *Notebook) update(filename string, original, replacement *Note) error {
	root, err := b.openDir(true)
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
		return NoteConflictError(fmt.Sprintf("%s; retry, or remove %s if its writer has exited", message, filepath.Join(root.Name(), tmp)))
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
	} else {
		info, err := root.Lstat(filename)
		if err == nil {
			// Tool findings have stable names across runs. Check under the same
			// per-note lock used for edits, so a rerun can never replace an edit.
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s is not a regular note file", filename)
			}
			if replacement.Tool != "" {
				current, err := readNote(root, filename)
				if err != nil {
					return err
				}
				if !current.sameFinding(*replacement) {
					return NoteConflictError("existing note conflicts with the original tool finding")
				}
			}
			return fs.ErrExist
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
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

// sameFinding reports whether n and other represent the same deduplicated tool
// finding despite edits, reruns, or resolution changes.
func (n Note) sameFinding(other Note) bool {
	if n.Path != other.Path || n.Patch != other.Patch || n.Source != other.Source || n.Tool != other.Tool || n.modelKey() != other.modelKey() {
		return false
	}
	// The filename still identifies the original text and range after an edit.
	if n.Edited {
		return true
	}
	// A rerun may resolve the alias to a different snapshot or explain the
	// same risk differently. Keep the saved provenance and resolution.
	n.Model, n.ModelAlias = other.Model, other.ModelAlias
	n.RunID, n.CreatedAt = other.RunID, other.CreatedAt
	n.Evidence, n.Check = other.Evidence, other.Check
	n.Resolved = false
	return n == other
}

// Filename identifies a persisted note across reloads.
func (n Note) Filename() string { return n.filename }

// ValidModel reports whether a model identifier can be recorded in a note.
func ValidModel(name string) bool { return modelIDPattern.MatchString(name) }
