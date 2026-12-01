package main

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
)

// Keep the exact diff that was sent: both validation and saving need its
// original line numbers, even if the working tree changes during a review.
type aiBatchFile struct {
	id              int
	change          change
	patch           string
	patchID         string
	encoded         json.RawMessage
	hasCapabilities bool
}

var aiCapabilityName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func makeAIBatchFile(id int, c change, v fileView, caps *webCapabilityReport) (aiBatchFile, error) {
	input, err := numberedAIDiff(c, v)
	if err != nil {
		return aiBatchFile{}, err
	}
	input.ID = &id
	if c.Status != "D" && caps != nil && caps.Unavailable == "" && caps.ComparisonUnavailable == "" {
		for _, cap := range fileCapabilities(caps.NewCapabilities, safeText(input.Path)) {
			if aiCapabilityName.MatchString(cap.Name) && !slices.Contains(input.NewCapabilities, cap.Name) {
				input.NewCapabilities = append(input.NewCapabilities, cap.Name)
				if len(input.NewCapabilities) == 8 {
					break
				}
			}
		}
	}
	encoded, err := input.encode()
	if err != nil && len(input.NewCapabilities) != 0 {
		// Prefer a complete diff over optional hints near the size limit.
		input.NewCapabilities = nil
		encoded, err = input.encode()
	}
	if err != nil {
		return aiBatchFile{}, err
	}
	return aiBatchFile{id: id, change: c, patch: v.Patch, patchID: v.PatchID, encoded: encoded, hasCapabilities: len(input.NewCapabilities) > 0}, nil
}

type aiBatch struct {
	files []aiBatchFile
	size  int
}

// Every prepared file fits an empty batch. Each additional file uses the
// remaining numbered-diff allowance, including the comma between files.
func (b *aiBatch) add(f aiBatchFile) bool {
	size := b.size + len(f.encoded)
	if len(b.files) > 0 {
		if b.files[0].change.Module != f.change.Module {
			return false
		}
		size++
	}
	if size > maxAINumberedDiff {
		return false
	}
	b.files = append(b.files, f)
	b.size = size
	return true
}

func (b aiBatch) promptBytes() int {
	if len(b.files) == 0 {
		return 0
	}
	return b.size + len(`{"files":[]}`)
}

func runAIBatch(ctx context.Context, dir, provider, model string, b aiBatch) (map[int][]note, string, error) {
	if len(b.files) == 0 {
		return nil, "", errors.New("no changed text files to review")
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
	selection := aiModelSelection{requested: model, trackUsage: true}
	response, err := reviewAIInput(ctx, dir, provider, &selection, prompt)
	if err != nil {
		return nil, selection.name(), err
	}
	used := selection.name()
	notes, err := b.notes(provider, used, response)
	return notes, used, err
}

func (b aiBatch) notes(provider, model string, response []byte) (map[int][]note, error) {
	type fileFinding struct {
		aiFinding
		File *int `json:"file"`
	}
	findings, err := decodeAIFindings[fileFinding](response, 64)
	if err != nil {
		return nil, err
	}
	byFile := make(map[int][]aiFinding)
	for _, f := range findings {
		if f.File == nil {
			return nil, errors.New("AI review finding omitted its file ID")
		}
		byFile[*f.File] = append(byFile[*f.File], f.aiFinding)
	}
	// Only server-supplied IDs in this batch can select a file. Validate the
	// entire response before returning any notes to the caller for storage.
	notes := make(map[int][]note)
	for _, f := range b.files {
		raw, ok := byFile[f.id]
		if !ok {
			continue
		}
		notes[f.id], err = aiNotes(provider, model, f.change, f.patch, raw)
		if err != nil {
			return nil, err
		}
		delete(byFile, f.id)
	}
	if len(byFile) > 0 {
		return nil, errors.New("AI review cited a file outside the supplied batch")
	}
	return notes, nil
}
