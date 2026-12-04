package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

var errScanRedFlags = errors.New("scan reported red flags")

type scanOptions struct {
	ai.Options
	include, exclude       modulePatterns
	format                 string
	dryRun, failOnRedFlags bool
}

type modulePatterns []*regexp.Regexp

func (p *modulePatterns) add(pattern string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	*p = append(*p, re)
	return nil
}

func (p modulePatterns) matches(module string) bool {
	for _, re := range p {
		if re.MatchString(module) {
			return true
		}
	}
	return false
}

type scanReport struct {
	prompts        []int
	CostEstimate   *ai.Estimate    `json:"costEstimate,omitempty"`
	Provider       string          `json:"provider"`
	Model          string          `json:"model"`
	DryRun         bool            `json:"dryRun"`
	ChangedModules int             `json:"changedModules"`
	MatchedModules []string        `json:"matchedModules"`
	Changed        int             `json:"changedFiles"`
	Eligible       int             `json:"eligibleFiles"`
	Reviewed       int             `json:"reviewedFiles"`
	Batches        int             `json:"batches"`
	InputBytes     int64           `json:"inputBytes"`
	Excluded       []scanExclusion `json:"excluded"`
	Findings       []scanFinding   `json:"findings"`
	RedFlags       int             `json:"redFlags"`
	Error          string          `json:"error,omitempty"`
}

type scanExclusion struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type scanFinding struct {
	review.Assessment
	Path    string `json:"path"`
	Module  string `json:"module"`
	Side    string `json:"side"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Comment string `json:"comment"`
	Model   string `json:"model"`
}

func (s scanOptions) run(ctx context.Context, dir, base, module string, out io.Writer) error {
	if s.Provider == "" || s.Model == "" {
		return usageError{errors.New("scan requires --provider and --model")}
	}
	if err := s.Validate(); err != nil {
		return usageError{err}
	}
	if s.format != "json" && s.format != "text" {
		return usageError{errors.New("--format must be text or json")}
	}
	report := scanReport{Provider: s.Provider, Model: s.Model, DryRun: s.dryRun,
		MatchedModules: []string{}, Excluded: []scanExclusion{}, Findings: []scanFinding{}}
	r, err := review.Open(ctx, dir, review.Options{Base: base})
	if err == nil {
		err = report.scan(ctx, r, module, s)
		err = errors.Join(err, r.Close())
	}
	if err == nil && report.DryRun {
		e := ai.ReviewEstimate(ctx, s.Options, report.prompts)
		report.CostEstimate = &e
		err = ctx.Err()
	}
	if err != nil {
		report.Error = err.Error()
	}
	if writeErr := report.write(out, s.format); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	if err == nil && s.failOnRedFlags && report.RedFlags > 0 {
		return errScanRedFlags
	}
	return err
}

func (report *scanReport) scan(ctx context.Context, r *review.Session, module string, opts scanOptions) error {
	var ids []int
	var lastModule string
	var selected bool
	for i, c := range r.Changes {
		if c.GeneratedManifest {
			continue
		}
		// Session changes are grouped by module, so evaluate its filters once.
		if report.ChangedModules == 0 || lastModule != c.Module {
			lastModule = c.Module
			report.ChangedModules++
			selected = (module == "" || module == c.Module) &&
				(len(opts.include) == 0 || opts.include.matches(c.Module)) && !opts.exclude.matches(c.Module)
			if selected {
				report.MatchedModules = append(report.MatchedModules, c.Module)
			}
		}
		if selected {
			ids = append(ids, i)
		}
	}
	report.Changed = len(ids)
	var batch ai.Batch
	for _, id := range ids {
		c := r.Changes[id]
		v, err := r.File(ctx, c)
		if err != nil {
			return err
		}
		full, err := batch.Append(id, c, v, nil)
		if reason, ok := errors.AsType[ai.InputError](err); ok {
			report.Excluded = append(report.Excluded, scanExclusion{Path: c.Path, Reason: reason.Error()})
			continue
		}
		if err != nil {
			return err
		}
		report.Eligible++
		if full.Len() > 0 {
			if err := report.batch(ctx, r, opts.Options, full); err != nil {
				return err
			}
		}
	}
	if batch.Len() > 0 {
		return report.batch(ctx, r, opts.Options, batch)
	}
	return ctx.Err()
}

func (report *scanReport) batch(ctx context.Context, r *review.Session, opts ai.Options, b ai.Batch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	report.Batches++
	report.InputBytes += int64(b.PromptBytes())
	if report.DryRun {
		report.prompts = append(report.prompts, b.EstimatedInputTokens())
		return nil
	}
	notes, model, err := ai.ReviewBatch(ctx, r.RepoRoot(), opts, b)
	if err != nil {
		return fmt.Errorf("%s review of %s (batch %d): %w", opts.Provider, b.File(0).Change.Module, report.Batches, err)
	}
	// Findings may rely on more than one file in the same prompt.
	for i := range b.Len() {
		if err := r.Validate(b.File(i).Change); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range b.Len() {
		f := b.File(i)
		for _, n := range notes[f.ID] {
			side := "new"
			if n.Old {
				side = "old"
			}
			if n.RedFlag {
				report.RedFlags++
			}
			report.Findings = append(report.Findings, scanFinding{Assessment: n.Assessment, Path: f.Change.Path, Module: f.Change.Module,
				Side: side, Start: n.Start, End: n.End, Comment: n.Comment, Model: model})
		}
	}
	report.Reviewed += b.Len()
	return nil
}

func (report scanReport) write(out io.Writer, format string) error {
	if format == "json" {
		return json.NewEncoder(out).Encode(report)
	}
	w := bufio.NewWriter(out)
	if report.DryRun {
		fmt.Fprintf(w, "Dry run\nFiles: %d changed, %d eligible, %d excluded\nPlanned requests: %d\nInput bytes: %d\n",
			report.Changed, report.Eligible, len(report.Excluded), report.Batches, report.InputBytes)
		if e := report.CostEstimate; e != nil {
			fmt.Fprintf(w, "Estimated tokens: %d input, %d–%d output\n", e.InputTokens, e.OutputLow, e.OutputHigh)
			total, label := e.Total, "Estimated cost (USD)"
			if e.ReferenceUSD != nil {
				total, label = e.ReferenceUSD, "Model list price (USD)"
				fmt.Fprintf(w, "Public API rates for %s. Your plan allowances and provider fees are excluded.\n", e.ReferenceModel)
			}
			if total != nil {
				fmt.Fprintf(w, "%s: $%.5g–$%.5g\n", label, total.Low, total.High)
				for _, rate := range e.Lines {
					fmt.Fprintf(w, "  %d request(s): input $%g/1M ($%.5g), output $%g/1M ($%.5g–$%.5g)\n", rate.Requests, rate.InputRate, rate.InputUSD, rate.OutputRate, rate.OutputUSD.Low, rate.OutputUSD.High)
				}
			} else {
				fmt.Fprintln(w, "Pricing unavailable. "+e.Reason)
			}
			if e.Source != "" {
				fmt.Fprint(w, "Pricing source: "+e.Source)
				if e.Fetched != nil {
					fmt.Fprint(w, " · fetched "+e.Fetched.Format(time.RFC3339))
				}
				if e.Stale {
					fmt.Fprint(w, " · stale cached rates")
				}
				fmt.Fprintln(w)
			}
			fmt.Fprintln(w, e.Basis)
		}
	} else {
		fmt.Fprintf(w, "Files: %d changed, %d reviewed, %d excluded\nFindings: %d · Red flags: %d\n",
			report.Changed, report.Reviewed, len(report.Excluded), len(report.Findings), report.RedFlags)
	}
	if report.Error == "" && report.ChangedModules == 0 {
		fmt.Fprintln(w, "No dependency modules changed.")
	} else if report.ChangedModules > 0 && len(report.MatchedModules) == 0 {
		fmt.Fprintf(w, "Changed modules: %d. None matched the module filters.\n", report.ChangedModules)
	} else if report.DryRun && len(report.MatchedModules) > 0 {
		fmt.Fprintf(w, "Matched modules (%d of %d changed):\n", len(report.MatchedModules), report.ChangedModules)
		for _, module := range report.MatchedModules {
			fmt.Fprintln(w, "  "+display.Text(module))
		}
	}
	for _, skip := range report.Excluded {
		fmt.Fprintf(w, "Excluded %s: %s\n", display.Text(skip.Path), display.Text(skip.Reason))
	}
	for _, f := range report.Findings {
		if f.RedFlag {
			fmt.Fprint(w, "[Red flag] ")
		}
		fmt.Fprintf(w, "%s:%d", display.Text(f.Path), f.Start)
		if f.Start != f.End {
			fmt.Fprintf(w, "-%d", f.End)
		}
		fmt.Fprintf(w, " (%s): ", f.Side)
		for i, line := range strings.Split(f.Comment, "\n") {
			if i > 0 && line != "" {
				fmt.Fprint(w, "  ")
			}
			fmt.Fprintln(w, display.Text(line))
		}
		if f.Evidence != "" {
			fmt.Fprintln(w, "  Evidence: "+display.Text(f.Evidence))
		}
		if f.Check != "" {
			fmt.Fprintln(w, "  Check: "+display.Text(f.Check))
		}
	}
	if report.Error != "" {
		fmt.Fprintf(w, "Scan failed: %s\n", display.Text(report.Error))
	}
	return w.Flush()
}
