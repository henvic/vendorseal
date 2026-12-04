package ai

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"github.com/henvic/vendorseal/internal/review"
)

// File describes the exact input sent to the provider, so its findings can
// be revalidated and saved against the original source lines.
type File struct {
	ID     int
	Change review.Change
	review.View
	HasCapabilities bool
}

type batchFile struct {
	File
	encoded json.RawMessage
}

var capabilityName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func attachCapabilities(input *fileInput, c review.Change, caps []string) {
	if c.Status == "D" {
		return
	}
	for _, name := range caps {
		if capabilityName.MatchString(name) && !slices.Contains(input.NewCapabilities, name) {
			input.NewCapabilities = append(input.NewCapabilities, name)
			if len(input.NewCapabilities) == 8 {
				break
			}
		}
	}
}

func encodeFileInput(input fileInput) ([]byte, bool, error) {
	encoded, err := input.encode()
	if err != nil && len(input.NewCapabilities) != 0 {
		// Prefer a complete diff over optional hints near the size limit.
		input.NewCapabilities = nil
		encoded, err = input.encode()
	}
	if err != nil {
		return nil, false, err
	}
	return encoded, len(input.NewCapabilities) > 0, nil
}

func prepareFile(id int, c review.Change, v review.View, caps []string) (batchFile, error) {
	var input fileInput
	var err error
	if c.Status == "=" {
		input, err = sourceInput(c, v)
	} else {
		input, err = numberedDiff(c, v)
		v = review.View{Patch: v.Patch, PatchID: v.PatchID}
		attachCapabilities(&input, c, caps)
	}
	if err != nil {
		return batchFile{}, err
	}
	input.ID = &id
	encoded, hasCaps, err := encodeFileInput(input)
	if err != nil {
		return batchFile{}, err
	}
	return batchFile{File: File{ID: id, Change: c, View: v, HasCapabilities: hasCaps}, encoded: encoded}, nil
}

// Batch holds files for a single module within the provider input limit.
// Its zero value is empty.
type Batch struct {
	files []batchFile
	size  int
}

// Append validates a file and appends it to the current batch. If the file
// starts a new batch, Append returns the completed batch for the caller to
// process. On error the current batch is unchanged.
func (b *Batch) Append(id int, c review.Change, v review.View, caps []string) (Batch, error) {
	f, err := prepareFile(id, c, v, caps)
	if err != nil {
		return Batch{}, err
	}
	// The first file fits by construction. Later files must share its module
	// and leave room for the comma separating their JSON objects.
	var full Batch
	if len(b.files) > 0 {
		if b.files[0].Change.Module != c.Module || b.size+1+len(f.encoded) > maxInputBytes {
			full = *b
			*b = Batch{}
		} else {
			b.size++
		}
	}
	b.files = append(b.files, f)
	b.size += len(f.encoded)
	return full, nil
}

// Len returns the number of files in the batch.
func (b Batch) Len() int { return len(b.files) }

// File returns a copy of the metadata for the file at index i.
func (b Batch) File(i int) File { return b.files[i].File }

// PromptBytes includes the JSON envelope and separators sent to the provider.
func (b Batch) PromptBytes() int {
	if len(b.files) == 0 {
		return 0
	}
	return b.size + len(`{"files":[]}`)
}

// ReviewBatch validates all returned findings against their original input files.
func ReviewBatch(ctx context.Context, dir string, opts Options, b Batch) (map[int][]review.Note, string, error) {
	if len(b.files) == 0 {
		return nil, "", errors.New("no text files to review")
	}
	var input struct {
		Files []json.RawMessage `json:"files"`
	}
	for _, file := range b.files {
		input.Files = append(input.Files, file.encoded)
	}
	prompt, err := json.Marshal(input)
	if err != nil {
		return nil, "", err
	}
	selection := modelSelection{requested: opts.Model, trackUsage: true}
	response, err := reviewInput(ctx, dir, opts.Provider, &selection, prompt)
	if err != nil {
		return nil, selection.name(), err
	}
	used := selection.name()
	notes, err := b.notes(opts.Provider, used, response)
	return notes, used, err
}

type batchFinding struct {
	finding
	File *int `json:"file"`
}

func (b Batch) notes(provider, model string, response []byte) (map[int][]review.Note, error) {
	findings, err := decodeFindings[batchFinding](response, 64)
	if err != nil {
		return nil, err
	}
	byFile := make(map[int][]finding)
	for _, f := range findings {
		if f.File == nil {
			return nil, errors.New("AI review finding omitted its file ID")
		}
		byFile[*f.File] = append(byFile[*f.File], f.finding)
	}
	// Only server-supplied IDs in this batch can select a file. Validate the
	// entire response before returning any notes to the caller for storage.
	notes := make(map[int][]review.Note)
	for _, f := range b.files {
		raw, ok := byFile[f.ID]
		if !ok {
			continue
		}
		notes[f.ID], err = findingNotes(provider, model, f.Change, f.View, raw)
		if err != nil {
			return nil, err
		}
		delete(byFile, f.ID)
	}
	if len(byFile) > 0 {
		return nil, errors.New("AI review cited a file outside the supplied batch")
	}
	return notes, nil
}
