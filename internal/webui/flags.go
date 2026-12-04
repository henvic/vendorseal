package webui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

type flagAnchor struct {
	PatchID  string `json:"patchID,omitempty"`
	SourceID string `json:"sourceID,omitempty"`
	Old      bool   `json:"old"`
	Line     int    `json:"line"`
}

type webFlag struct {
	flagAnchor
	File    int         `json:"file"`
	Excerpt string      `json:"excerpt"`
	Context string      `json:"context,omitempty"`
	Row     excerptLine `json:"row"`
}

// Empty files record flags privately alongside review progress. The filename
// contains the path hash and anchor; no file paths or source text are stored.
func (s reviewChecklist) setFlag(path string, anchor flagAnchor, present bool) error {
	digest, kind := anchor.PatchID, "diff"
	if anchor.SourceID != "" {
		digest, kind = anchor.SourceID, "source"
	}
	if !validReviewKey(digest) || anchor.Line < 1 || (anchor.SourceID == "") == (anchor.PatchID == "") {
		return fs.ErrInvalid
	}
	side := "new"
	if anchor.Old {
		side = "old"
	}
	name := strings.Join([]string{reviewKey(path), kind, digest, side, strconv.Itoa(anchor.Line)}, ".")
	return s.setMarker("flags", name, present)
}

func (s reviewChecklist) flags() (map[string][]flagAnchor, error) {
	root, err := s.open("flags", false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	flags := make(map[string][]flagAnchor)
	for _, entry := range entries {
		parts := strings.Split(entry.Name(), ".")
		if !entry.Type().IsRegular() || len(parts) != 5 || !validReviewKey(parts[0]) || !validReviewKey(parts[2]) ||
			(parts[3] != "new" && parts[3] != "old") {
			continue
		}
		line, err := strconv.Atoi(parts[4])
		if err != nil || line < 1 || strconv.Itoa(line) != parts[4] {
			continue
		}
		anchor := flagAnchor{Old: parts[3] == "old", Line: line}
		switch parts[1] {
		case "source":
			anchor.SourceID = parts[2]
		case "diff":
			anchor.PatchID = parts[2]
		default:
			continue
		}
		flags[parts[0]] = append(flags[parts[0]], anchor)
	}
	return flags, nil
}

const previewBytes = 240

// flagExcerpt bounds the raw input before escaping control characters for display.
func flagExcerpt(line string) string {
	return clipExcerpt(strings.TrimLeft(line, " \t"), previewBytes)
}

func clipExcerpt(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func flagWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// flagsInView checks each anchor against the same source or diff that the user
// saw. Walk each representation at most once, even with many flagged lines.
func flagsInView(ctx context.Context, file int, c review.Change, v review.View, anchors []flagAnchor) []webFlag {
	if v.Binary || len(anchors) == 0 || c.GeneratedManifest {
		return nil
	}
	matches := make(map[flagAnchor]bool)
	var patch, source bool
	for _, f := range anchors {
		switch {
		case f.PatchID != "" && f.PatchID == v.PatchID:
			patch = true
		case f.SourceID != "" && f.SourceID == v.SourceID && f.Old == (c.Status == "D"):
			source = true
		default:
			continue
		}
		matches[f] = true
	}
	var found []webFlag
	add := func(f flagAnchor, row locatedRow, preceding *[3]string) {
		if matches[f] {
			delete(matches, f)
			excerpt := flagExcerpt(row.Text)
			flag := webFlag{flagAnchor: f, File: file, Excerpt: display.Source(excerpt), Row: row.display(clipExcerpt(row.Text, previewBytes))}
			if !strings.ContainsFunc(excerpt, flagWord) {
				for _, prev := range preceding {
					s := flagExcerpt(prev)
					if strings.ContainsFunc(s, flagWord) {
						flag.Context = display.Source(s)
						break
					}
				}
			}
			found = append(found, flag)
		}
		copy(preceding[1:], preceding[:2])
		preceding[0] = row.Text
	}
	if patch {
		var old, current [3]string
		for row := range excerptRows(ctx, v, false, false) {
			if row.Old == 0 && row.New == 0 {
				old, current = [3]string{}, [3]string{}
			}
			if row.Old > 0 {
				add(flagAnchor{PatchID: v.PatchID, Old: true, Line: row.Old}, row, &old)
			}
			if row.New > 0 {
				add(flagAnchor{PatchID: v.PatchID, Line: row.New}, row, &current)
			}
			if len(matches) == 0 {
				break
			}
		}
	}
	if source {
		old := c.Status == "D"
		var preceding [3]string
		for row := range excerptRows(ctx, v, true, old) {
			add(flagAnchor{SourceID: v.SourceID, Old: old, Line: row.position}, row, &preceding)
			if len(matches) == 0 {
				break
			}
		}
	}
	return found
}

func (a *webAPI) listFlags(ctx context.Context) (any, error) {
	flags, err := a.checklist.flags()
	if err != nil {
		return nil, err
	}
	out := struct {
		Flags   []webFlag `json:"flags"`
		Warning string    `json:"warning,omitempty"`
	}{Flags: []webFlag{}}
	if len(flags) == 0 {
		return out, nil
	}
	var changed int
	for id, c := range a.files {
		anchors := flags[reviewKey(c.Path)]
		if len(anchors) == 0 || c.GeneratedManifest {
			continue
		}
		v, err := a.review.CachedFile(ctx, c)
		if errors.Is(err, review.ErrChanged) {
			changed++
			continue
		}
		if err != nil {
			return nil, err
		}
		out.Flags = append(out.Flags, flagsInView(ctx, id, c, v, anchors)...)
	}
	if changed > 0 {
		out.Warning = fmt.Sprintf("Skipped changed files: %d. Reopen the review to refresh flags.", changed)
	}
	return out, ctx.Err()
}

func (a *webAPI) serveFlag(w http.ResponseWriter, r *http.Request) {
	var req struct {
		flagAnchor
		File    *int  `json:"file"`
		Flagged *bool `json:"flagged"`
	}
	if err := readWebJSON(w, r, 1024, &req); err != nil {
		webJSON(w, nil, err)
		return
	}
	if req.File == nil || *req.File < 0 || *req.File >= len(a.files) || req.Flagged == nil || req.Line < 1 ||
		(req.PatchID == "") == (req.SourceID == "") {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("provide a file, line, flag state and exactly one of patchID or sourceID")})
		return
	}
	c := a.files[*req.File]
	if c.GeneratedManifest {
		webJSON(w, nil, webError{http.StatusBadRequest, errors.New("generated manifests cannot be flagged")})
		return
	}
	v, err := a.review.CachedFile(r.Context(), c)
	if err != nil {
		webJSON(w, nil, err)
		return
	}
	if req.PatchID != "" && req.PatchID != v.PatchID || req.SourceID != "" && req.SourceID != v.SourceID {
		webJSON(w, nil, webError{http.StatusConflict, errors.New("this view has changed; reopen the review")})
		return
	}
	found := flagsInView(r.Context(), *req.File, c, v, []flagAnchor{req.flagAnchor})
	if err := r.Context().Err(); err != nil {
		webJSON(w, nil, err)
		return
	}
	if len(found) == 0 {
		webJSON(w, nil, webError{http.StatusUnprocessableEntity, errors.New("choose a numbered line in this view")})
		return
	}
	err = a.checklist.setFlag(c.Path, req.flagAnchor, *req.Flagged)
	webJSON(w, map[string]bool{"ok": true}, err)
}
