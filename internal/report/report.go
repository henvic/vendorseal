// Package report builds sanitized, redacted Markdown and structured review
// summaries shared between the browser export dialog and CI scans.
package report

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Span represents a plain-text, inline-code, or bold fragment shared between
// Markdown output and safe DOM rendering.
type Span struct {
	Text   string `json:"text"`
	Code   bool   `json:"code,omitempty"`
	Strong bool   `json:"strong,omitempty"`
}

// Comparison identifies the reviewed Git revisions and optional module scope.
type Comparison struct {
	Base         string
	Target       string
	MergeBase    bool
	BaseCommit   string
	TargetCommit string
	Module       string
}

// shortCommit returns at most the first 7 runes of commit.
func shortCommit(commit string) string {
	n := 0
	for i := range commit {
		if n == 7 {
			return commit[:i]
		}
		n++
	}
	return commit
}

// Spans returns the redacted comparison summary as inline spans and Markdown.
func (c Comparison) Spans() ([]Span, string) {
	var spans []Span
	var md strings.Builder
	addText := func(text string) {
		spans = append(spans, Span{Text: text})
		md.WriteString(text)
	}
	addCode := func(value string) {
		clean := Redact(value)
		spans = append(spans, Span{Text: clean, Code: true})
		md.WriteString(Code(clean))
	}
	base := c.Base
	if base == "" {
		base = "HEAD"
	}
	from, to := shortCommit(c.BaseCommit), shortCommit(c.TargetCommit)
	if c.Target == "" {
		addText("Working tree compared with ")
		addCode(base)
		if from != "" {
			addText(" (")
			addCode(from)
			addText(")")
		}
	} else {
		sep := ".."
		if c.MergeBase {
			sep = "..."
		}
		addText("Compared ")
		addCode(base + sep + c.Target)
		if from != "" && to != "" {
			if c.MergeBase {
				addText(" (merge base ")
			} else {
				addText(" (")
			}
			addCode(from)
			addText(" → ")
			addCode(to)
			addText(")")
		}
	}
	if c.Module != "" {
		addText(" · Module ")
		addCode(c.Module)
	}
	return spans, md.String()
}

// SectionChoice describes one toggleable section option in the browser UI.
type SectionChoice struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	Count     string `json:"count"`
	Disabled  bool   `json:"disabled,omitempty"`
	Attention bool   `json:"attention,omitempty"`
}

// NoteEntry is a redacted finding/note item for both rendered DOM and Markdown.
type NoteEntry struct {
	Location string `json:"location"`
	Author   string `json:"author"`
	Text     string `json:"text"`
}

// Section holds one rendered report section along with its exact Markdown.
type Section struct {
	ID       string      `json:"id"`
	Key      string      `json:"key"`
	Title    string      `json:"title"`
	Count    int         `json:"count"`
	Collapse bool        `json:"collapse,omitempty"`
	Columns  []string    `json:"columns,omitempty"`
	CodeCols []int       `json:"codeCols,omitempty"`
	Rows     [][]string  `json:"rows,omitempty"`
	Notes    []NoteEntry `json:"notes,omitempty"`
	Markdown string      `json:"markdown"`
}

// ScanUpdate holds the scanner-dependent portion of a browser export report.
// Refreshing scans updates this slice without reloading notes or revalidating files.
type ScanUpdate struct {
	Capslock         string          `json:"capslock"`
	Govulncheck      string          `json:"govulncheck"`
	Scanning         bool            `json:"scanning,omitempty"`
	Coverage         [][]Span        `json:"coverage"`
	CoverageMarkdown string          `json:"coverageMarkdown"`
	Choices          []SectionChoice `json:"choices"`
	Sections         []Section       `json:"sections"`
}

// ReviewReport is the complete browser export payload returned by /api/summary.
type ReviewReport struct {
	Module             string          `json:"module,omitempty"`
	Comparison         []Span          `json:"comparison"`
	ComparisonMarkdown string          `json:"comparisonMarkdown"`
	Coverage           [][]Span        `json:"coverage"`
	CoverageMarkdown   string          `json:"coverageMarkdown"`
	Choices            []SectionChoice `json:"choices"`
	Sections           []Section       `json:"sections"`
	Scans              ScanUpdate      `json:"scans"`
}

// ReviewInput supplies the review state needed to build a ReviewReport.
type ReviewInput struct {
	Comparison   Comparison
	Modules      []ModuleChange
	Analyzed     int
	Notes        []ReviewNote
	SkippedNotes int
	Scans        ScanInput
}

// ModuleChange describes a reviewed dependency module's version delta and file progress.
type ModuleChange struct {
	Name     string
	Before   string
	After    string
	Changed  int
	Reviewed int
}

// ReviewNote describes a single human or AI review note included in an exported report.
type ReviewNote struct {
	Location string
	Author   string
	Text     string
	RedFlag  bool
	Resolved bool
}

// Vulnerability describes a govulncheck finding formatted for report output.
type Vulnerability struct {
	ID           string
	Level        string
	Module       string
	Version      string
	FixedVersion string
	Summary      string
}

// CapabilityGain lists newly introduced Capslock capabilities for a module.
type CapabilityGain struct {
	Module       string
	Capabilities []string
}

// ScanInput supplies Capslock and govulncheck status and findings to BuildReview.
type ScanInput struct {
	Platform    string
	Capslock    string
	Gains       []CapabilityGain
	Govulncheck string
	Findings    []Vulnerability
	Unversioned int
}

// BuildReview constructs the full redacted browser export report and its
// pre-rendered Markdown sections.
func BuildReview(in ReviewInput) ReviewReport {
	compSpans, compMD := in.Comparison.Spans()

	changed, reviewed := 0, 0
	for _, m := range in.Modules {
		changed += m.Changed
		reviewed += m.Reviewed
	}
	var redFlags, openNotes, resolvedNotes []NoteEntry
	for _, n := range in.Notes {
		entry := NoteEntry{
			Location: Redact(n.Location),
			Author:   Redact(n.Author),
			Text:     Redact(n.Text),
		}
		switch {
		case n.Resolved:
			resolvedNotes = append(resolvedNotes, entry)
		case n.RedFlag:
			redFlags = append(redFlags, entry)
		default:
			openNotes = append(openNotes, entry)
		}
	}
	openCount := len(redFlags) + len(openNotes)
	flagCount := len(redFlags)

	var covSpans [][]Span
	var covMD []string
	addCov := func(line, strong string) {
		spans := []Span{{Text: line}}
		md := "- " + Text(line)
		if strong != "" {
			spans = append(spans, Span{Text: strong, Strong: true})
			md += "**" + Text(strong) + "**"
		}
		covSpans = append(covSpans, spans)
		covMD = append(covMD, md)
	}
	if changed == 0 {
		addCov("No dependency files changed", "")
	} else {
		addCov(strconv.Itoa(reviewed)+" of "+numberOf(changed, "changed file")+" marked reviewed", "")
		addCov(strconv.Itoa(in.Analyzed)+" of "+numberOf(len(in.Modules), "changed module")+" fully analyzed by AI", "")
	}
	if flagCount > 0 {
		addCov(numberOf(openCount, "open review note")+", including ", numberOf(flagCount, "red flag"))
	} else {
		addCov(numberOf(openCount, "open review note"), "")
	}
	if in.SkippedNotes > 0 {
		addCov("Incomplete notebook · "+numberOf(in.SkippedNotes, "saved note")+" could not be read", "")
	}

	openMeta := strconv.Itoa(openCount)
	if flagCount > 0 {
		openMeta += " (" + numberOf(flagCount, "red flag") + ")"
	}
	scans := BuildScans(in.Scans)
	choices := []SectionChoice{
		{Key: "open", Label: "Open notes", Disabled: openCount == 0, Attention: flagCount > 0, Count: openMeta},
		scans.Choices[0],
		scans.Choices[1],
		{Key: "changes", Label: "Dependency changes", Disabled: len(in.Modules) == 0, Count: numberOf(len(in.Modules), "module")},
		{Key: "resolved", Label: "Resolved notes", Disabled: len(resolvedNotes) == 0, Count: strconv.Itoa(len(resolvedNotes))},
	}

	sections := []Section{}
	if s, ok := buildNotesSection("redFlags", "open", "Red flags", redFlags, false); ok {
		sections = append(sections, s)
	}
	if s, ok := buildNotesSection("openNotes", "open", "Open review notes", openNotes, false); ok {
		sections = append(sections, s)
	}
	if len(in.Modules) > 0 {
		rows := make([][]string, 0, len(in.Modules))
		for _, m := range in.Modules {
			rows = append(rows, []string{m.Name, exportVersion(m.Before, m.After), fmt.Sprintf("%d/%d", m.Reviewed, m.Changed)})
		}
		sections = append(sections, buildTableSection("changes", "changes", "Dependency changes",
			[]string{"Module", "Version", "Reviewed"}, rows, len(in.Modules) > 10, []int{0}))
	}
	if s, ok := buildNotesSection("resolved", "resolved", "Resolved notes", resolvedNotes, true); ok {
		sections = append(sections, s)
	}

	return ReviewReport{
		Module:             Redact(in.Comparison.Module),
		Comparison:         compSpans,
		ComparisonMarkdown: compMD,
		Coverage:           covSpans,
		CoverageMarkdown:   strings.Join(covMD, "\n"),
		Choices:            choices,
		Sections:           sections,
		Scans:              scans,
	}
}

// BuildScans constructs the scanner-dependent portion of a browser export report.
func BuildScans(in ScanInput) ScanUpdate {
	vulns := len(in.Findings)
	gains := len(in.Gains)
	called := 0
	for _, v := range in.Findings {
		if v.Level == "called" {
			called++
		}
	}

	stateLabel := func(state, count string) string {
		switch state {
		case "running":
			return "Scanning…"
		case "comparing":
			return "Comparing…"
		case "idle":
			return "Not run"
		case "failed":
			return "Failed"
		case "skipped":
			return "Skipped"
		case "unavailable":
			return "Unavailable"
		case "incomplete":
			return count + " · incomplete"
		default:
			return count
		}
	}

	choices := []SectionChoice{
		{
			Key:       "vulns",
			Label:     "Known vulnerabilities",
			Disabled:  vulns == 0 && !scanPending(in.Govulncheck),
			Attention: in.Govulncheck == "failed" || vulns > 0,
			Count:     stateLabel(in.Govulncheck, strconv.Itoa(vulns)),
		},
		{
			Key:       "caps",
			Label:     "Gained capabilities",
			Disabled:  gains == 0 && !scanPending(in.Capslock),
			Attention: in.Capslock == "failed",
			Count:     stateLabel(in.Capslock, numberOf(gains, "module")),
		},
	}

	covState := func(state string) (string, bool) {
		switch state {
		case "running":
			return "still running", true
		case "comparing":
			return "still comparing against the base", true
		case "idle":
			return "not run", true
		case "skipped":
			return "skipped", true
		case "unavailable":
			return "unavailable", true
		case "failed":
			return "failed", true
		default:
			return "", false
		}
	}

	findingsLabel := numberOf(vulns, "vulnerability")
	if vulns != 1 {
		findingsLabel = strconv.Itoa(vulns) + " vulnerabilities"
	}
	vulnSummary := findingsLabel
	if called > 0 {
		if vulns == 1 {
			vulnSummary = "1 vulnerability involving called symbols"
		} else {
			vulnSummary = fmt.Sprintf("%s, including %d involving called symbols", findingsLabel, called)
		}
	}
	vulnResult := "completed with no findings"
	if in.Govulncheck == "incomplete" {
		detail := findingsLabel + " reported"
		if called > 0 {
			detail = vulnSummary
		}
		vulnResult = "incomplete · " + detail + ", " + numberOf(in.Unversioned, "unversioned module")
	} else if vulns > 0 {
		vulnResult = "completed with " + vulnSummary
	}
	if label, ok := covState(in.Govulncheck); ok {
		vulnResult = label
	}

	gained := numberOf(gains, "module") + " gained capabilities"
	capResult := "completed · no gained capabilities"
	if in.Capslock == "incomplete" {
		capResult = "incomplete"
		if gains > 0 {
			capResult += " · " + gained
		}
	} else if gains > 0 {
		capResult = "completed · " + gained
	}
	if label, ok := covState(in.Capslock); ok {
		capResult = label
	}

	lines := []string{
		"govulncheck " + vulnResult,
		"Capslock " + capResult,
		"Analysis platform — " + Redact(in.Platform) + ", cgo disabled",
	}
	covSpans := make([][]Span, 0, len(lines))
	covMD := make([]string, 0, len(lines))
	for _, line := range lines {
		covSpans = append(covSpans, []Span{{Text: line}})
		covMD = append(covMD, "- "+Text(line))
	}

	sections := []Section{}
	if vulns > 0 {
		rows := make([][]string, 0, vulns)
		for _, v := range in.Findings {
			dep := v.Module
			if v.Version != "" {
				dep += "@" + v.Version
			}
			fixed := v.FixedVersion
			if fixed == "" {
				fixed = "—"
			}
			rows = append(rows, []string{v.ID, v.Level, dep, fixed, v.Summary})
		}
		sections = append(sections, buildTableSection("vulns", "vulns", "Known vulnerabilities",
			[]string{"ID", "Reachability", "Dependency", "Fixed in", "Summary"},
			rows, vulns > 3 && called == 0, []int{0, 2, 3}))
	}
	if gains > 0 {
		rows := make([][]string, 0, gains)
		for _, g := range in.Gains {
			rows = append(rows, []string{g.Module, strings.Join(g.Capabilities, ", ")})
		}
		sections = append(sections, buildTableSection("caps", "caps", "Gained capabilities",
			[]string{"Module", "Capabilities"}, rows, gains > 10, []int{0}))
	}

	return ScanUpdate{
		Capslock:         in.Capslock,
		Govulncheck:      in.Govulncheck,
		Scanning:         scanPending(in.Capslock) || scanPending(in.Govulncheck),
		Coverage:         covSpans,
		CoverageMarkdown: strings.Join(covMD, "\n"),
		Choices:          choices,
		Sections:         sections,
	}
}

// FormatNoteText combines a note comment with legacy AI evidence and check fields.
func FormatNoteText(tool, comment, evidence, check string) string {
	if tool == "" {
		return comment
	}
	explanation := joinNonEmpty(" ", comment, evidence)
	return joinNonEmpty("\n\n", explanation, check)
}

// FormatAuthor formats human or AI reviewer attribution for reports.
func FormatAuthor(providerName, model string, edited bool) string {
	if providerName == "" {
		return "Human"
	}
	editedLabel := ""
	if edited {
		editedLabel = "(edited)"
	}
	return joinNonEmpty(" ", providerName, model, editedLabel)
}

// joinNonEmpty concatenates the non-empty strings in parts separated by sep.
func joinNonEmpty(sep string, parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, sep)
}

// sectionOrder defines the canonical section ID order emitted by ReviewReport.Markdown.
var sectionOrder = [...]string{"redFlags", "vulns", "openNotes", "caps", "changes", "resolved"}

// Markdown assembles the complete Markdown document for the selected section keys.
func (r ReviewReport) Markdown(include map[string]bool) string {
	byID := make(map[string]Section, len(r.Sections)+len(r.Scans.Sections))
	for _, s := range r.Sections {
		byID[s.ID] = s
	}
	for _, s := range r.Scans.Sections {
		byID[s.ID] = s
	}
	coverage := joinNonEmpty("\n", r.CoverageMarkdown, r.Scans.CoverageMarkdown)
	blocks := []string{
		"## Dependency review",
		r.ComparisonMarkdown,
		"### Review coverage\n\n" + coverage,
	}
	for _, id := range sectionOrder {
		s, ok := byID[id]
		if ok && include[s.Key] {
			blocks = append(blocks, s.Markdown)
		}
	}
	return strings.Join(blocks, "\n\n") + "\n"
}

// scanPending reports whether a scanner state indicates analysis is still in progress.
func scanPending(state string) bool {
	return state == "running" || state == "comparing"
}

// exportVersion formats a module's before and after versions for report tables.
func exportVersion(before, after string) string {
	if before != "" && after != "" {
		if before == after {
			return before
		}
		return before + " → " + after
	}
	if before != "" {
		return before + " (removed)"
	}
	if after != "" {
		return after + " (new)"
	}
	return "—"
}

// numberOf formats n with singular or its regular -s plural form.
func numberOf(n int, singular string) string {
	if n == 1 {
		return "1 " + singular
	}
	return strconv.Itoa(n) + " " + singular + "s"
}

// formatSectionWrap wraps body in a Markdown heading or a collapsible details block.
func formatSectionWrap(title string, count int, collapse bool, body string) string {
	label := fmt.Sprintf("%s (%d)", title, count)
	if !collapse {
		return "### " + label + "\n\n" + body
	}
	return "<details>\n<summary>" + label + "</summary>\n\n" + body + "\n\n</details>"
}

// buildNotesSection formats notes into a Markdown blockquote section, returning
// false when notes is empty.
func buildNotesSection(id, key, title string, notes []NoteEntry, collapse bool) (Section, bool) {
	if len(notes) == 0 {
		return Section{}, false
	}
	parts := make([]string, 0, len(notes))
	for _, n := range notes {
		quote := "> " + strings.ReplaceAll(Text(n.Text), "\n", "\n> ")
		parts = append(parts, Code(n.Location)+" · "+Text(n.Author)+"\n\n"+quote)
	}
	return Section{
		ID:       id,
		Key:      key,
		Title:    title,
		Count:    len(notes),
		Collapse: collapse,
		Notes:    notes,
		Markdown: formatSectionWrap(title, len(notes), collapse, strings.Join(parts, "\n\n")),
	}, true
}

// buildTableSection redacts rawRows and builds a Markdown table section,
// rendering non-empty values in codeCols as inline code.
func buildTableSection(id, key, title string, columns []string, rawRows [][]string, collapse bool, codeCols []int) Section {
	var md strings.Builder
	md.WriteString("| ")
	for i, col := range columns {
		if i > 0 {
			md.WriteString(" | ")
		}
		md.WriteString(Cell(col))
	}
	md.WriteString(" |\n| ")
	for i := range columns {
		if i > 0 {
			md.WriteString(" | ")
		}
		md.WriteString("---")
	}
	md.WriteString(" |")

	rows := make([][]string, 0, len(rawRows))
	for _, raw := range rawRows {
		row := make([]string, len(raw))
		md.WriteString("\n| ")
		for i, cell := range raw {
			val := strings.ReplaceAll(Redact(cell), "\n", " ")
			row[i] = val
			if i > 0 {
				md.WriteString(" | ")
			}
			if slices.Contains(codeCols, i) && val != "" && val != "—" {
				md.WriteString(TableCode(val))
			} else {
				md.WriteString(Cell(val))
			}
		}
		md.WriteString(" |")
		rows = append(rows, row)
	}
	return Section{
		ID:       id,
		Key:      key,
		Title:    title,
		Count:    len(rows),
		Collapse: collapse,
		Columns:  columns,
		CodeCols: codeCols,
		Rows:     rows,
		Markdown: formatSectionWrap(title, len(rows), collapse, md.String()),
	}
}
