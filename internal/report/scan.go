package report

import (
	"fmt"
	"strconv"
	"strings"
)

// ScanMarkdownInput describes a CI scan report to render as Markdown.
type ScanMarkdownInput struct {
	Provider       string // display name (e.g. "Codex")
	Model          string
	DryRun         bool
	Comparison     *Comparison
	ChangedModules int
	MatchedModules []string
	ModuleVersions []ModuleChange
	Changed        int
	Eligible       int
	Reviewed       int
	Batches        int
	InputBytes     int64
	Excluded       []ExcludedFile
	Findings       []ScanFinding
	Error          string
}

// ExcludedFile records a changed file omitted from a CI scan and its reason.
type ExcludedFile struct {
	Path   string
	Reason string
}

// ScanFinding describes a single AI finding formatted for CI Markdown output.
type ScanFinding struct {
	Location string
	Author   string
	Text     string
	RedFlag  bool
}

// FormatScanMarkdown renders a CI scan report as sanitized GitHub-flavored Markdown.
func FormatScanMarkdown(in ScanMarkdownInput) string {
	var blocks []string
	if in.DryRun {
		blocks = append(blocks, "## Dependency scan (dry run)")
	} else {
		blocks = append(blocks, "## Dependency scan")
	}
	if in.Comparison != nil {
		_, compMD := in.Comparison.Spans()
		blocks = append(blocks, compMD)
	}
	if in.Error != "" {
		errText := strings.ReplaceAll(Text(Redact(in.Error)), "\n", "\n> ")
		blocks = append(blocks, "> **Scan failed:** "+errText)
	}

	var redFlags, findings []NoteEntry
	for _, f := range in.Findings {
		entry := NoteEntry{
			Location: Redact(f.Location),
			Author:   Redact(f.Author),
			Text:     Redact(f.Text),
		}
		if f.RedFlag {
			redFlags = append(redFlags, entry)
		} else {
			findings = append(findings, entry)
		}
	}

	var summary []string
	if in.Provider != "" || in.Model != "" {
		line := "- Provider: " + Text(Redact(in.Provider))
		if in.Model != "" {
			line += " (" + Code(Redact(in.Model)) + ")"
		}
		summary = append(summary, line)
	}
	switch {
	case in.Error == "" && in.ChangedModules == 0:
		summary = append(summary, "- No dependency modules changed")
	case in.ChangedModules > 0 && len(in.MatchedModules) == 0:
		summary = append(summary, fmt.Sprintf("- %s · none matched the module filters", numberOf(in.ChangedModules, "changed module")))
	case in.ChangedModules > 0:
		if len(in.MatchedModules) == in.ChangedModules {
			summary = append(summary, "- "+numberOf(in.ChangedModules, "changed module"))
		} else {
			summary = append(summary, fmt.Sprintf("- %d of %s matched", len(in.MatchedModules), numberOf(in.ChangedModules, "changed module")))
		}
	}
	if in.DryRun {
		summary = append(summary, fmt.Sprintf("- %s · %d eligible · %d excluded",
			numberOf(in.Changed, "changed file"), in.Eligible, len(in.Excluded)))
		summary = append(summary, fmt.Sprintf("- %s · %s",
			numberOf(in.Batches, "planned request"), numberOfBytes(in.InputBytes)))
	} else if in.Changed > 0 || len(in.Findings) > 0 || len(in.Excluded) > 0 {
		fileLine := fmt.Sprintf("- %d of %s reviewed", in.Reviewed, numberOf(in.Changed, "changed file"))
		if len(in.Excluded) > 0 {
			fileLine += fmt.Sprintf(" (%d excluded)", len(in.Excluded))
		}
		summary = append(summary, fileLine)
		total := len(redFlags) + len(findings)
		switch {
		case len(redFlags) > 0:
			summary = append(summary, fmt.Sprintf("- %s, including **%s**",
				numberOf(total, "finding"), numberOf(len(redFlags), "red flag")))
		case total == 0 && in.Error != "":
			summary = append(summary, "- 0 findings reported before failure")
		default:
			summary = append(summary, "- "+numberOf(total, "finding"))
		}
	}
	if len(summary) > 0 {
		blocks = append(blocks, "### Scan summary\n\n"+strings.Join(summary, "\n"))
	}

	buildMatchedModules := func() (string, bool) {
		if len(in.MatchedModules) == 0 {
			return "", false
		}
		versions := make(map[string]ModuleChange, len(in.ModuleVersions))
		hasVersion := false
		for _, m := range in.ModuleVersions {
			versions[m.Name] = m
			if m.Before != "" || m.After != "" {
				hasVersion = true
			}
		}
		if hasVersion {
			rows := make([][]string, 0, len(in.MatchedModules))
			for _, m := range in.MatchedModules {
				mv := versions[m]
				rows = append(rows, []string{m, exportVersion(SanitizeVersion(mv.Before), SanitizeVersion(mv.After))})
			}
			sec := buildTableSection("matched", "matched", "Matched modules", []string{"Module", "Version"}, rows, len(rows) > 10, []int{0})
			return sec.Markdown, true
		}
		rows := make([][]string, 0, len(in.MatchedModules))
		for _, m := range in.MatchedModules {
			rows = append(rows, []string{m})
		}
		sec := buildTableSection("matched", "matched", "Matched modules", []string{"Module"}, rows, len(rows) > 10, []int{0})
		return sec.Markdown, true
	}

	if in.DryRun {
		if md, ok := buildMatchedModules(); ok {
			blocks = append(blocks, md)
		}
	}
	if sec, ok := buildNotesSection("redFlags", "open", "Red flags", redFlags, false); ok {
		blocks = append(blocks, sec.Markdown)
	}
	if sec, ok := buildNotesSection("findings", "open", "Findings", findings, false); ok {
		blocks = append(blocks, sec.Markdown)
	}
	if !in.DryRun {
		if md, ok := buildMatchedModules(); ok {
			blocks = append(blocks, md)
		}
	}
	if len(in.Excluded) > 0 {
		rows := make([][]string, 0, len(in.Excluded))
		for _, ex := range in.Excluded {
			rows = append(rows, []string{ex.Path, ex.Reason})
		}
		sec := buildTableSection("excluded", "excluded", "Excluded files", []string{"File", "Reason"}, rows, len(rows) > 10, []int{0})
		blocks = append(blocks, sec.Markdown)
	}

	return strings.Join(blocks, "\n\n") + "\n"
}

// numberOfBytes formats n as a singular or plural input byte count.
func numberOfBytes(n int64) string {
	if n == 1 {
		return "1 input byte"
	}
	return strconv.FormatInt(n, 10) + " input bytes"
}
