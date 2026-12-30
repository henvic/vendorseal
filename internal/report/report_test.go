package report

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	t.Parallel()
	for _, u := range []string{
		"http://localhost:9000/_open#PRIVATE",
		"http://127.0.0.1",
		"127.0.0.1:8800/_open#PRIVATE",
		"http://[::1]:8080",
		"[::1]:8080",
		"file:///tmp/private",
		"https://user:pass@example.org",
		"https://user:p'ass@example.org/secret",
	} {
		got := Redact("Check `" + u + "` and `a < b && c > d`.")
		want := "Check `[private URL]` and `a < b && c > d`."
		if got != want {
			t.Errorf("Redact(%q) = %q, want %q", u, got, want)
		}
		if Text(got) != got {
			t.Errorf("Text(%q) = %q, want unchanged", got, Text(got))
		}
	}

	got := Redact(`Keep arr[::1], foo_localhost, localhost.example.com, Binds to localhost, SSRF to 127.0.0.1, listens on [::1], https://example.org/a@b, /etc/passwd, /v2/collect, token: nil, ` +
		"`\\\\d+`" + `, "\\r\\n", ` + "`\\\\s\\\\d`" + `; hide (http://127.0.0.1:8080) (http://127.0.0.1) http://localhost. ` + "`\\\\fileserver\\share\\secret`" + ` /Users/me/private /home/alice/x ~/secret C:\Users\alice\p.go Bearer eyJhbGciOiJIUzI1NiJ9abcdef ghp_1234567890abcdef sk-1234567890abcdef key_1234567890abcdef AIzaSyA12345678901234567890123456789012.`)
	want := `Keep arr[::1], foo_localhost, localhost.example.com, Binds to localhost, SSRF to 127.0.0.1, listens on [::1], https://example.org/a@b, /etc/passwd, /v2/collect, token: nil, ` +
		"`\\\\d+`" + `, "\\r\\n", ` + "`\\\\s\\\\d`" + `; hide ([private URL]) ([private URL]) [private URL]. ` + "`[local path]`" + ` [local path] [local path] [local path] [local path] Bearer [redacted] [redacted] [redacted] [redacted] [redacted].`
	if got != want {
		t.Fatalf("Redact =\n  %q\nwant:\n  %q", got, want)
	}

	if got := Redact("a\r\nb\rc\x00\u202ed\te"); got != "a\nb\ncd\te" {
		t.Errorf("control/newline normalization = %q, want %q", got, "a\nb\ncd\te")
	}
	if got := Redact("See 'https://user:p'ass@example.org/x'"); got != "See '[private URL]'" {
		t.Errorf("quoted apostrophe password = %q", got)
	}
	for _, tc := range []struct{ in, want string }{
		{"<p>http://127.0.0.1</p>", "<p>[private URL]</p>"},
		{"http://localhost<br>", "[private URL]<br>"},
		{"<td>http://[::1]</td>", "<td>[private URL]</td>"},
		{"file:///Users/o'brien/private.key", "[private URL]"},
		{"http://127.0.0.1:8080/search?q=a'b&token=supersecret", "[private URL]"},
		{"https://user:pass@example.org/o'brien/secret", "[private URL]"},
		{"See 'https://user:pass@example.org/o'brien'", "See '[private URL]'"},
		{"Binds to localhost: see server.go", "Binds to localhost: see server.go"},
		{"SSRF to 127.0.0.1: bypasses check", "SSRF to 127.0.0.1: bypasses check"},
		{"Listens on [::1]: no auth", "Listens on [::1]: no auth"},
		{"Uses key_derivation_function and key_exchange_algorithm", "Uses key_derivation_function and key_exchange_algorithm"},
		{"https://example.org?email=user@example.com", "https://example.org?email=user@example.com"},
		{"https://example.org#v1@2", "https://example.org#v1@2"},
		{`["https://example.org","alice@example.com"]`, `["https://example.org","alice@example.com"]`},
		{"[https://example.org](mailto:dev@example.org)", "[https://example.org](mailto:dev@example.org)"},
		{"['http://127.0.0.1','https://example.org']", "['[private URL]','https://example.org']"},
		{"connect('http://127.0.0.1',timeout)", "connect('[private URL]',timeout)"},
		{"Key AIzaSyA1234567890123456789012345678901-.", "Key [redacted]."},
		{"AIzaSyA1234567890123456789012345678901-", "[redacted]"},
	} {
		if got := Redact(tc.in); got != tc.want {
			t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{"v1.2.3", "v1.2.3"},
		{"v1.2.3 => example.org/fork v1.4.0", "v1.2.3 => example.org/fork v1.4.0"},
		{"v1.2.3 => /opt/acme/confidential", "v1.2.3 (local replacement)"},
		{"v1.2.3 => ../local", "v1.2.3 (local replacement)"},
		{`v1.2.3 => ..\Client\Acme v2.4.0`, "v1.2.3 (local replacement)"},
		{"v1.2.3 => ..foo/bar v1.0.0", "v1.2.3 (local replacement)"},
	} {
		if got := SanitizeVersion(tc.in); got != tc.want {
			t.Errorf("SanitizeVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMarkdownEscaping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
	}{
		{"Check `a < b && c > d` - ok", "Check `a < b && c > d` - ok"},
		{"Unclosed `x < y", "Unclosed \\`x &lt; y"},
		{"\\`<img src=x>` and \\`unclosed <img src=x>", "\\\\`<img src=x>` and \\\\\\`unclosed &lt;img src=x&gt;"},
		{"  ```go\nfmt.Println()", "  \\`\\`\\`go\nfmt.Println()"},
		{"See [click][ref] and [shortcut]\n[ref]: https://evil.example\n[shortcut]: https://evil.example",
			"See [click]\\[ref] and [shortcut]\n\\[ref]: https://evil.example\n\\[shortcut]: https://evil.example"},
		{"[`a`]: https://evil.example", "\\[`a`]: https://evil.example"},
		{"1. First\n  12) Second\n1.2.3", "1\\. First\n  12\\) Second\n1.2.3"},
		{"Evidence\n---\nExpected result", "Evidence\n\\---\nExpected result"},
		{"  ----  \n--verbose", "  \\----  \n--verbose"},
		{"Heading\n=\n===", "Heading\n\\=\n\\==="},
		{"***\n___\n**bold**\n__bold__", "\\***\n\\___\n**bold**\n__bold__"},
		{"Ask **@dev**, _@org/team_ and [@owner].", "Ask **&#64;dev**, _&#64;org/team_ and [&#64;owner]."},
		{"`@dev` and dev@example.org", "`@dev` and dev@example.org"},
		{"# heading\n![image](https://example.org)\n</details>", "\\# heading\n\\![image]\\(https://example.org)\n&lt;/details&gt;"},
	}
	for _, tc := range cases {
		if got := Text(tc.in); got != tc.want {
			t.Errorf("Text(%q) =\n  %q\nwant:\n  %q", tc.in, got, tc.want)
		}
	}

	if got := Cell("a|b `c | d` @team <img>"); got != `a\|b `+"`c \\| d`"+` &#64;team &lt;img&gt;` {
		t.Errorf("Cell = %q", got)
	}
	if got := Code("a`b"); got != "``a`b``" {
		t.Errorf("Code = %q", got)
	}
	if got := Code("`edge`"); got != "`` `edge` ``" {
		t.Errorf("Code edge = %q", got)
	}
	if got := TableCode("a|b"); got != "`a\\|b`" {
		t.Errorf("TableCode = %q", got)
	}
	if got := TableCode(`a\|b`); got != "`a\\\\\\|b`" {
		t.Errorf("TableCode backslash-pipe = %q", got)
	}
	if got := Code("line1\nline2"); got != "`line1 line2`" {
		t.Errorf("Code newline = %q", got)
	}
}

func TestBuildReviewFoldingAndReachability(t *testing.T) {
	t.Parallel()
	for _, large := range []bool{false, true} {
		nMods := 10
		nVulns := 3
		if large {
			nMods = 11
			nVulns = 4
		}
		mods := make([]ModuleChange, nMods)
		gains := make([]CapabilityGain, nMods)
		for i := range nMods {
			name := fmt.Sprintf("example.org/m%d", i)
			mods[i] = ModuleChange{Name: name, Before: "v1", After: "v2", Changed: 1}
			gains[i] = CapabilityGain{Module: name, Capabilities: []string{"NETWORK"}}
		}
		vulns := make([]Vulnerability, nVulns)
		for i := range nVulns {
			vulns[i] = Vulnerability{Module: mods[i].Name, ID: fmt.Sprintf("GO-%d", i), Level: "imported", Summary: "Example"}
		}
		rep := BuildReview(ReviewInput{
			Comparison: Comparison{Base: "HEAD"},
			Modules:    mods,
			Scans: ScanInput{
				Platform: "linux/amd64", Capslock: "complete", Govulncheck: "complete",
				Gains: gains, Findings: vulns,
			},
		})
		md := rep.Markdown(map[string]bool{"vulns": true, "caps": true, "changes": true})
		titles := []string{
			fmt.Sprintf("Known vulnerabilities (%d)", nVulns),
			fmt.Sprintf("Gained capabilities (%d)", nMods),
			fmt.Sprintf("Dependency changes (%d)", nMods),
		}
		for _, title := range titles {
			if strings.Count(md, title) != 1 {
				t.Errorf("large=%t: title %q appeared %d times:\n%s", large, title, strings.Count(md, title), md)
			}
			want := "### " + title
			if large {
				want = "<summary>" + title + "</summary>"
			}
			if !strings.Contains(md, want) {
				t.Errorf("large=%t: missing %q in:\n%s", large, want, md)
			}
		}
		if got := len(regexp.MustCompile(`GO-\d`).FindAllString(md, -1)); got != nVulns {
			t.Errorf("large=%t: found %d GO- entries, want %d", large, got, nVulns)
		}
	}

	// 4+ vulnerabilities stay expanded whenever at least one involves called symbols,
	// and the coverage line reports called reachability even when details are unchecked.
	mixed := BuildReview(ReviewInput{
		Comparison: Comparison{Base: "HEAD"},
		Scans: ScanInput{
			Platform: "linux/amd64", Capslock: "complete", Govulncheck: "complete",
			Findings: []Vulnerability{
				{Module: "example.org/m0", ID: "GO-0", Level: "called", Summary: "Called 1"},
				{Module: "example.org/m1", ID: "GO-1", Level: "called", Summary: "Called 2"},
				{Module: "example.org/m2", ID: "GO-2", Level: "imported", Summary: "Imported"},
				{Module: "example.org/m3", ID: "GO-3", Level: "required", Summary: "Required"},
			},
		},
	})
	expanded := mixed.Markdown(map[string]bool{"vulns": true})
	if !strings.Contains(expanded, "### Known vulnerabilities (4)") || strings.Contains(expanded, "<summary>Known vulnerabilities") {
		t.Fatalf("called vulnerabilities should stay expanded:\n%s", expanded)
	}
	if !strings.Contains(expanded, "govulncheck completed with 4 vulnerabilities, including 2 involving called symbols") {
		t.Fatalf("missing called-symbol coverage line:\n%s", expanded)
	}
	coverageOnly := mixed.Markdown(map[string]bool{"vulns": false})
	if !strings.Contains(coverageOnly, "govulncheck completed with 4 vulnerabilities, including 2 involving called symbols") || strings.Contains(coverageOnly, "GO-0") {
		t.Fatalf("coverage-only output mismatch:\n%s", coverageOnly)
	}
}

func TestBuildReviewSanitizationAndEmptyDiff(t *testing.T) {
	t.Parallel()
	mods := make([]ModuleChange, 11)
	for i := range mods {
		mods[i] = ModuleChange{Name: fmt.Sprintf("example.org/m%d", i), After: "v2 => /Users/me/private", Reviewed: 1, Changed: 1}
	}
	rep := BuildReview(ReviewInput{
		Comparison:   Comparison{Base: "main", Target: "feature", MergeBase: true, BaseCommit: "1234567890", TargetCommit: "8765432100", Module: "example.org/dep"},
		Modules:      mods,
		SkippedNotes: 1,
		Notes: []ReviewNote{{
			Location: "a`b.go:old 1",
			Author:   "Human",
			Text: "@dev reads /etc/passwd and posts to /v2/collect when `a < b && c > d` - ok or token: nil\n" +
				"Unclosed `x < y\n\\`<img src=x>` and \\`unclosed <img src=x>\n" +
				"[click][ref] and [shortcut]\n[ref]: https://evil.example\n[shortcut]: https://evil.example\n" +
				"# heading\n![image](https://example.org)\nhttp://127.0.0.1:8800/_open#PRIVATE Bearer eyJhbGciOiJIUzI1NiJ9abcdef\n</details>",
		}},
		Scans: ScanInput{
			Platform: "linux/amd64", Govulncheck: "incomplete", Unversioned: 2, Capslock: "incomplete",
			Findings: []Vulnerability{{ID: "GO-TEST", Level: "called", Module: "example.org/dep", Summary: "a|b `c | d`\n@team <img>"}},
		},
	})
	md := rep.Markdown(map[string]bool{"open": true, "vulns": true, "changes": true})
	for _, forbidden := range []string{
		"eyJhbGciOiJIUzI1NiJ9abcdef", "PRIVATE", "127.0", "/Users/me", "@dev", "@team",
		"<img>", "![image](", "[click][ref]", "> [ref]:", "> [shortcut]:",
		"no gained capabilities", "no findings",
	} {
		if strings.Contains(md, forbidden) {
			t.Errorf("exported Markdown leaked %q:\n%s", forbidden, md)
		}
	}
	for _, want := range []string{
		"Compared `main...feature` (merge base `1234567` → `8765432`) · Module `example.org/dep`",
		"/etc/passwd", "/v2/collect", "`a < b && c > d` - ok", "Unclosed \\`x &lt; y",
		"> \\\\`<img src=x>` and \\\\\\`unclosed &lt;img src=x&gt;",
		"[click]\\[ref]", "> \\[ref]: https://evil.example", "> \\[shortcut]: https://evil.example",
		"token: nil", "a\\|b `c \\| d` &#64;team &lt;img&gt;",
		"| `GO-TEST` | called | `example.org/dep` |",
		"Incomplete notebook · 1 saved note could not be read",
		"govulncheck incomplete · 1 vulnerability involving called symbols, 2 unversioned modules",
		"Capslock incomplete",
		"``a`b.go:old 1`` · Human",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("exported Markdown missing %q:\n%s", want, md)
		}
	}
	if strings.Count(md, "</details>") != 1 {
		t.Errorf("expected exactly 1 </details>, got %d:\n%s", strings.Count(md, "</details>"), md)
	}

	empty := BuildReview(ReviewInput{
		Comparison: Comparison{Base: "HEAD"},
		Scans:      ScanInput{Platform: "linux/amd64", Govulncheck: "complete", Capslock: "complete"},
	})
	emptyMD := empty.Markdown(map[string]bool{"open": true, "vulns": true, "caps": true, "changes": true})
	if !strings.Contains(emptyMD, "No dependency files changed") || strings.Contains(emptyMD, "0 of 0") {
		t.Errorf("unexpected empty diff Markdown:\n%s", emptyMD)
	}

	for _, state := range []string{"skipped", "unavailable", "idle", "failed"} {
		upd := BuildScans(ScanInput{Platform: "linux/amd64", Govulncheck: state, Capslock: state})
		for _, c := range upd.Choices {
			if !c.Disabled {
				t.Errorf("state %q choice %q should be disabled", state, c.Key)
			}
		}
	}
	pending := BuildScans(ScanInput{Platform: "darwin/arm64", Govulncheck: "running", Capslock: "comparing"})
	if !pending.Scanning {
		t.Error("expected pending.Scanning = true")
	}
	if !strings.Contains(pending.CoverageMarkdown, "Analysis platform — darwin/arm64, cgo disabled") {
		t.Errorf("missing platform coverage detail:\n%s", pending.CoverageMarkdown)
	}
	for _, c := range pending.Choices {
		if c.Disabled {
			t.Errorf("pending choice %q should remain selectable", c.Key)
		}
	}
}

func TestFormatScanMarkdown(t *testing.T) {
	t.Parallel()
	// Completed scan with red flag, ordinary finding, and excluded file.
	md := FormatScanMarkdown(ScanMarkdownInput{
		Provider:       "Codex",
		Model:          "gpt-6.3-astra",
		Comparison:     &Comparison{Base: "origin/main", Target: "HEAD", MergeBase: true, BaseCommit: "a82dc71abcdef", TargetCommit: "f4b912e123456"},
		ChangedModules: 3,
		MatchedModules: []string{"example.org/auth", "example.org/transport"},
		Changed:        12,
		Reviewed:       10,
		Excluded:       []ExcludedFile{{Path: "vendor/example.org/auth/blob.bin", Reason: "binary file"}},
		Findings: []ScanFinding{
			{Location: "vendor/example.org/transport/client.go:86 (new)", Author: "Codex gpt-6.3-astra", Text: "Timeout removed when `a < b` @dev"},
			{Location: "vendor/example.org/auth/token.go:42-48 (new)", Author: "Codex gpt-6.3-astra", Text: "Accepts expired token\n---\n</details>", RedFlag: true},
		},
	})
	for _, want := range []string{
		"## Dependency scan",
		"Compared `origin/main...HEAD` (merge base `a82dc71` → `f4b912e`)",
		"- Provider: Codex (`gpt-6.3-astra`)",
		"- 2 of 3 changed modules matched",
		"- 10 of 12 changed files reviewed (1 excluded)",
		"- 2 findings, including **1 red flag**",
		"### Red flags (1)",
		"### Findings (1)",
		"### Excluded files (1)",
		"`vendor/example.org/auth/token.go:42-48 (new)` · Codex gpt-6.3-astra",
		"> \\---",
		"> &lt;/details&gt;",
		"Timeout removed when `a < b` &#64;dev",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("scan Markdown missing %q:\n%s", want, md)
		}
	}
	if strings.Index(md, "### Red flags (1)") > strings.Index(md, "### Findings (1)") {
		t.Errorf("Red flags should precede Findings:\n%s", md)
	}

	// Failed partial scan warns clearly and never implies zero findings.
	failed := FormatScanMarkdown(ScanMarkdownInput{
		Provider:       "Claude Code",
		Model:          "default",
		Comparison:     &Comparison{Base: "HEAD"},
		ChangedModules: 1,
		MatchedModules: []string{"example.org/dep"},
		Changed:        2,
		Reviewed:       1,
		Error:          "claude review of example.org/dep (batch 2): /Users/alice/secret failed <tag>",
	})
	if !strings.Contains(failed, "> **Scan failed:** claude review of example.org/dep (batch 2): [local path] failed &lt;tag&gt;") ||
		!strings.Contains(failed, "- 0 findings reported before failure") {
		t.Errorf("unexpected failed scan Markdown:\n%s", failed)
	}

	// Dry run folds > 10 matched modules and > 10 excluded files.
	mods := make([]string, 11)
	excluded := make([]ExcludedFile, 11)
	for i := range 11 {
		mods[i] = fmt.Sprintf("example.org/m%d", i)
		excluded[i] = ExcludedFile{Path: fmt.Sprintf("vendor/example.org/m%d/a.bin", i), Reason: "binary"}
	}
	dry := FormatScanMarkdown(ScanMarkdownInput{
		Provider: "Codex", Model: "gpt-6.3-astra", DryRun: true,
		Comparison:     &Comparison{Base: "main", BaseCommit: "1234567890"},
		ChangedModules: 11, MatchedModules: mods, Changed: 20, Eligible: 9, Batches: 2, InputBytes: 4096, Excluded: excluded,
	})
	for _, want := range []string{
		"## Dependency scan (dry run)",
		"Working tree compared with `main` (`1234567`)",
		"- 11 changed modules",
		"- 20 changed files · 9 eligible · 11 excluded",
		"- 2 planned requests · 4096 input bytes",
		"<summary>Matched modules (11)</summary>",
		"<summary>Excluded files (11)</summary>",
	} {
		if !strings.Contains(dry, want) {
			t.Errorf("dry-run Markdown missing %q:\n%s", want, dry)
		}
	}

	// Empty and filtered-out scans.
	empty := FormatScanMarkdown(ScanMarkdownInput{Provider: "Codex", Model: "m", Comparison: &Comparison{Base: "HEAD"}})
	if !strings.Contains(empty, "- No dependency modules changed") {
		t.Errorf("empty scan Markdown:\n%s", empty)
	}
	filtered := FormatScanMarkdown(ScanMarkdownInput{Provider: "Codex", Model: "m", ChangedModules: 2})
	if !strings.Contains(filtered, "- 2 changed modules · none matched the module filters") {
		t.Errorf("filtered scan Markdown:\n%s", filtered)
	}
}
