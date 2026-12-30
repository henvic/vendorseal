package webui

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/report"
	"github.com/henvic/vendorseal/internal/review"
)

// serveSummary handles GET /api/summary, returning either the full review report
// or a lightweight scan-status refresh when scans=1.
func (a *webAPI) serveSummary(w http.ResponseWriter, r *http.Request) {
	// Refresh only scan data while the dialog is open. Don't repeatedly
	// reload the notebook, revalidate files or walk saved AI runs.
	if r.URL.Query().Get("scans") == "1" {
		webJSON(w, a.summaryScans(), nil)
		return
	}
	resume := pauseWriteDeadline(w)
	result, err := a.summary(r.Context())
	resume()
	webJSON(w, result, err)
}

// summary assembles a report.ReviewReport from the checklist, saved AI module
// coverage, notebook notes, validated file changes, and scanner snapshots.
func (a *webAPI) summary(ctx context.Context) (*report.ReviewReport, error) {
	marks, err := a.shared.checklist.load()
	if err != nil {
		return nil, err
	}
	covered, err := a.analyzedModules(ctx)
	if err != nil {
		return nil, err
	}
	book, err := a.openNotebook(ctx)
	if err != nil {
		return nil, err
	}
	list, err := book.List(ctx, a.shared.review, a.shared.files, a.shared.module)
	if err != nil {
		return nil, err
	}
	if list.ChangedFiles != 0 {
		return nil, review.ErrChanged
	}
	in := report.ReviewInput{
		Comparison: report.Comparison{
			Base:         a.index.Base,
			Target:       a.index.Target,
			MergeBase:    a.index.MergeBase,
			BaseCommit:   a.index.BaseCommit,
			TargetCommit: a.index.TargetCommit,
			Module:       display.Text(a.shared.module),
		},
		SkippedNotes: len(book.Skipped),
	}
	for _, item := range list.Current {
		n := book.Notes[item.Note]
		annotation := displayAnnotation(n)
		author := "Human"
		if n.Tool != "" {
			author = report.FormatAuthor(ai.ProviderName(n.Tool), display.Text(n.Model), n.Edited)
		}
		in.Notes = append(in.Notes, report.ReviewNote{
			Location: a.index.Files[item.File].Path + ":" + n.Location(),
			Author:   author,
			Text:     report.FormatNoteText(n.Tool, annotation.Comment, annotation.Evidence, annotation.Check),
			RedFlag:  annotation.RedFlag,
			Resolved: n.Resolved,
		})
	}
	modules := make(map[string]*report.ModuleChange)
	for i, f := range a.index.Files {
		if f.GeneratedManifest || f.Status == "=" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := a.shared.review.Validate(a.shared.files[i]); err != nil {
			return nil, err
		}
		m := modules[f.Module]
		if m == nil {
			m = &report.ModuleChange{Name: f.Module, Before: summaryVersion(f.OldVersion), After: summaryVersion(f.NewVersion)}
			modules[f.Module] = m
			if covered[f.Module] {
				in.Analyzed++
			}
		}
		m.Changed++
		if marks[a.shared.files[i].ComparisonID()] {
			m.Reviewed++
		}
	}
	for _, name := range slices.Sorted(maps.Keys(modules)) {
		in.Modules = append(in.Modules, *modules[name])
	}
	in.Scans = a.scanSummaryInput()
	built := report.BuildReview(in)
	return &built, nil
}

// summaryVersion sanitizes a module version specification so a local replacement
// cannot disclose a developer's directory layout.
func summaryVersion(spec string) string {
	return report.SanitizeVersion(spec)
}

// summaryScans builds an incremental scan-status update for the open summary dialog.
func (a *webAPI) summaryScans() report.ScanUpdate {
	return report.BuildScans(a.scanSummaryInput())
}

// scanSummaryInput snapshots current capslock and govulncheck results into a
// report.ScanInput scoped to the review.
func (a *webAPI) scanSummaryInput() report.ScanInput {
	work, caps := a.capslock.snapshot()
	vulns, govuln := a.govulncheck.snapshot()
	in := report.ScanInput{
		Platform:    a.target.String(),
		Capslock:    caps,
		Govulncheck: govuln,
	}
	if a.index.VulnerabilitiesSkipped {
		in.Govulncheck = "skipped"
	} else if govuln == "complete" {
		module := display.Text(a.shared.module)
		var owner string
		if module != "" {
			for _, f := range a.index.Files {
				if f.NewVersion != "" {
					owner, _ = analysis.ModuleRelease(module, f.NewVersion)
					break
				}
			}
		}
		inScope := func(name string) bool { return module == "" || name == module || name == owner }
		for _, v := range vulns.Findings {
			if inScope(v.Module) {
				in.Findings = append(in.Findings, report.Vulnerability{
					ID:           v.ID,
					Level:        v.Level,
					Module:       v.Module,
					Version:      v.Version,
					FixedVersion: v.FixedVersion,
					Summary:      v.Summary,
				})
			}
		}
		for _, name := range vulns.Unversioned {
			if inScope(name) {
				in.Unversioned++
				in.Govulncheck = "incomplete"
			}
		}
	}
	if a.index.CapabilitiesSkipped {
		in.Capslock = "skipped"
		return in
	}
	hasGoPackages := false
	for _, pkgs := range a.shared.modules {
		if len(pkgs) > 0 {
			hasGoPackages = true
			break
		}
	}
	if a.index.Capabilities && !hasGoPackages {
		in.Capslock = "complete"
		return in
	}
	if caps != "complete" {
		return in
	}
	scan := work.Latest("")
	if scan.Comparison != nil {
		in.Capslock = "comparing"
		return in
	}
	if scan.ComparisonFailed() {
		in.Capslock = "incomplete"
	}
	platform := scan.TargetPlatform()
	for _, module := range slices.Sorted(maps.Keys(a.shared.modules)) {
		names := make(map[string]bool)
		for pkg := range a.shared.modules[module] {
			p := scan.Packages.ForPackagePlatform(pkg, platform)
			if p.Excluded {
				continue
			}
			if p.Unavailable != "" || p.ComparisonUnavailable != "" {
				in.Capslock = "incomplete"
				continue
			}
			for _, c := range p.NewCapabilities {
				names[c.Name] = true
			}
		}
		if len(names) != 0 {
			in.Gains = append(in.Gains, report.CapabilityGain{Module: module, Capabilities: slices.Sorted(maps.Keys(names))})
		}
	}
	return in
}
