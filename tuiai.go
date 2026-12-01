package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

type tuiAIReview struct {
	file     change
	patchID  string
	provider string
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan tuiAIResult
}

type tuiAIResult struct {
	notes []note
	err   error
}

func (b *browser) chooseProvider() {
	if b.ai != nil {
		b.status = "AI review already running · Esc cancel"
		return
	}
	b.providers = aiProviders(b.review.dir)
	if len(b.providers) == 0 {
		b.providers = nil
		b.status = "No AI review providers available"
		return
	}
	b.provider = min(b.provider, len(b.providers)-1)
	if b.providers[b.provider].Unavailable != "" {
		if i := slices.IndexFunc(b.providers, func(p aiProvider) bool { return p.Unavailable == "" }); i >= 0 {
			b.provider = i
		}
	}
}

func (b *browser) providerKey(k string) bool {
	switch k {
	case "escape", "left", "h":
		b.providers = nil
	case "q":
		return true
	case "up", "k":
		b.provider = max(0, b.provider-1)
	case "down", "j":
		b.provider = min(len(b.providers)-1, b.provider+1)
	case "\r", "\n":
		p := b.providers[b.provider]
		if p.Unavailable != "" {
			b.status = p.Name + ": " + p.Unavailable
			return false
		}
		if err := b.startAI(p.ID, runAIReview); err != nil {
			b.status = err.Error()
		}
		b.providers = nil
	}
	return false
}

func (b *browser) renderProviders(out io.Writer, rows, cols int) error {
	var lines []string
	if rows >= 3 {
		lines = append(lines, "\x1b[7m"+fitCells(" vendorseal  AI security review", cols)+"\x1b[0m")
	}
	if rows >= 4 {
		lines = append(lines, fitPath(safeText(b.file().Path), cols, cols/2))
	}
	if rows >= 6 {
		lines = append(lines, "", clipText(" Choose a provider to review this file’s diff.", cols))
	}
	room := max(1, rows-len(lines)-1)
	start := max(0, b.provider-room+1)
	for i := start; i < min(len(b.providers), start+room); i++ {
		p := b.providers[i]
		label := p.Name
		if p.Unavailable != "" {
			label += " · " + p.Unavailable
		} else if p.Auth != "" {
			label += " · " + p.Auth
		}
		line := clipText("   "+safeText(label), cols)
		if i == b.provider {
			line = "\x1b[7m" + fitCells(" › "+safeText(label), cols) + "\x1b[0m"
		}
		lines = append(lines, line)
	}
	hint := "Enter sends diff to provider   ↑↓ choose   Esc cancel"
	if b.status != "" {
		hint = b.status
	}
	if len(lines) < rows {
		for len(lines) < rows-1 {
			lines = append(lines, "")
		}
		lines = append(lines, clipText(" "+safeText(hint), cols))
	}
	_, err := io.WriteString(out, "\x1b[H\x1b[J"+strings.Join(lines, "\r\n"))
	return err
}

func (b *browser) startAI(provider string, run func(context.Context, string, string, change, fileView) ([]note, error)) error {
	c := b.file()
	v, err := b.review.File(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &tuiAIReview{file: c, patchID: v.PatchID, provider: provider, ctx: ctx, cancel: cancel, done: make(chan tuiAIResult, 1)}
	b.ai = job
	// Only the event loop accesses the browser, review cache and notebook.
	go func() {
		notes, err := run(ctx, b.review.dir, provider, c, v)
		job.done <- tuiAIResult{notes: notes, err: err}
	}()
	return nil
}

func (b *browser) aiResults() <-chan tuiAIResult {
	if b.ai == nil {
		return nil
	}
	return b.ai.done
}

func (b *browser) stopAI() {
	if b.ai != nil {
		b.ai.cancel()
		<-b.ai.done
		b.ai = nil
	}
}

func (b *browser) finishAI(result tuiAIResult) {
	job := b.ai
	b.ai = nil
	defer job.cancel()
	if job.ctx.Err() != nil || errors.Is(result.err, context.Canceled) {
		b.status = "AI review canceled"
		return
	}
	if result.err != nil {
		b.status = "AI review failed: " + result.err.Error()
		return
	}
	v, err := b.review.File(job.file)
	if err == nil && v.PatchID != job.patchID {
		err = errReviewChanged
	}
	if err != nil {
		b.status = "AI review discarded: " + err.Error()
		return
	}
	added, err := b.notes.AddToolNotes(job.file, v.Patch, result.notes)
	if added > 0 {
		pane := b.view
		if pane == noteScreen {
			pane = b.listOrigin
		}
		if (pane == diffScreen || pane == sourceScreen) && b.file() == job.file {
			b.refreshNotes(job.file)
		}
		if b.view == noteScreen {
			selected := -1
			if len(b.shownNotes) > 0 {
				selected = b.selectedNote().note
			}
			file := slices.Index(b.review.Files, job.file)
			for i := len(b.notes.notes) - added; i < len(b.notes.notes); i++ {
				b.allNotes = append(b.allNotes, reviewNote{file: file, note: i})
			}
			b.notes.sortReviewNotes(b.allNotes)
			b.setNoteScope(b.noteFile, selected)
		}
	}
	if err != nil {
		b.status = fmt.Sprintf("AI review saved %d notes before error: %v", added, err)
		return
	}
	summary := "No findings reported"
	if len(result.notes) > 0 {
		summary = fmt.Sprintf("%d findings, %d new notes", len(result.notes), added)
	}
	b.status = fmt.Sprintf("AI review · %s · %s · %s", summary, job.provider, job.file.Path)
}
