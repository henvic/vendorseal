package webui

import (
	"crypto/rand"
	"strings"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

// launchIssue describes a startup preparation failure and retry token shown on
// the browser loading page.
type launchIssue struct {
	Title   string `json:"title"`
	Hint    string `json:"hint,omitempty"`
	Command string `json:"command,omitempty"`
	Details string `json:"details"`
	Retry   string `json:"retry"`
}

// describeFailure classifies a comparison preparation error into a browser-facing
// launchProgress with actionable guidance. It only suggests changing files for a
// live working module; a historical snapshot is rebuilt from its Git revision,
// regardless of local edits.
func describeFailure(stage review.Stage, comp review.Comparison, err error) *launchProgress {
	details := display.Diagnostic(err.Error())
	issue := &launchIssue{Details: details, Retry: rand.Text()}
	live := stage == review.PreparingWorking && comp.Target == ""
	switch {
	case strings.Contains(details, "checksum mismatch"):
		issue.Title = "Dependency checksum mismatch"
		issue.Hint = "Investigate the mismatch before retrying."
	case strings.Contains(details, "missing go.sum entry"), strings.Contains(details, "updates to go.mod needed"):
		issue.Title = "Missing checksums in go.sum"
		if strings.Contains(details, "updates to go.mod needed") {
			issue.Title = "Go needs to update go.mod"
		}
		switch {
		case !live:
			issue.Hint = "Check the module files in the compared revision. Local edits won’t affect this snapshot."
		case strings.Contains(details, "go mod vendor:"):
			issue.Hint = "Run this in the module directory, then review the changes."
			issue.Command = "go mod tidy"
		case strings.Contains(details, "go work vendor:"):
			issue.Hint = "Check the module files and checksums for the affected workspace member."
		}
	case strings.Contains(details, "errors parsing go.mod"):
		issue.Title = "Go could not parse go.mod"
	case strings.Contains(details, "errors parsing go.work"):
		issue.Title = "Go could not parse go.work"
	case strings.Contains(details, "unknown revision"):
		issue.Title = "Unknown dependency revision"
		issue.Hint = "Check the module path and version in the dependency list."
	case strings.Contains(details, "requires go >="):
		issue.Title = "A newer Go toolchain is required"
	case strings.Contains(details, "dial tcp"), strings.Contains(details, "no such host"),
		strings.Contains(details, "terminal prompts disabled"), strings.Contains(details, "module lookup disabled"):
		issue.Title = "Go could not download dependencies"
		issue.Hint = "Check your network connection, Go proxy settings and access to private modules."
	default:
		issue.Title = "Could not prepare the comparison"
	}
	switch {
	case stage == review.PreparingBase && comp.MergeBase:
		issue.Title += " · Merge base of " + display.Text(comp.Range)
	case stage == review.PreparingBase:
		issue.Title += " · Base " + display.Text(comp.Base)
	case stage == review.PreparingWorking && comp.Target != "":
		issue.Title += " · Target " + display.Text(comp.Target)
	}
	return &launchProgress{stage: stage, issue: issue, retry: make(chan struct{})}
}

// message formats the launch issue as a multi-line terminal diagnostic with
// recovery instructions.
func (i *launchIssue) message() string {
	lines := []string{"vendorseal: " + i.Title}
	if i.Hint != "" {
		lines = append(lines, i.Hint)
	}
	if i.Command != "" {
		lines = append(lines, "  "+i.Command)
	} else {
		lines = append(lines, "  "+strings.ReplaceAll(i.Details, "\n", "\n  "))
	}
	return strings.Join(lines, "\n") + "\nFix the issue, then retry in your browser."
}
