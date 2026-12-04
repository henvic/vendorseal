package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestScanFlags(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--model", "model"}, {"--provider", "claude"},
		{"--provider", "missing", "--model", "model"},
		{"--provider", "claude", "--model", "-invalid"},
		{"--provider", "claude", "--model", "model", "--format", "xml"},
		{"--provider", "claude", "--model", "model", "--include-module", "["},
		{"--provider", "claude", "--model", "model", "--exclude-module", "("},
	} {
		err := run(append([]string{"scan"}, args...), false, io.Discard, io.Discard)
		if _, ok := errors.AsType[usageError](err); !ok {
			t.Errorf("scan %q: got %v, want usage error", args, err)
		}
	}
}

func TestScanCommentParagraphs(t *testing.T) {
	report := scanReport{Findings: []scanFinding{{
		Path: "dep/file.go", Side: "new", Start: 2, End: 2,
		Comment: "A negative capacity now panics.\n\nValidate the setting.\u202e",
	}}}
	var out bytes.Buffer
	if err := report.write(&out, "text"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "A negative capacity now panics.\n\n  Validate the setting.⟦U+202E⟧\n") {
		t.Errorf("unexpected comment formatting: %q", out.String())
	}
}

func TestScanCI(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.0.0\na.example/lib\n# b.example/lib v1.0.0\nb.example/lib\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/stable.go", "package stable\n")
	base := testrepo.Tree(t, dir)
	var out bytes.Buffer
	scan := func(flags ...string) (scanReport, error) {
		t.Helper()
		out.Reset()
		args := []string{"scan", "--base", base, "--provider", "claude", "--model", "default", "--format", "json"}
		err := run(append(append(args, flags...), dir), false, &out, io.Discard)
		var report scanReport
		if decodeErr := json.Unmarshal(out.Bytes(), &report); decodeErr != nil {
			t.Fatalf("scan %q: %v, invalid report %q: %v", flags, err, &out, decodeErr)
		}
		return report, err
	}
	empty, err := scan("--fail-on-red-flags")
	if err != nil || empty.Changed != 0 || empty.Batches != 0 || empty.CostEstimate != nil || empty.Findings == nil || empty.Excluded == nil {
		t.Fatalf("empty comparison: %+v, %v", empty, err)
	}
	first := "vendor/a.example/lib/first.go"
	testrepo.Write(t, dir, first, "package first\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/large.txt", strings.Repeat("x\n", 70000))
	testrepo.Write(t, dir, "vendor/b.example/lib/last.go", "package last\n")
	testrepo.Write(t, dir, "app.go", "package ignored\n")

	plan, err := scan("--dry-run", "--fail-on-red-flags")
	if err != nil || !plan.DryRun || plan.Changed != 3 || plan.Eligible != 2 || plan.Reviewed != 0 ||
		plan.CostEstimate == nil || plan.CostEstimate.Total != nil || plan.CostEstimate.InputTokens <= plan.InputBytes/4 || plan.CostEstimate.OutputLow != 1000 ||
		plan.Batches != 2 || plan.InputBytes <= 0 || len(plan.Excluded) != 1 || !strings.Contains(plan.Excluded[0].Reason, "128 KiB") {
		t.Fatalf("dry run: %+v, %v", plan, err)
	}
	for _, tc := range []struct {
		flags   []string
		modules []string
		files   int
	}{
		{[]string{"--include-module", "^b", "--include-module", "^a"}, []string{"a.example/lib", "b.example/lib"}, 3},
		{[]string{"--include-module", "example", "--exclude-module", "^a"}, []string{"b.example/lib"}, 1},
		{[]string{"--exclude-module", "^a", "--exclude-module", "^b"}, []string{}, 0},
		{[]string{"--module", "a.example/lib", "--include-module", "^b"}, []string{}, 0},
		{[]string{"--include-module", "EXAMPLE"}, []string{}, 0},
	} {
		filtered, err := scan(append(tc.flags, "--dry-run")...)
		if err != nil || filtered.ChangedModules != 2 || !slices.Equal(filtered.MatchedModules, tc.modules) ||
			filtered.Changed != tc.files || filtered.Batches != len(tc.modules) {
			t.Errorf("scan %q: %+v, %v", tc.flags, filtered, err)
		}
		var text bytes.Buffer
		if err := filtered.write(&text, "text"); err != nil {
			t.Fatal(err)
		}
		if len(tc.modules) == 0 && !strings.Contains(text.String(), "None matched the module filters") {
			t.Errorf("missing reason for empty selection: %s", &text)
		}
		for _, name := range tc.modules {
			if !strings.Contains(text.String(), "  "+name+"\n") {
				t.Errorf("missing matched module %q: %s", name, &text)
			}
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("the live provider fixture is a POSIX script")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_API_KEY", "fixture-key")
	cli := filepath.Join(bin, "claude")
	const fixture = `#!/bin/sh
set -eu
test "$ANTHROPIC_API_KEY" = fixture-key
while [ "$1" != "--model" ]; do shift; done
test "$2" = default
prompt=$(cat)
case "$prompt" in
  *a.example/lib/first.go*)
    printf '%s\n' '{"type":"result","subtype":"success","result":"{\"findings\":[{\"file\":0,\"side\":\"new\",\"start\":1,\"end\":1,\"comment\":\"Fixture finding\",\"redFlag\":true,\"evidence\":\"Fixture evidence\"}]}"}' ;;
  *) exit 1 ;;
esac
`
	testrepo.Write(t, bin, "claude", fixture)
	if err := os.Chmod(cli, 0700); err != nil {
		t.Fatal(err)
	}
	for _, gated := range []bool{false, true} {
		flags := []string{"--module", "a.example/lib"}
		if gated {
			flags = []string{"--include-module", "example", "--exclude-module", "^b", "--fail-on-red-flags"}
		}
		report, err := scan(flags...)
		if (gated && err != errScanRedFlags) || (!gated && err != nil) || report.Error != "" ||
			report.RedFlags != 1 || report.Reviewed != 1 || report.Changed != 2 || len(report.Excluded) != 1 || len(report.Findings) != 1 {
			t.Fatalf("gated=%t: %+v, %v", gated, report, err)
		}
		if f := report.Findings[0]; f.Path != first || f.Start != 1 || f.End != 1 || f.Side != "new" || f.Model != "default" || f.Comment != "Fixture finding" || !f.RedFlag || f.Evidence != "Fixture evidence" {
			t.Errorf("finding: %+v", f)
		}
	}
	failed, err := scan("--fail-on-red-flags")
	if err == nil || err == errScanRedFlags || !strings.Contains(failed.Error, "b.example/lib") || failed.Reviewed != 1 || len(failed.Findings) != 1 {
		t.Fatalf("partial scan: %+v, %v", failed, err)
	}
	out.Reset()
	if err := failed.write(&out, "text"); err != nil || !strings.Contains(out.String(), "[Red flag] "+first) || !strings.Contains(out.String(), "Evidence: Fixture evidence") {
		t.Fatalf("text report: %v, %s", err, out.String())
	}
	ordinary := strings.Replace(fixture, `\"redFlag\":true`, `\"redFlag\":false`, 1)
	if err := os.WriteFile(cli, []byte(ordinary), 0700); err != nil {
		t.Fatal(err)
	}
	report, err := scan("--module", "a.example/lib", "--fail-on-red-flags")
	if err != nil || report.RedFlags != 0 || len(report.Findings) != 1 || report.Findings[0].RedFlag {
		t.Fatalf("ordinary finding failed CI: %+v, %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".vendorseal")); !os.IsNotExist(err) {
		t.Fatalf("scan created local review state: %v", err)
	}
}
