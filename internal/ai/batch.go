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

// batchFile pairs review file metadata with its encoded JSON prompt entry.
type batchFile struct {
	File
	encoded json.RawMessage
	caps    []string
}

// capabilityName matches valid static-analysis capability identifiers attached to diff inputs.
var capabilityName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// attachCapabilities appends up to 8 distinct, valid capability hints to input for non-deleted files.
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

// prepareFile converts a change and view into an encoded batchFile for review.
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
	encoded, err := input.encode()
	if err != nil && len(input.NewCapabilities) != 0 {
		// Prefer a complete diff over optional hints near the size limit.
		input.NewCapabilities = nil
		encoded, err = input.encode()
	}
	if err != nil {
		return batchFile{}, err
	}
	return batchFile{
		File:    File{ID: id, Change: c, View: v, HasCapabilities: len(input.NewCapabilities) != 0},
		encoded: encoded, caps: input.NewCapabilities,
	}, nil
}

// Batch holds files for a single module within the provider input limit.
// Its zero value is empty.
type Batch struct {
	files  []batchFile
	size   int
	single bool
	limit  int
}

// NewBatch keeps local reviews small and checkpoints each file independently
// on the built-in servers. A single large file can still span several requests.
func (c *Client) NewBatch(provider string) Batch {
	p, _ := c.provider(provider)
	if server, ok := p.(localProvider); ok {
		return Batch{single: server.catalog != "", limit: localInputLimit}
	}
	return Batch{}
}

// Append validates a file and appends it to the current batch. If the file
// starts a new batch, Append returns the completed batch for the caller to
// process. On error the current batch is unchanged.
func (b *Batch) Append(id int, c review.Change, v review.View, caps []string) (Batch, error) {
	f, err := prepareFile(id, c, v, caps)
	if err != nil {
		return Batch{}, err
	}
	// The first file fits by construction. Later files must share its module,
	// have distinct paths, and leave room for the comma separating JSON objects.
	var full Batch
	if len(b.files) > 0 {
		path := review.VendorRelative(c.Path)
		dup := slices.ContainsFunc(b.files, func(existing batchFile) bool {
			return review.VendorRelative(existing.Change.Path) == path
		})
		limit := b.limit
		if limit == 0 {
			limit = maxInputBytes
		}
		if b.single || b.files[0].Change.Module != c.Module || dup || b.size+1+len(f.encoded) > limit {
			full = *b
			*b = Batch{single: b.single, limit: b.limit}
		} else {
			b.size++
		}
	}
	b.files = append(b.files, f)
	b.size += len(f.encoded)
	return full, nil
}

// Len returns the number of files in the batch.
func (b *Batch) Len() int { return len(b.files) }

// File returns a copy of the metadata for the file at index i.
func (b *Batch) File(i int) File { return b.files[i].File }

// Plan returns the planned inference request count and total prompt bytes for b,
// excluding any retries requested by a server with a smaller context window.
func (b *Batch) Plan() (requests, promptBytes int) {
	if len(b.files) == 0 {
		return 0, 0
	}
	if b.single || b.limit > 0 && b.size > b.limit {
		for _, file := range b.files {
			for _, part := range file.excerpts(review.Rows(file.Patch)) {
				requests++
				promptBytes += len(part.prompt())
			}
		}
		return requests, promptBytes
	}
	return 1, b.size + len(`{"files":[]}`)
}

// Requests returns the number of planned inference requests for b, excluding
// any retries requested by a server with a smaller context window.
func (b *Batch) Requests() int {
	requests, _ := b.Plan()
	return requests
}

// PromptBytes includes the planned JSON envelopes and separators, excluding
// any retries requested by a server with a smaller context window.
func (b *Batch) PromptBytes() int {
	_, promptBytes := b.Plan()
	return promptBytes
}

// ReviewBatch validates all returned findings against their original input files.
func (c *Client) ReviewBatch(ctx context.Context, dir string, opts Options, b Batch) (map[int][]review.Note, string, error) {
	opts.Provider = CanonicalProvider(opts.Provider)
	if len(b.files) == 0 {
		return nil, "", errors.New("no text files to review")
	}
	if c.localExcerpts(opts.Provider, b.size) {
		return c.reviewLocalBatch(ctx, dir, opts, b, 0)
	}
	var input struct {
		Files []json.RawMessage `json:"files"`
	}
	batchPaths := make([]string, 0, len(b.files))
	for _, file := range b.files {
		input.Files = append(input.Files, file.encoded)
		batchPaths = append(batchPaths, review.VendorRelative(file.Change.Path))
	}
	prompt, err := json.Marshal(input)
	if err != nil {
		return nil, "", err
	}
	selection := modelSelection{requested: opts.Model, apiOnly: opts.APIOnly, trackUsage: true, batchPaths: batchPaths}
	response, err := c.reviewInput(ctx, dir, opts.Provider, &selection, prompt)
	if errors.Is(err, errLocalContext) {
		maxBytes := 0
		if len(b.files) == 1 {
			maxBytes = max(1, len(prompt)/2)
		}
		return c.reviewLocalBatch(ctx, dir, opts, b, maxBytes)
	}
	if err != nil {
		return nil, selection.name(), err
	}
	used := selection.name()
	notes, err := b.notes(opts, used, response)
	return notes, used, err
}

// batchFinding decodes a single finding in a multi-file batch review response.
type batchFinding struct {
	finding
	File string `json:"file"`
}

// notes decodes and validates a batch review response, grouping accepted notes by file ID.
func (b *Batch) notes(opts Options, model string, response []byte) (map[int][]review.Note, error) {
	findings, err := decodeFindings[batchFinding](response, maxBatchResponse, maxBatchFindings)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]batchFile, len(b.files))
	for _, f := range b.files {
		byPath[review.VendorRelative(f.Change.Path)] = f
	}
	// Only server-supplied paths in this batch can select a file. Validate the
	// entire response before returning any notes to the caller for storage.
	rowsByPath := make(map[string][]review.Row, len(b.files))
	notes := make(map[int][]review.Note)
	for i, f := range findings {
		if f.File == "" {
			return nil, findingError(i+1, len(findings), "", "omitted file path", true)
		}
		bf, ok := byPath[f.File]
		if !ok {
			return nil, findingError(i+1, len(findings), "", "cited a file outside the supplied batch", true)
		}
		rows, ok := rowsByPath[f.File]
		if !ok {
			rows = review.Rows(bf.View.Patch)
			rowsByPath[f.File] = rows
		}
		n, err := validateFinding(opts, model, bf.Change, bf.View, rows, f.finding, i+1, len(findings), true)
		if err != nil {
			return nil, err
		}
		notes[bf.ID] = append(notes[bf.ID], n)
	}
	return notes, nil
}
