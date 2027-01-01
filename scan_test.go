package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestScanFlags(t *testing.T) {
	t.Parallel()
	var help bytes.Buffer
	if err := run([]string{"scan", "--help"}, io.Discard, &help); err != nil ||
		!strings.Contains(help.String(), "jsonl") || !strings.Contains(help.String(), "--debug") {
		t.Fatalf("scan help: %v, %s", err, help.String())
	}
	for _, args := range [][]string{
		{}, {"--model", "model"}, {"--provider", "claude"},
		{"--provider", "missing", "--model", "model"},
		{"--provider", "claude", "--model", "-invalid"},
		{"--provider", "claude", "--model", "model", "--format", "xml"},
		{"--provider", "claude", "--model", "model", "--include-module", "["},
		{"--provider", "claude", "--model", "model", "--exclude-module", "("},
		{"--provider", "claude", "--model", "model", "--base", "main", "--range", "main..feature"},
		{"--provider", "claude", "--model", "model", "--range", ""},
		{"--provider", "claude", "--model", "model", "--range", "main.."},
		{"--provider", "claude", "--model", "model", "--range", "...HEAD"},
	} {
		err := run(append([]string{"scan"}, args...), io.Discard, io.Discard)
		if _, ok := errors.AsType[usageError](err); !ok {
			t.Errorf("scan %q: got %v, want usage error", args, err)
		}
	}
}

// Two modules force two requests, even for providers that batch multiple files.
func scanFixture(t *testing.T) (dir, base string) {
	t.Helper()
	dir = testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.0.0\na.example/lib\n# b.example/lib v1.0.0\nb.example/lib\n")
	base = testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "vendor/a.example/lib/a.go", "package a\n")
	testrepo.Write(t, dir, "vendor/b.example/lib/b.go", "package b\n")
	return dir, base
}

const firstReview = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[{\"file\":\"a.example/lib/a.go\",\"side\":\"new\",\"start\":1,\"end\":1,\"comment\":\"First finding.\\nSecond line.\",\"redFlag\":true}]}"}}]}`

type scanWriter func([]byte) (int, error)

func (w scanWriter) Write(p []byte) (int, error) { return w(p) }

func TestScanStreaming(t *testing.T) {
	t.Parallel()
	dir, base := scanFixture(t)
	for _, format := range []string{"text", "jsonl"} {
		t.Run(format, func(t *testing.T) {
			var calls atomic.Int32
			var emitted atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					io.WriteString(w, firstReview)
					return
				}
				if !emitted.Load() {
					t.Error("second review started before the first finding reached stdout")
				}
				io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}]}`)
			}))
			defer server.Close()
			env := processEnv{review: testReviewEnv(), ai: ai.Env{LocalURL: server.URL}}
			args := []string{"scan", "--base", base, "--provider", "local", "--model", "test", "--fail-on-red-flags", "--format", format}
			var out, diag bytes.Buffer
			sink := scanWriter(func(p []byte) (int, error) {
				if bytes.Contains(p, []byte("First finding.")) {
					emitted.Store(true)
				}
				return out.Write(p)
			})
			if err := runWithEnv(append(args, dir), env, sink, &diag); err != errScanRedFlags || calls.Load() != 2 {
				t.Fatalf("scan: %v, calls=%d, stdout=%s, stderr=%s", err, calls.Load(), &out, &diag)
			}
			if diag.Len() != 0 {
				t.Errorf("unexpected progress: %q", diag.String())
			}
			if format == "text" {
				if !strings.HasPrefix(out.String(), "Comparison: ") ||
					!strings.HasSuffix(out.String(), "\nvendor/a.example/lib/a.go:1: [Red flag] First finding.\n  Second line.\nFiles: 2 changed, 2 reviewed, 0 excluded\nFindings: 1 · Red flags: 1\n") ||
					strings.Count(out.String(), "First finding.") != 1 {
					t.Fatalf("text report: %s", &out)
				}
			} else {
				lines := strings.Split(out.String(), "\n")
				if len(lines) != 3 || lines[2] != "" {
					t.Fatalf("expected two JSON lines: %q", out.String())
				}
				var f struct {
					Type string
					scanFinding
				}
				if err := json.Unmarshal([]byte(lines[0]), &f); err != nil || f.Type != "finding" ||
					f.Path != "vendor/a.example/lib/a.go" || f.Side != "new" || f.Start != 1 || !f.RedFlag ||
					f.Comment != "First finding.\nSecond line." || f.Model != "test" {
					t.Fatalf("finding: %v, %s", err, lines[0])
				}
				var summary struct {
					Type string
					scanSummary
					FindingCount int
					Findings     json.RawMessage
				}
				if err := json.Unmarshal([]byte(lines[1]), &summary); err != nil || summary.Type != "summary" ||
					summary.FindingCount != 1 || summary.RedFlags != 1 || summary.Reviewed != 2 ||
					summary.Error != "" || summary.Findings != nil || summary.Comparison == nil {
					t.Fatalf("summary: %v, %s", err, lines[1])
				}
			}

			// --debug only affects stderr.
			calls.Store(0)
			emitted.Store(false)
			want := out.String()
			out.Reset()
			diag.Reset()
			if err := runWithEnv(append(args, "--debug", dir), env, sink, &diag); err != errScanRedFlags ||
				out.String() != want || strings.Count(diag.String(), "reviewing scan batch") != 2 ||
				!strings.Contains(diag.String(), "module=b.example/lib batch=2 files=1") {
				t.Fatalf("debug scan: %v, stdout=%s, stderr=%s", err, &out, &diag)
			}

			// Don't start more reviews once the consumer has gone away.
			calls.Store(0)
			closed := scanWriter(func(p []byte) (int, error) {
				if bytes.Contains(p, []byte("First finding.")) {
					return 0, io.ErrClosedPipe
				}
				return len(p), nil
			})
			if err := runWithEnv(append(args, dir), env, closed, io.Discard); !errors.Is(err, io.ErrClosedPipe) || calls.Load() != 1 {
				t.Fatalf("closed output: %v, calls=%d", err, calls.Load())
			}
		})
	}
}

func TestScanJSONLSummary(t *testing.T) {
	t.Parallel()
	dir, base := scanFixture(t)
	testrepo.Write(t, dir, "vendor/a.example/lib/large.txt", strings.Repeat("x\n", 70000))
	// No credentials. The live scan must still emit a valid summary on failure.
	env := processEnv{review: testReviewEnv()}
	for _, tc := range []struct {
		flag           string
		dryRun, failed bool
	}{
		{flag: "--dry-run", dryRun: true},
		{flag: "--exclude-module=.*"},
		{flag: "--fail-on-red-flags", failed: true},
	} {
		var out bytes.Buffer
		args := []string{"scan", "--base", base, "--provider", "codex", "--model", "test", "--format", "jsonl", tc.flag, dir}
		err := runWithEnv(args, env, &out, io.Discard)
		var summary struct {
			Type         string
			FindingCount *int
			scanSummary
		}
		if (err != nil) != tc.failed || bytes.Count(out.Bytes(), []byte("\n")) != 1 || json.Unmarshal(out.Bytes(), &summary) != nil ||
			summary.Type != "summary" || summary.DryRun != tc.dryRun || (summary.Error != "") != tc.failed ||
			summary.FindingCount == nil || *summary.FindingCount != 0 || summary.Reviewed != 0 {
			t.Errorf("%s: %v, summary=%s", tc.flag, err, &out)
		}
		if tc.dryRun && (summary.Batches != 2 || summary.Eligible != 2 || len(summary.Excluded) != 1) {
			t.Errorf("dry run lost plan or exclusions: %s", &out)
		}
	}
}

func TestScanTextFailure(t *testing.T) {
	t.Parallel()
	dir, base := scanFixture(t)
	var out bytes.Buffer
	err := runWithEnv([]string{"scan", "--base", base, "--provider", "codex", "--model", "test", dir},
		processEnv{review: testReviewEnv()}, &out, io.Discard)
	if err == nil || !strings.Contains(out.String(), "Scan failed: ") ||
		!strings.Contains(out.String(), "Files: 2 changed, 0 reviewed") {
		t.Fatalf("failed text scan: %v, %s", err, &out)
	}
}

func TestScanCommentParagraphs(t *testing.T) {
	t.Parallel()
	finding := scanFinding{
		Path: "dep/file.go", Side: "new", Start: 2, End: 2,
		Comment: "A negative capacity now panics.\n\nValidate the setting.\u202e",
	}
	var out bytes.Buffer
	finding.writeText(&out)
	if out.String() != "dep/file.go:2: A negative capacity now panics.\n\n  Validate the setting.⟦U+202E⟧\n" {
		t.Errorf("unexpected comment formatting: %q", out.String())
	}
}

func TestScanLocal(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected local request %s %s, headers %v", r.Method, r.URL, r.Header)
		}
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[{\"file\":\"example.org/dep/a.go\",\"side\":\"new\",\"start\":1,\"end\":1,\"comment\":\"Fixture.\",\"redFlag\":false}]}"}}]}`)
	}))
	defer server.Close()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "vendor/example.org/dep/a.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/b.go", "package dep\n")
	env := processEnv{review: testReviewEnv(), ai: ai.Env{LocalURL: server.URL, OpenAIAPIKey: "cloud-key"}}
	args := []string{"scan", "--base", base, "--provider", "local", "--model", "llama3.2:latest", "--format", "json"}
	for _, provider := range []string{"local", "ollama", "lmstudio"} {
		var plan bytes.Buffer
		dry := []string{"scan", "--base", base, "--provider", provider, "--model", "llama3.2:latest", "--format", "json", "--dry-run", dir}
		if err := runWithEnv(dry, env, &plan, io.Discard); err != nil || calls.Load() != 0 {
			t.Fatalf("%s dry run: %v, %d calls", provider, err, calls.Load())
		}
		var report scanReport
		if err := json.Unmarshal(plan.Bytes(), &report); err != nil || report.Provider != provider || !report.DryRun || report.Eligible != 2 {
			t.Fatalf("%s dry run report: %+v, %v", provider, report, err)
		}
	}
	var out, diag bytes.Buffer
	if err := runWithEnv(append(args, dir), env, &out, &diag); err != nil {
		t.Fatal(err)
	}
	if diag.Len() != 0 {
		t.Errorf("unexpected JSON scan progress: %q", diag.String())
	}
	var report scanReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || report.Provider != "local" || report.Model != "llama3.2:latest" || report.Reviewed != 2 ||
		len(report.Findings) != 1 || report.Findings[0].Model != report.Model || report.Findings[0].Path != "vendor/example.org/dep/a.go" {
		t.Errorf("local scan: %+v, %d calls", report, calls.Load())
	}
}

func TestScanLocalExcerpts(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var mode atomic.Int32 // 0=normal, 1=fail-first, 2=retry-on-large
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if mode.Load() == 1 {
			http.Error(w, `{"error":"server failure"}`, http.StatusInternalServerError)
			return
		}
		var req struct {
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("invalid excerpt request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if mode.Load() == 2 && len(req.Messages[1].Content) > 2500 {
			http.Error(w, `{"error":{"code":"context_length_exceeded"}}`, http.StatusBadRequest)
			return
		}
		var prompt struct {
			Lines [][2]string
		}
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &prompt); err != nil {
			t.Errorf("invalid excerpt prompt: %v", err)
			http.Error(w, "invalid prompt", http.StatusBadRequest)
			return
		}
		type item struct {
			Anchor  string `json:"anchor"`
			Comment string `json:"comment"`
			RedFlag bool   `json:"redFlag"`
		}
		var findings []item
		for _, line := range prompt.Lines {
			if line[0] != "" && len(findings) < 16 {
				findings = append(findings, item{Anchor: line[0], Comment: "Red flag.", RedFlag: true})
			}
		}
		content, _ := json.Marshal(struct {
			Findings []item `json:"findings"`
		}{Findings: findings})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": fmt.Sprintf("model-%d", n),
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": string(content)},
			}},
		})
	}))
	defer server.Close()

	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	base := testrepo.Tree(t, dir)
	var src strings.Builder
	src.WriteString("package dep\n")
	for i := 2; i <= 1045; i++ {
		src.WriteString("// x\n")
	}
	testrepo.Write(t, dir, "vendor/example.org/dep/big.go", src.String())
	env := processEnv{review: testReviewEnv(), ai: ai.Env{LocalURL: server.URL}}

	// Dry runs report all 5 planned excerpt requests across JSON, text, and Markdown.
	for _, provider := range []string{"ollama", "local"} {
		var dryJSON, dryText, dryMD bytes.Buffer
		for _, tc := range []struct {
			format string
			buf    *bytes.Buffer
		}{{"json", &dryJSON}, {"text", &dryText}, {"markdown", &dryMD}} {
			args := []string{"scan", "--base", base, "--provider", provider, "--model", "test", "--format", tc.format, "--dry-run", dir}
			if err := runWithEnv(args, env, tc.buf, io.Discard); err != nil {
				t.Fatalf("%s dry-run %s: %v", provider, tc.format, err)
			}
		}
		var plan scanReport
		if err := json.Unmarshal(dryJSON.Bytes(), &plan); err != nil || plan.Batches != 5 {
			t.Fatalf("%s dry-run JSON: %+v, %v", provider, plan, err)
		}
		if !strings.Contains(dryText.String(), "Planned requests: 5\n") {
			t.Errorf("%s dry-run text missing 5 planned requests: %q", provider, dryText.String())
		}
		if !strings.Contains(dryMD.String(), "5 planned requests") {
			t.Errorf("%s dry-run markdown missing 5 planned requests: %q", provider, dryMD.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("dry run made %d calls", calls.Load())
	}

	// Live scan retains all 80 red flags across 5 excerpts and keeps each excerpt's model ID.
	var out bytes.Buffer
	err := runWithEnv([]string{"scan", "--base", base, "--provider", "local", "--model", "test", "--format", "json", dir}, env, &out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var report scanReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 5 || report.Batches != 5 || len(report.Findings) != 80 || report.RedFlags != 80 {
		t.Fatalf("excerpt scan: calls=%d batches=%d findings=%d redFlags=%d", calls.Load(), report.Batches, len(report.Findings), report.RedFlags)
	}
	for i := range 5 {
		want := fmt.Sprintf("model-%d", i+1)
		if got := report.Findings[i*16].Model; got != want {
			t.Errorf("excerpt %d finding model = %q, want %q", i+1, got, want)
		}
	}

	// Failed first request reports 1 actual request rather than 5 planned requests.
	calls.Store(0)
	mode.Store(1)
	out.Reset()
	if err := runWithEnv([]string{"scan", "--base", base, "--provider", "local", "--model", "test", "--format", "json", dir}, env, &out, io.Discard); err == nil {
		t.Fatal("expected failure on HTTP 500")
	}
	var failed scanReport
	if err := json.Unmarshal(out.Bytes(), &failed); err != nil || failed.Batches != 1 || calls.Load() != 1 {
		t.Errorf("failed live scan: calls=%d batches=%d err=%v", calls.Load(), failed.Batches, err)
	}

	// Context-overflow retries report the actual executed request count.
	calls.Store(0)
	mode.Store(2)
	out.Reset()
	if err := runWithEnv([]string{"scan", "--base", base, "--provider", "local", "--model", "test", "--format", "json", dir}, env, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var retried scanReport
	if err := json.Unmarshal(out.Bytes(), &retried); err != nil || retried.Batches != int(calls.Load()) || retried.Batches <= 5 {
		t.Errorf("retried live scan: calls=%d batches=%d err=%v", calls.Load(), retried.Batches, err)
	}

	// Preflight failures (missing credentials or invalid local URL) must report 0 requests and 0 input bytes.
	for _, tc := range []struct {
		name string
		env  processEnv
		args []string
	}{
		{
			name: "missing codex credentials",
			env:  processEnv{review: testReviewEnv()},
			args: []string{"scan", "--base", base, "--provider", "codex", "--model", "gpt-5.4", "--format", "json", dir},
		},
		{
			name: "invalid local URL",
			env:  processEnv{review: testReviewEnv(), ai: ai.Env{LocalURL: "https://example.org"}},
			args: []string{"scan", "--base", base, "--provider", "local", "--model", "test", "--format", "json", dir},
		},
	} {
		out.Reset()
		if err := runWithEnv(tc.args, tc.env, &out, io.Discard); err == nil {
			t.Errorf("%s: expected preflight failure", tc.name)
			continue
		}
		var preflight scanReport
		if err := json.Unmarshal(out.Bytes(), &preflight); err != nil || preflight.Batches != 0 || preflight.InputBytes != 0 {
			t.Errorf("%s: batches=%d inputBytes=%d err=%v", tc.name, preflight.Batches, preflight.InputBytes, err)
		}
	}
}

func TestScanCI(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.0.0\na.example/lib\n# b.example/lib v1.0.0\nb.example/lib\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/stable.go", "package stable\n")
	base := testrepo.Tree(t, dir)
	configDir := t.TempDir()
	env := processEnv{
		review: testReviewEnv(),
		ai: ai.Env{
			Path:      os.Getenv("PATH"),
			HomeDir:   t.TempDir(),
			ConfigDir: configDir,
			TempDir:   t.TempDir(),
		},
		configDir: configDir,
		cacheDir:  t.TempDir(),
	}
	var out, errOut bytes.Buffer
	scan := func(flags ...string) (scanReport, error) {
		t.Helper()
		out.Reset()
		errOut.Reset()
		args := []string{"scan", "--base", base, "--provider", "claude", "--model", "default", "--format", "json"}
		err := runWithEnv(append(append(args, flags...), dir), env, &out, &errOut)
		var report scanReport
		if decodeErr := json.Unmarshal(out.Bytes(), &report); decodeErr != nil {
			t.Fatalf("scan %q: %v, invalid report %q: %v", flags, err, &out, decodeErr)
		}
		return report, err
	}
	empty, err := scan("--fail-on-red-flags")
	if err != nil || empty.Changed != 0 || empty.Batches != 0 || empty.Findings == nil || empty.Excluded == nil {
		t.Fatalf("empty comparison: %+v, %v", empty, err)
	}
	first := "vendor/a.example/lib/first.go"
	testrepo.Write(t, dir, first, "package first\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/large.txt", strings.Repeat("x\n", 70000))
	testrepo.Write(t, dir, "vendor/b.example/lib/last.go", "package last\n")
	testrepo.Write(t, dir, "app.go", "package ignored\n")

	plan, err := scan("--dry-run", "--fail-on-red-flags")
	if err != nil || !plan.DryRun || plan.Changed != 3 || plan.Eligible != 2 || plan.Reviewed != 0 ||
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
		filtered.writeTextSummary(&text, len(filtered.Findings))
		if len(tc.modules) == 0 && !strings.Contains(text.String(), "None matched the module filters") {
			t.Errorf("missing reason for empty selection: %s", &text)
		}
		for _, name := range tc.modules {
			if !strings.Contains(text.String(), "  "+name) {
				t.Errorf("missing matched module %q: %s", name, &text)
			}
		}
	}
	// Cursor dry-run and zero-match scans succeed without --allow-cli, while live scans still require it.
	out.Reset()
	if err := runWithEnv([]string{"scan", "--base", base, "--provider", "agent", "--model", "auto", "--dry-run", "--format", "json", dir}, env, &out, io.Discard); err != nil {
		t.Fatalf("agent --dry-run without --allow-cli: %v", err)
	}
	out.Reset()
	if err := runWithEnv([]string{"scan", "--base", base, "--provider", "agent", "--model", "auto", "--exclude-module", ".*", "--format", "json", dir}, env, &out, io.Discard); err != nil {
		t.Fatalf("agent zero-match scan without --allow-cli: %v", err)
	}
	out.Reset()
	if err := runWithEnv([]string{"scan", "--base", base, "--provider", "agent", "--model", "auto", "--module", "a.example/lib", "--format", "json", dir}, env, &out, io.Discard); err == nil || !strings.Contains(err.Error(), "--allow-cli") {
		t.Fatalf("agent live scan without --allow-cli: err = %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("the live provider fixture is a POSIX script")
	}
	bin := t.TempDir()
	env.ai.Path = bin + string(os.PathListSeparator) + os.Getenv("PATH")
	env.ai.ClaudeOAuthToken = "fixture-key-secret"
	cli := filepath.Join(bin, "claude")
	const fixture = `#!/bin/sh
set -eu
test "$CLAUDE_CODE_OAUTH_TOKEN" = fixture-key-secret
while [ "$1" != "--model" ]; do shift; done
test "$2" = default
prompt=$(cat)
case "$prompt" in
  *a.example/lib/first.go*)
    printf '%s\n' '{"type":"result","subtype":"success","result":"{\"findings\":[{\"file\":\"a.example/lib/first.go\",\"side\":\"new\",\"start\":1,\"end\":1,\"comment\":\"Fixture finding\",\"redFlag\":true,\"evidence\":\"Fixture evidence\"}]}"}' ;;
  *) exit 1 ;;
esac
`
	testrepo.Write(t, bin, "claude", fixture)
	if err := os.Chmod(cli, 0700); err != nil {
		t.Fatal(err)
	}
	// Default API-only scan refuses to invoke the local CLI when ANTHROPIC_API_KEY is unset.
	blocked, err := scan("--module", "a.example/lib")
	if err == nil || !strings.Contains(blocked.Error, "ANTHROPIC_API_KEY") || !strings.Contains(blocked.Error, "--allow-cli") || strings.Contains(blocked.Error, "fixture-key-secret") {
		t.Fatalf("default scan without API key: %+v, %v", blocked, err)
	}
	for _, gated := range []bool{false, true} {
		flags := []string{"--allow-cli", "--module", "a.example/lib"}
		if gated {
			flags = []string{"--allow-cli", "--include-module", "example", "--exclude-module", "^b", "--fail-on-red-flags"}
		}
		report, err := scan(flags...)
		if (gated && err != errScanRedFlags) || (!gated && err != nil) || report.Error != "" ||
			report.RedFlags != 1 || report.Reviewed != 1 || report.Changed != 2 || len(report.Excluded) != 1 || len(report.Findings) != 1 {
			t.Fatalf("gated=%t: %+v, %v", gated, report, err)
		}
		if !strings.Contains(errOut.String(), "Warning:") || !strings.Contains(errOut.String(), "CLAUDE_CODE_OAUTH_TOKEN") || strings.Contains(errOut.String(), "fixture-key-secret") {
			t.Errorf("expected sanitized CLI warning on stderr, got %q", errOut.String())
		}
		if f := report.Findings[0]; f.Path != first || f.Start != 1 || f.End != 1 || f.Side != "new" || f.Model != "default" || f.Comment != "Fixture finding" || !f.RedFlag || f.Evidence != "Fixture evidence" {
			t.Errorf("finding: %+v", f)
		}
	}
	failed, err := scan("--allow-cli", "--fail-on-red-flags")
	if err == nil || err == errScanRedFlags || !strings.Contains(failed.Error, "b.example/lib") || failed.Reviewed != 1 || len(failed.Findings) != 1 {
		t.Fatalf("partial scan: %+v, %v", failed, err)
	}
	if strings.Count(errOut.String(), "Warning:") != 1 {
		t.Errorf("expected CLI warning once per scan, got %q", errOut.String())
	}
	out.Reset()
	failed.Findings[0].writeText(&out)
	if !strings.HasPrefix(out.String(), first+":1: [Red flag] Fixture finding\n") || !strings.Contains(out.String(), "Evidence: Fixture evidence") {
		t.Fatalf("text report: %s", out.String())
	}
	ordinary := strings.Replace(fixture, `\"redFlag\":true`, `\"redFlag\":false`, 1)
	if err := os.WriteFile(cli, []byte(ordinary), 0700); err != nil {
		t.Fatal(err)
	}
	report, err := scan("--allow-cli", "--module", "a.example/lib", "--fail-on-red-flags")
	if err != nil || report.RedFlags != 0 || len(report.Findings) != 1 || report.Findings[0].RedFlag {
		t.Fatalf("ordinary finding failed CI: %+v, %v", report, err)
	}
	for _, stateDir := range []string{filepath.Join(dir, ".vendorseal"), filepath.Join(configDir, "vendorseal")} {
		if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
			t.Fatalf("scan created local review state at %s: %v", stateDir, err)
		}
	}
}

func TestScanRangeCI(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	env := processEnv{
		review: testReviewEnv(),
		ai: ai.Env{
			HomeDir:   t.TempDir(),
			ConfigDir: t.TempDir(),
			TempDir:   t.TempDir(),
		},
		configDir: t.TempDir(),
		cacheDir:  t.TempDir(),
	}
	commit := func(msg string) string {
		testrepo.Git(t, dir, "add", "-A")
		testrepo.Git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-q", "-m", msg)
		return testrepo.Git(t, dir, "rev-parse", "HEAD")
	}
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.0.0\na.example/lib\n# b.example/lib v1.0.0\nb.example/lib\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/a.go", "package a\nconst V = 1\n")
	testrepo.Write(t, dir, "vendor/b.example/lib/b.go", "package b\nconst V = 1\n")
	mergeBase := commit("base")
	testrepo.Git(t, dir, "branch", "-M", "main")

	testrepo.Git(t, dir, "checkout", "-q", "-b", "pr")
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.1.0\na.example/lib\n# b.example/lib v1.0.0\nb.example/lib\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/a.go", "package a\nconst V = 2\n")
	prCommit := commit("pr updates a")

	testrepo.Git(t, dir, "checkout", "-q", "main")
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.0.0\na.example/lib\n# b.example/lib v1.1.0\nb.example/lib\n")
	testrepo.Write(t, dir, "vendor/b.example/lib/b.go", "package b\nconst V = 2\n")
	mainCommit := commit("main updates b")

	// Dirty the working tree; -range must ignore uncommitted vendor changes.
	testrepo.Write(t, dir, "vendor/c.example/lib/c.go", "package c\n")

	var out bytes.Buffer
	if err := runWithEnv([]string{"scan", "-range", "main...pr", "-provider", "claude", "-model", "default", "-format", "json", "-dry-run", dir}, env, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var prReport scanReport
	if err := json.Unmarshal(out.Bytes(), &prReport); err != nil {
		t.Fatal(err)
	}
	if prReport.Comparison == nil || !prReport.Comparison.MergeBase ||
		prReport.Comparison.Range != "main...pr" || prReport.Comparison.Base != "main" || prReport.Comparison.Target != "pr" ||
		prReport.Comparison.BaseCommit != mergeBase || prReport.Comparison.TargetCommit != prCommit {
		t.Fatalf("PR scan comparison = %+v", prReport.Comparison)
	}
	if !slices.Equal(prReport.MatchedModules, []string{"a.example/lib", "vendor"}) {
		t.Fatalf("PR scan matched modules = %v, want a.example/lib and vendor (ignoring b and dirty c)", prReport.MatchedModules)
	}
	var text bytes.Buffer
	prReport.writeTextSummary(&text, len(prReport.Findings))
	wantLine := "Comparison: main...pr (merge base " + mergeBase[:7] + " → " + prCommit[:7] + ")\n"
	if !strings.Contains(text.String(), wantLine) {
		t.Fatalf("text report missing %q:\n%s", wantLine, text.String())
	}

	out.Reset()
	if err := runWithEnv([]string{"scan", "-range", "main..pr", "-provider", "claude", "-model", "default", "-format", "json", "-dry-run", dir}, env, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var directReport scanReport
	if err := json.Unmarshal(out.Bytes(), &directReport); err != nil {
		t.Fatal(err)
	}
	if directReport.Comparison == nil || directReport.Comparison.MergeBase ||
		directReport.Comparison.BaseCommit != mainCommit || directReport.Comparison.TargetCommit != prCommit {
		t.Fatalf("direct scan comparison = %+v", directReport.Comparison)
	}
	if !slices.Equal(directReport.MatchedModules, []string{"a.example/lib", "b.example/lib", "vendor"}) {
		t.Fatalf("direct scan matched modules = %v", directReport.MatchedModules)
	}

	out.Reset()
	if err := runWithEnv([]string{"scan", "-range", "main...pr", "-provider", "claude", "-model", "default", "-format", "markdown", "-dry-run", dir}, env, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	md := out.String()
	for _, want := range []string{
		"## Dependency scan (dry run)",
		"Compared `main...pr` (merge base `" + mergeBase[:7] + "` → `" + prCommit[:7] + "`)",
		"- Provider: Claude Code (`default`)",
		"### Matched modules (2)",
		"| `a.example/lib` |",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("range dry-run markdown missing %q:\n%s", want, md)
		}
	}
}

func TestScanMarkdownFormat(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# a.example/lib v1.0.0\na.example/lib\n")
	testrepo.Write(t, dir, "vendor/a.example/lib/stable.go", "package stable\n")
	base := testrepo.Tree(t, dir)
	configDir := t.TempDir()
	env := processEnv{
		review: testReviewEnv(),
		ai: ai.Env{
			Path:      os.Getenv("PATH"),
			HomeDir:   t.TempDir(),
			ConfigDir: configDir,
			TempDir:   t.TempDir(),
		},
		configDir: configDir,
		cacheDir:  t.TempDir(),
	}

	var out, diag bytes.Buffer
	if err := runWithEnv([]string{"scan", "--base", base, "--provider", "claude", "--model", "default", "--format", "markdown", "--fail-on-red-flags", dir}, env, &out, &diag); err != nil {
		t.Fatalf("empty markdown scan: %v", err)
	}
	if diag.Len() != 0 {
		t.Errorf("unexpected Markdown scan progress: %q", diag.String())
	}
	if !strings.Contains(out.String(), "## Dependency scan\n") || !strings.Contains(out.String(), "- No dependency modules changed") {
		t.Fatalf("unexpected empty markdown scan:\n%s", out.String())
	}

	// Direct formatter check for red flags, escaping, hidden characters, and partial errors.
	rep := scanReport{
		scanSummary: scanSummary{
			Provider:       "codex",
			Model:          "gpt-6.3-astra",
			Comparison:     &scanComparison{Base: "main", Target: "pr", MergeBase: true, BaseCommit: "1111111aaaa", TargetCommit: "2222222bbbb"},
			ChangedModules: 2,
			MatchedModules: []string{"a.example/lib"},
			Changed:        3,
			Reviewed:       1,
			Excluded:       []scanExclusion{{Path: "vendor/a.example/lib/big.txt", Reason: "exceeds limit"}},
			RedFlags:       1,
			Error:          "codex review of b.example/lib (batch 2): timeout",
		},
		Findings: []scanFinding{
			{
				Path: "vendor/a.example/lib/a.go", Module: "a.example/lib", Side: "new", Start: 4, End: 7,
				Comment: "Calls `a < b` @team\n\nCheck \u202e <img>",
				Model:   "gpt-6.3-astra",
			},
			{
				Assessment: review.Assessment{RedFlag: true, Evidence: "reads /Users/alice/.ssh/id_rsa", Check: "Remove call"},
				Path:       "vendor/a.example/lib/b.go", Module: "a.example/lib", Side: "new", Start: 12, End: 12,
				Comment: "Exfiltrates key to http://127.0.0.1:9000/_open#SECRET",
			},
		},
	}
	md := rep.markdown()
	for _, forbidden := range []string{"@team", "<img>", "/Users/alice", "SECRET", "127.0.0.1"} {
		if strings.Contains(md, forbidden) {
			t.Errorf("scan markdown leaked %q:\n%s", forbidden, md)
		}
	}
	for _, want := range []string{
		"> **Scan failed:** codex review of b.example/lib (batch 2): timeout",
		"- 2 findings, including **1 red flag**",
		"### Red flags (1)",
		"`vendor/a.example/lib/b.go:12` · Codex gpt-6.3-astra",
		"> Exfiltrates key to [private URL] reads [local path]\n> \n> Remove call",
		"### Findings (1)",
		"`vendor/a.example/lib/a.go:4-7` · Codex gpt-6.3-astra",
		"> Calls `a < b` &#64;team\n> \n> Check ⟦U+202E⟧ &lt;img&gt;",
		"### Excluded files (1)",
		"| `vendor/a.example/lib/big.txt` | exceeds limit |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("scan markdown missing %q:\n%s", want, md)
		}
	}

	// Provider aliases (openai, anthropic, gemini) canonicalize cleanly in scan.
	for alias, want := range map[string]string{
		"openai":    "codex",
		"anthropic": "claude",
		"gemini":    "agy",
	} {
		out.Reset()
		err := runWithEnv([]string{"scan", "--base", base, "--provider", alias, "--model", "default", "--format", "json", "--dry-run", dir}, env, &out, io.Discard)
		if err != nil {
			t.Fatalf("scan --provider %s --dry-run: %v", alias, err)
		}
		var rep scanReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Provider != want {
			t.Fatalf("scan --provider %s report = %+v (%v), want provider %q", alias, rep, err, want)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}
	testrepo.Write(t, dir, "vendor/a.example/lib/first.go", "package first\n")
	bin := t.TempDir()
	env.ai.Path = bin + string(os.PathListSeparator) + os.Getenv("PATH")
	env.ai.ClaudeOAuthToken = "fixture-key"
	cli := filepath.Join(bin, "claude")
	const fixture = `#!/bin/sh
set -eu
printf '%s\n' '{"type":"result","subtype":"success","result":"{\"findings\":[{\"file\":\"a.example/lib/first.go\",\"side\":\"new\",\"start\":1,\"end\":1,\"comment\":\"Suspicious <script> with ` + "`a < b`" + `\",\"redFlag\":true}]}"}'
`
	testrepo.Write(t, bin, "claude", fixture)
	if err := os.Chmod(cli, 0700); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := runWithEnv([]string{"scan", "--allow-cli", "--base", base, "--provider", "claude", "--model", "default", "--format", "markdown", "--fail-on-red-flags", dir}, env, &out, io.Discard)
	if err != errScanRedFlags {
		t.Fatalf("live markdown scan err = %v, want errScanRedFlags", err)
	}
	if !strings.Contains(out.String(), "### Red flags (1)") ||
		!strings.Contains(out.String(), "Suspicious &lt;script&gt; with `a < b`") ||
		strings.Contains(out.String(), "<script>") {
		t.Fatalf("unexpected live markdown output:\n%s", out.String())
	}

	// Verify comparison refs are escaped once (never double-escaped), version
	// deltas appear in Markdown, and multiline Evidence/Check preserve lines.
	multi := scanReport{
		scanSummary: scanSummary{
			Provider:       "codex",
			Model:          "gpt-test",
			Comparison:     &scanComparison{Base: "ref\u202eone", Target: "ref\u202etwo", Module: "a.example/lib"},
			ChangedModules: 1,
			MatchedModules: []string{"a.example/lib"},
			ModuleVersions: []scanModuleVersion{{Name: "a.example/lib", Before: "v1.0.0 => /opt/acme/confidential", After: "v1.1.0"}},
			Changed:        1,
			Reviewed:       1,
		},
		Findings: []scanFinding{{
			Assessment: review.Assessment{Evidence: "line 1\nline 2", Check: "step 1\nstep 2"},
			Path:       "vendor/a.example/lib/a.go", Module: "a.example/lib", Side: "old", Start: 1, End: 2,
			Comment: "Check issue.",
		}},
	}
	var textOut bytes.Buffer
	multi.Findings[0].writeText(&textOut)
	if !strings.Contains(textOut.String(), "vendor/a.example/lib/a.go:1-2 (old): Check issue.") {
		t.Fatalf("unexpected old location in text output: %q", textOut.String())
	}
	if got := multi.Comparison.text(); got != "ref⟦U+202E⟧one..ref⟦U+202E⟧two" {
		t.Fatalf("double-escaped comparison in text output: %q", got)
	}
	if !strings.Contains(textOut.String(), "  Evidence: line 1\n    line 2\n") || !strings.Contains(textOut.String(), "  Check: step 1\n    step 2\n") {
		t.Fatalf("multiline evidence/check flattened in text output: %q", textOut.String())
	}
	md = multi.markdown()
	if strings.Contains(md, "⟦U+27E6⟧") || strings.Contains(md, "⟦U+000A⟧") ||
		strings.Contains(md, "/opt/acme/confidential") ||
		!strings.Contains(md, "`vendor/a.example/lib/a.go:1-2 (old)`") ||
		!strings.Contains(md, "Module `a.example/lib`") ||
		!strings.Contains(md, "| `a.example/lib` | v1.0.0 (local replacement) → v1.1.0 |") {
		t.Fatalf("unexpected scan markdown: %s", md)
	}
}
