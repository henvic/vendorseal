package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/display"
	reportpkg "github.com/henvic/vendorseal/internal/report"
	"github.com/henvic/vendorseal/internal/review"
)

// errScanRedFlags signals that a completed scan reported red flags under
// --fail-on-red-flags, exiting with status 3.
var errScanRedFlags = errors.New("scan reported red flags")

// These signal exits have already been reported with the partial results.
var (
	errScanInterrupted = errors.New("scan interrupted")
	errScanTerminated  = errors.New("scan terminated")
)

// scanOptions holds flag values and runtime dependencies for the scan subcommand.
type scanOptions struct {
	ai.Options
	env                              review.Env
	client                           *ai.Client
	logger                           *slog.Logger
	include, exclude                 modulePatterns
	format                           string
	allowCLI, dryRun, failOnRedFlags bool
}

// aiClient returns the configured AI client or a default zero-value client.
func (s scanOptions) aiClient() *ai.Client {
	if s.client != nil {
		return s.client
	}
	return &ai.Client{}
}

// log returns the configured logger or a logger that discards all output.
func (s scanOptions) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.New(slog.DiscardHandler)
}

// modulePatterns holds compiled regular expressions used to filter dependency module paths.
type modulePatterns []*regexp.Regexp

// add compiles pattern as a Go regular expression and appends it to p.
func (p *modulePatterns) add(pattern string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	*p = append(*p, re)
	return nil
}

// matches reports whether any pattern in p matches module.
func (p *modulePatterns) matches(module string) bool {
	for _, re := range *p {
		if re.MatchString(module) {
			return true
		}
	}
	return false
}

// scanComparison describes the Git revision comparison and optional module scope of a scan.
type scanComparison struct {
	Range        string `json:"range,omitempty"`
	Base         string `json:"base"`
	Target       string `json:"target,omitempty"`
	MergeBase    bool   `json:"mergeBase,omitempty"`
	BaseCommit   string `json:"baseCommit,omitempty"`
	TargetCommit string `json:"targetCommit,omitempty"`
	Module       string `json:"module,omitempty"`
}

// scanModuleVersion records the sanitized before and after versions of a matched module.
type scanModuleVersion struct {
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

// scanSummary is shared by the JSON report and the final JSONL record.
type scanSummary struct {
	Provider       string              `json:"provider"`
	Model          string              `json:"model"`
	DryRun         bool                `json:"dryRun"`
	Comparison     *scanComparison     `json:"comparison,omitempty"`
	ChangedModules int                 `json:"changedModules"`
	MatchedModules []string            `json:"matchedModules"`
	ModuleVersions []scanModuleVersion `json:"moduleVersions,omitempty"`
	Changed        int                 `json:"changedFiles"`
	Eligible       int                 `json:"eligibleFiles"`
	Reviewed       int                 `json:"reviewedFiles"`
	Batches        int                 `json:"batches"`
	InputBytes     int64               `json:"inputBytes"`
	Excluded       []scanExclusion     `json:"excluded"`
	RedFlags       int                 `json:"redFlags"`
	Error          string              `json:"error,omitempty"`
}

// scanReport retains the findings for formats that need a complete document.
type scanReport struct {
	scanSummary
	Findings []scanFinding `json:"findings"`
}

// scanRun keeps the output and counters for one scan. Streaming formats only
// retain the findings in the current batch.
type scanRun struct {
	scanReport
	opts         scanOptions
	out          *bufio.Writer
	stderr       io.Writer
	findingCount int
}

// scanExclusion records a changed file omitted from AI review and why it was skipped.
type scanExclusion struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// scanFinding represents an AI review finding on a changed dependency file in a scan report.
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

// run validates scan options, opens the review session, executes the scan,
// and writes the report in the requested format to out.
func (s scanOptions) run(ctx context.Context, dir, base, revRange, module string, out, stderr io.Writer) error {
	if s.Provider == "" || s.Model == "" {
		return usageError{errors.New("scan requires --provider and --model")}
	}
	s.Provider = ai.CanonicalProvider(s.Provider)
	s.APIOnly = !s.allowCLI
	if err := s.Validate(); err != nil {
		return usageError{err}
	}
	if s.format != "json" && s.format != "jsonl" && s.format != "text" && s.format != "markdown" {
		return usageError{errors.New("--format must be text, jsonl, json, or markdown")}
	}
	report := scanRun{opts: s, out: bufio.NewWriter(out), stderr: stderr}
	report.scanSummary = scanSummary{
		Provider: s.Provider, Model: s.Model, DryRun: s.dryRun,
		MatchedModules: []string{}, Excluded: []scanExclusion{},
	}
	report.Findings = []scanFinding{}
	s.log().Debug("starting scan",
		slog.String("provider", s.Provider),
		slog.String("model", display.Text(s.Model)),
		slog.String("format", s.format),
		slog.Bool("dry_run", s.dryRun),
		slog.Bool("api_only", s.APIOnly),
	)
	var closeErr error
	r, err := review.Open(ctx, dir, review.Options{Base: base, Range: revRange, Env: s.env})
	if err == nil {
		comp := r.Comparison()
		report.Comparison = &scanComparison{
			Range:        comp.Range,
			Base:         comp.Base,
			Target:       comp.Target,
			MergeBase:    comp.MergeBase,
			BaseCommit:   comp.BaseCommit,
			TargetCommit: comp.TargetCommit,
			Module:       module,
		}
		err = report.scan(ctx, r, module)
		closeErr = r.Close()
		if writeErr := report.out.Flush(); writeErr != nil {
			// A failed output stream cannot receive a partial report.
			return errors.Join(writeErr, closeErr)
		}
	}
	// A canceled Git or Go command may return a subprocess exit error.
	// Keep any snapshot cleanup failure visible even after an interrupt.
	if closeErr != nil {
		err = errors.Join(err, closeErr)
	} else if err != nil && ctx.Err() == context.Canceled {
		err = errScanInterrupted
	}
	if writeErr := report.finish(err); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	if err == nil && s.failOnRedFlags && report.RedFlags > 0 {
		return errScanRedFlags
	}
	return err
}

// scan filters changed dependency modules, batches eligible files for AI review,
// records excluded inputs, and populates report.
func (report *scanRun) scan(ctx context.Context, r *review.Session, module string) error {
	opts := report.opts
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
				report.ModuleVersions = append(report.ModuleVersions, scanModuleVersion{
					Name:   c.Module,
					Before: reportpkg.SanitizeVersion(c.OldVersion),
					After:  reportpkg.SanitizeVersion(c.NewVersion),
				})
			}
		}
		if selected {
			ids = append(ids, i)
		}
	}
	report.Changed = len(ids)
	if opts.format == "text" && !opts.dryRun {
		fmt.Fprintf(report.out, "Comparison: %s\n", report.Comparison.text())
		if err := report.out.Flush(); err != nil {
			return err
		}
	}
	batch := opts.aiClient().NewBatch(opts.Provider)
	batchNum := 0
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
			batchNum++
			if err := report.batch(ctx, r, batchNum, full); err != nil {
				return err
			}
		}
	}
	if batch.Len() > 0 {
		batchNum++
		return report.batch(ctx, r, batchNum, batch)
	}
	return ctx.Err()
}

// batch accounts for b in report and, unless running in dry-run mode, sends b
// to client, revalidates the reviewed files, and records any findings.
func (report *scanRun) batch(ctx context.Context, r *review.Session, batchNum int, b ai.Batch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mod := b.File(0).Change.Module
	log := report.opts.log()
	if report.DryRun {
		requests, promptBytes := b.Plan()
		report.Batches += requests
		report.InputBytes += int64(promptBytes)
		log.Debug("planned scan batch",
			slog.String("module", display.Text(mod)),
			slog.Int("batch", batchNum),
			slog.Int("requests", requests),
			slog.Int("files", b.Len()),
			slog.Int("prompt_bytes", promptBytes),
		)
		return nil
	}
	client, opts := report.opts.aiClient(), report.opts.Options
	if batchNum == 1 && !opts.APIOnly && report.stderr != nil {
		if warning := client.CLIAuthWarning(opts.Provider); warning != "" {
			fmt.Fprintf(report.stderr, "Warning: %s\n", warning)
		}
	}
	log.Debug("reviewing scan batch",
		slog.String("module", display.Text(mod)),
		slog.Int("batch", batchNum),
		slog.Int("files", b.Len()),
	)
	reqCtx := ai.WithRequest(ctx, func(promptBytes int) {
		report.Batches++
		report.InputBytes += int64(promptBytes)
	})
	notes, model, err := client.ReviewBatch(reqCtx, r.RepoRoot(), opts, b)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("timed out after %s", ai.Timeout)
		}
		log.Debug("scan batch failed",
			slog.String("module", display.Text(mod)),
			slog.Int("batch", batchNum),
			slog.String("error", display.Text(err.Error())),
		)
		return fmt.Errorf("%s review of %s (batch %d): %w", opts.Provider, mod, batchNum, err)
	}
	if !review.ValidModel(model) {
		model = opts.Model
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
			findingModel := model
			if review.ValidModel(n.Model) {
				findingModel = n.Model
			}
			if err := report.record(scanFinding{Assessment: n.Assessment, Path: f.Change.Path, Module: f.Change.Module,
				Side: side, Start: n.Start, End: n.End, Comment: n.Comment, Model: findingModel}); err != nil {
				return err
			}
		}
	}
	report.Reviewed += b.Len()
	return report.out.Flush()
}

// text formats the comparison as a single-line summary for plain-text scan output.
func (c scanComparison) text() string {
	short := func(h string) string { return h[:min(7, len(h))] }
	if c.Target == "" {
		base := display.Text(c.Base)
		if c.BaseCommit != "" {
			return fmt.Sprintf("%s (%s) → working tree", base, short(c.BaseCommit))
		}
		return fmt.Sprintf("%s → working tree", base)
	}
	header := display.Text(c.Base) + ".." + display.Text(c.Target)
	if c.MergeBase {
		header = display.Text(c.Base) + "..." + display.Text(c.Target)
	}
	if c.BaseCommit != "" && c.TargetCommit != "" {
		if c.MergeBase {
			return fmt.Sprintf("%s (merge base %s → %s)", header, short(c.BaseCommit), short(c.TargetCommit))
		}
		return fmt.Sprintf("%s (%s → %s)", header, short(c.BaseCommit), short(c.TargetCommit))
	}
	return header
}

// formatVersionDelta formats a module's before and after versions for plain-text output.
func formatVersionDelta(before, after string) string {
	switch {
	case before == "" && after == "":
		return ""
	case before == "":
		return "added " + after
	case after == "":
		return "removed " + before
	case before == after:
		return after
	default:
		return before + " → " + after
	}
}

// location marks a finding's line range only when it refers to the old revision.
func (f scanFinding) location() string {
	loc := fmt.Sprintf("%s:%d", display.Text(f.Path), f.Start)
	if f.Start != f.End {
		loc += fmt.Sprintf("-%d", f.End)
	}
	if f.Side == "old" {
		loc += " (old)"
	}
	return loc
}

// markdown renders report as sanitized GitHub-flavored Markdown.
func (report *scanReport) markdown() string {
	in := reportpkg.ScanMarkdownInput{
		Provider:       ai.ProviderName(report.Provider),
		Model:          display.Text(report.Model),
		DryRun:         report.DryRun,
		ChangedModules: report.ChangedModules,
		Changed:        report.Changed,
		Eligible:       report.Eligible,
		Reviewed:       report.Reviewed,
		Batches:        report.Batches,
		InputBytes:     report.InputBytes,
		Error:          display.Text(report.Error),
	}
	if report.Comparison != nil {
		in.Comparison = &reportpkg.Comparison{
			Base:         display.Text(report.Comparison.Base),
			Target:       display.Text(report.Comparison.Target),
			MergeBase:    report.Comparison.MergeBase,
			BaseCommit:   report.Comparison.BaseCommit,
			TargetCommit: report.Comparison.TargetCommit,
			Module:       display.Text(report.Comparison.Module),
		}
	}
	for _, m := range report.MatchedModules {
		in.MatchedModules = append(in.MatchedModules, display.Text(m))
	}
	for _, m := range report.ModuleVersions {
		in.ModuleVersions = append(in.ModuleVersions, reportpkg.ModuleChange{
			Name:   display.Text(m.Name),
			Before: display.Text(m.Before),
			After:  display.Text(m.After),
		})
	}
	for _, ex := range report.Excluded {
		in.Excluded = append(in.Excluded, reportpkg.ExcludedFile{Path: display.Text(ex.Path), Reason: display.Text(ex.Reason)})
	}
	for _, f := range report.Findings {
		model := display.Text(cmp.Or(f.Model, report.Model))
		in.Findings = append(in.Findings, reportpkg.ScanFinding{
			Location: f.location(),
			Author:   reportpkg.FormatAuthor(ai.ProviderName(report.Provider), model, false),
			Text:     reportpkg.FormatNoteText(cmp.Or(report.Provider, "ai"), display.Multiline(f.Comment), display.Multiline(f.Evidence), display.Multiline(f.Check)),
			RedFlag:  f.RedFlag,
		})
	}
	return reportpkg.FormatScanMarkdown(in)
}

// record publishes a validated finding or saves it for the final document.
func (report *scanRun) record(f scanFinding) error {
	report.findingCount++
	if f.RedFlag {
		report.RedFlags++
	}
	switch report.opts.format {
	case "text":
		f.writeText(report.out)
	case "jsonl":
		return json.NewEncoder(report.out).Encode(struct {
			Type string `json:"type"`
			scanFinding
		}{"finding", f})
	default:
		report.Findings = append(report.Findings, f)
	}
	return nil
}

// finish emits the summary once, including partial results on failure.
func (report *scanRun) finish(scanErr error) error {
	w := report.out
	if scanErr != nil {
		report.Error = scanErr.Error()
	}
	if scanErr == errScanInterrupted && report.opts.format != "text" && report.stderr != nil {
		fmt.Fprintln(report.stderr, "\nScan interrupted.")
	}
	switch report.opts.format {
	case "json":
		if err := json.NewEncoder(w).Encode(report.scanReport); err != nil {
			return err
		}
	case "jsonl":
		if err := json.NewEncoder(w).Encode(struct {
			Type string `json:"type"`
			scanSummary
			FindingCount int `json:"findingCount"`
		}{"summary", report.scanSummary, report.findingCount}); err != nil {
			return err
		}
	case "markdown":
		w.WriteString(report.markdown())
	case "text":
		// Keep redirected reports self-contained even if a scan stopped early.
		if scanErr == errScanInterrupted {
			fmt.Fprintln(w, "\nScan interrupted.")
		} else if scanErr != nil {
			fmt.Fprintf(w, "Scan failed: %s\n", display.Text(report.Error))
		}
		report.writeTextSummary(w, report.findingCount)
	}
	return w.Flush()
}

// writeTextSummary prints the plan for a dry run or totals for the completed batches.
func (report *scanSummary) writeTextSummary(w io.Writer, findings int) {
	if report.DryRun {
		fmt.Fprintln(w, "Dry run")
		if report.Comparison != nil {
			fmt.Fprintf(w, "Comparison: %s\n", report.Comparison.text())
		}
		fmt.Fprintf(w, "Files: %d changed, %d eligible, %d excluded\nPlanned requests: %d\nInput bytes: %d\n",
			report.Changed, report.Eligible, len(report.Excluded), report.Batches, report.InputBytes)
	}
	if report.Error == "" && report.ChangedModules == 0 {
		fmt.Fprintln(w, "No dependency modules changed.")
	} else if report.ChangedModules > 0 && len(report.MatchedModules) == 0 {
		fmt.Fprintf(w, "Changed modules: %d. None matched the module filters.\n", report.ChangedModules)
	} else if len(report.MatchedModules) > 0 && (report.DryRun || len(report.MatchedModules) < report.ChangedModules) {
		fmt.Fprintf(w, "Matched modules (%d of %d changed):\n", len(report.MatchedModules), report.ChangedModules)
		versions := make(map[string]scanModuleVersion, len(report.ModuleVersions))
		for _, mv := range report.ModuleVersions {
			versions[mv.Name] = mv
		}
		for _, module := range report.MatchedModules {
			if mv, ok := versions[module]; ok && (mv.Before != "" || mv.After != "") {
				fmt.Fprintf(w, "  %s (%s)\n", display.Text(module), display.Text(formatVersionDelta(mv.Before, mv.After)))
			} else {
				fmt.Fprintln(w, "  "+display.Text(module))
			}
		}
	}
	for _, skip := range report.Excluded {
		fmt.Fprintf(w, "Excluded %s: %s\n", display.Text(skip.Path), display.Text(skip.Reason))
	}
	if !report.DryRun {
		fmt.Fprintf(w, "Files: %d changed, %d reviewed, %d excluded\nFindings: %d · Red flags: %d\n",
			report.Changed, report.Reviewed, len(report.Excluded), findings, report.RedFlags)
	}
}

// writeText formats a single finding, including any supporting evidence and checks.
func (f scanFinding) writeText(w io.Writer) {
	writeIndented := func(label, body string) {
		for i, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
			if i == 0 {
				fmt.Fprintln(w, "  "+label+": "+display.Text(line))
			} else if line == "" {
				fmt.Fprintln(w)
			} else {
				fmt.Fprintln(w, "    "+display.Text(line))
			}
		}
	}
	fmt.Fprint(w, f.location(), ": ")
	if f.RedFlag {
		fmt.Fprint(w, "[Red flag] ")
	}
	for i, line := range strings.Split(strings.ReplaceAll(f.Comment, "\r\n", "\n"), "\n") {
		if i > 0 && line != "" {
			fmt.Fprint(w, "  ")
		}
		fmt.Fprintln(w, display.Text(line))
	}
	if f.Evidence != "" {
		writeIndented("Evidence", f.Evidence)
	}
	if f.Check != "" {
		writeIndented("Check", f.Check)
	}
}
