package report_test

import (
	"fmt"

	"github.com/henvic/vendorseal/internal/report"
)

func ExampleSanitizeVersion() {
	fmt.Println(report.SanitizeVersion("v1.0.0 => /Users/alice/src/dep"))
	// Output:
	// v1.0.0 (local replacement)
}

func ExampleFormatAuthor() {
	fmt.Println(report.FormatAuthor("Codex", "gpt-5", true))
	// Output:
	// Codex gpt-5 (edited)
}

func ExampleBuildReview() {
	built := report.BuildReview(report.ReviewInput{
		Comparison: report.Comparison{Base: "HEAD", BaseCommit: "1234567890abcdef"},
		Modules:    []report.ModuleChange{{Name: "example.org/dep", Before: "v1.0.0", After: "v1.1.0", Changed: 2, Reviewed: 1}},
		Analyzed:   1,
	})
	fmt.Println(built.ComparisonMarkdown)
	fmt.Println(built.CoverageMarkdown)
	// Output:
	// Working tree compared with `HEAD` (`1234567`)
	// - 1 of 2 changed files marked reviewed
	// - 1 of 1 changed module fully analyzed by AI
	// - 0 open review notes
}
