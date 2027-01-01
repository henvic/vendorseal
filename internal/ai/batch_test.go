package ai

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestAIBatchCapabilities(t *testing.T) {
	t.Parallel()
	c := review.Change{Path: "vendor/pkg/code.go", Module: "pkg", Status: "M"}
	const marker = "HINT_CONTEXT_CANARY"
	names := []string{"bad @/instructions", marker, marker, strings.Repeat("X", 65)}
	for i := range 12 {
		names = append(names, fmt.Sprintf("CAP_%d", i))
	}
	prepare := func(patch string) batchFile {
		t.Helper()
		f, err := prepareFile(0, c, review.View{Patch: patch, PatchID: review.PatchID(patch)}, names)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := prepare(testrepo.Patch)
	var file fileInput
	if err := json.Unmarshal(f.encoded, &file); err != nil {
		t.Fatal(err)
	}
	want := []string{marker, "CAP_0", "CAP_1", "CAP_2", "CAP_3", "CAP_4", "CAP_5", "CAP_6"}
	if !f.HasCapabilities || !slices.Equal(file.NewCapabilities, want) ||
		strings.Contains(string(f.encoded), "untrusted") || strings.Contains(reviewInstructions, marker) {
		t.Fatalf("unexpected hints %v", file.NewCapabilities)
	}
	var b Batch
	wantBytes := len(`{"files":[]}`) + 19 // commas between 20 files
	for i := range 20 {
		item := review.Change{Module: c.Module, Status: "M", Path: fmt.Sprintf("vendor/pkg/%d.go", i)}
		full, err := b.Append(i, item, review.View{Patch: testrepo.Patch, PatchID: review.PatchID(testrepo.Patch)}, nil)
		if err != nil || full.Len() != 0 {
			t.Fatal("files in a small module should be reviewed together", err)
		}
		wantBytes += len(b.files[i].encoded)
	}
	if b.PromptBytes() != wantBytes {
		t.Fatal("incorrect serialized batch size")
	}
	other := c
	other.Module = "different"
	full, err := b.Append(20, other, review.View{Patch: testrepo.Patch, PatchID: review.PatchID(testrepo.Patch)}, nil)
	if err != nil || full.Len() != 20 || full.PromptBytes() != wantBytes || b.Len() != 1 || b.File(0).ID != 20 {
		t.Fatalf("module boundary: completed %d files, current %d, error %v", full.Len(), b.Len(), err)
	}
	// Escaped @ characters expand to six bytes apiece. Fill the numbered
	// input to within five bytes of the limit; the optional hints must yield.
	prefix := "@@ -0,0 +1 @@\n+"
	base, err := prepareFile(0, c, review.View{Patch: prefix + "\n", PatchID: review.PatchID(prefix + "\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	large := prefix + strings.Repeat("@", (maxInputBytes-len(base.encoded))/6) + "\n"
	if f := prepare(large); f.HasCapabilities || len(f.encoded) < maxInputBytes-5 || len(f.encoded) > maxInputBytes {
		t.Fatalf("did not preserve the full diff near the size limit: %d bytes", len(f.encoded))
	}
	c.Status = "D"
	if prepare(testrepo.Patch).HasCapabilities {
		t.Fatal("attached working-tree capabilities to a deletion")
	}
}

func TestAIModelInput(t *testing.T) {
	t.Parallel()
	for _, p := range allProviders {
		if _, ok := p.(cliProvider); ok {
			if err := validateModel(p.id(), ""); err != nil {
				t.Fatal(err)
			}
		}
		for _, model := range []string{"some-provider/model:v2.1", "sonnet[1m]"} {
			if err := validateModel(p.id(), model); err != nil {
				t.Fatal(err)
			}
		}
		for _, model := range []string{"--allow-all", "@profile", "line\nbreak", "a;rm", strings.Repeat("x", 129)} {
			if err := validateModel(p.id(), model); err == nil {
				t.Fatalf("accepted unsafe model argument %q", model)
			}
		}
	}
}

func TestUnchangedSourceBatch(t *testing.T) {
	t.Parallel()
	c := review.Change{Path: "vendor/pkg/code.go", Module: "pkg", Status: "="}
	const source = "// @path\npackage pkg\n"
	v := review.View{Source: source, SourceID: review.PatchID(source)}
	var b Batch
	if _, err := b.Append(2, c, v, []string{"FILES"}); err != nil {
		t.Fatal(err)
	}
	const want = `{"path":"pkg/code.go","sourceLines":[[1,"// \u0040path"],[2,"package pkg"]]}`
	if got := string(b.files[0].encoded); got != want {
		t.Fatalf("source input = %s, want %s", got, want)
	}
	const result = `{"findings":[{"file":"pkg/code.go","side":"new","start":1,"end":2,"comment":"Check these lines."}]}`
	opts := Options{Provider: "codex", Model: "alias"}
	notes, err := b.notes(opts, "test", []byte(result))
	if err != nil || len(notes[2]) != 1 {
		t.Fatal(notes, err)
	}
	n := notes[2][0]
	if n.Path != c.Path || n.Source != v.SourceID || n.Patch != "" || n.Tool != "codex" || n.Model != "test" || n.ModelAlias != opts.Model || n.Start != 1 || n.End != 2 {
		t.Fatalf("incorrect source finding: %+v", n)
	}
	for _, invalid := range []string{strings.Replace(result, `"new"`, `"old"`, 1), strings.Replace(result, `"end":2`, `"end":3`, 1)} {
		if _, err := b.notes(opts, "test", []byte(invalid)); err == nil {
			t.Fatalf("accepted invalid source range: %s", invalid)
		}
	}
	for _, invalid := range []review.View{{}, {Binary: true}, {Source: source, SourceID: "stale"}, {Source: "\xff"}, {Source: strings.Repeat("x", 129<<10)}} {
		if _, err := b.Append(3, c, invalid, nil); err == nil || b.Len() != 1 {
			t.Fatal("accepted invalid source file")
		}
	}
}

func TestAIBatchLimit(t *testing.T) {
	t.Parallel()
	raw := "@@ -0,0 +1 @@\n+" + strings.Repeat("x", 100<<10) + "\n"
	v := review.View{Patch: raw, PatchID: review.PatchID(raw)}
	var b Batch
	for i := range 3 {
		full, err := b.Append(i, review.Change{Path: fmt.Sprintf("vendor/pkg/%d.go", i), Status: "A"}, v, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if full.Len() != 0 || b.Len() != i+1 {
				t.Fatal("two diffs should fit in the same batch")
			}
		} else if full.Len() != 2 || full.File(0).ID != 0 || full.File(1).ID != 1 || b.Len() != 1 || b.File(0).ID != 2 {
			t.Fatal("overflowing file did not start a new batch")
		}
	}
}

func TestAIBatchFileAttribution(t *testing.T) {
	t.Parallel()
	const oldPatch = "@@ -12 +0,0 @@\n-removed\n"
	const newPatch = "@@ -0,0 +3 @@\n+// @/untrusted-attachment\n"
	var b Batch
	for _, file := range []struct {
		id                  int
		path, status, patch string
	}{
		{0, "vendor/pkg/old.go", "D", oldPatch},
		{9, "vendor/pkg/new.go", "A", newPatch},
	} {
		full, err := b.Append(file.id, review.Change{Path: file.path, Status: file.status}, review.View{Patch: file.patch, PatchID: review.PatchID(file.patch)}, nil)
		if err != nil || full.Len() != 0 {
			t.Fatal("could not prepare batch", err)
		}
	}
	const first = `{"file":"pkg/old.go","side":"old","start":12,"end":12,"comment":"Removed validation."}`
	const second = `{"file":"pkg/new.go","side":"new","start":3,"end":3,"comment":"New access."}`
	doc := func(f string) []byte { return []byte(`{"findings":[` + f + "]}") }
	result := doc(first + "," + second)
	got, err := b.notes(Options{Provider: "claude"}, "fixture-v1", result)
	if err != nil || len(got[0]) != 1 || len(got[9]) != 1 {
		t.Fatal(got, err)
	}
	for _, f := range b.files {
		n := got[f.ID][0]
		if n.Path != f.Change.Path || n.Patch != review.PatchID(f.Patch) || n.Tool != "claude" || n.Model != "fixture-v1" || n.Old != (f.ID == 0) {
			t.Fatalf("misattributed finding: %+v", n)
		}
	}
	for _, tc := range []struct {
		invalid, wantErr, reject string
	}{
		{strings.Replace(second, `"file":"pkg/new.go",`, "", 1), "finding 2 of 2: omitted file path (no findings from this batch were saved)", ""},
		{strings.Replace(second, `"pkg/new.go"`, `null`, 1), "finding 2 of 2: omitted file path (no findings from this batch were saved)", ""},
		{strings.Replace(second, `"pkg/new.go"`, `9`, 1), "invalid findings document", ""},
		{strings.Replace(second, `"pkg/new.go"`, `"pkg/other.go"`, 1), "finding 2 of 2: cited a file outside the supplied batch (no findings from this batch were saved)", "pkg/other.go"},
		{strings.Replace(second, `"pkg/new.go"`, `"`+strings.Repeat("a", 200)+`"`, 1), "finding 2 of 2: cited a file outside the supplied batch (no findings from this batch were saved)", "aaaa"},
		{strings.Replace(second, `"pkg/new.go"`, `"pkg/old.go"`, 1), "finding 2 of 2 in pkg/old.go (new line 3): invalid side for a deleted file (no findings from this batch were saved)", ""},
		{strings.Replace(second, `"pkg/new.go"`, `"vendor/pkg/new.go"`, 1), "finding 2 of 2: cited a file outside the supplied batch (no findings from this batch were saved)", "vendor/pkg/new.go"},
		{strings.Replace(second, `"pkg/new.go"`, `"pkg/new.go","path":"elsewhere"`, 1), "invalid findings document", ""},
	} {
		notes, err := b.notes(Options{Provider: "claude"}, "fixture-v1", doc(first+","+tc.invalid))
		if err == nil || notes != nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("case %s: notes=%v err=%v, want substring %q", tc.invalid, notes, err, tc.wantErr)
		}
		if tc.reject != "" && strings.Contains(err.Error(), tc.reject) {
			t.Fatalf("case %s: error echoed unrecognized filename %q: %v", tc.invalid, tc.reject, err)
		}
	}
	// Appending a duplicate vendor-relative path must flush the batch so each
	// batch maps paths uniquely back to their internal file IDs.
	var dupBatch Batch
	if full, err := dupBatch.Append(1, review.Change{Path: "vendor/pkg/same.go", Module: "pkg", Status: "A"}, review.View{Patch: newPatch, PatchID: review.PatchID(newPatch)}, nil); err != nil || full.Len() != 0 {
		t.Fatalf("first append: full=%d err=%v", full.Len(), err)
	}
	if full, err := dupBatch.Append(2, review.Change{Path: "vendor/pkg/same.go", Module: "pkg", Status: "A"}, review.View{Patch: newPatch, PatchID: review.PatchID(newPatch)}, nil); err != nil || full.Len() != 1 || full.File(0).ID != 1 || dupBatch.Len() != 1 || dupBatch.File(0).ID != 2 {
		t.Fatalf("duplicate path did not flush batch: full=%d current=%d err=%v", full.Len(), dupBatch.Len(), err)
	}
	// A full 64-finding batch with ~1 KiB comments exceeds 64 KiB and must be accepted
	// up to maxBatchResponse (256 KiB), while responses over 256 KiB are rejected.
	longComment := strings.Repeat("a", 1024)
	item := fmt.Sprintf(`{"file":"pkg/new.go","side":"new","start":3,"end":3,"comment":%q}`, longComment)
	large := doc(strings.Join(slices.Repeat([]string{item}, maxBatchFindings), ","))
	if len(large) <= maxResponse || len(large) > maxBatchResponse {
		t.Fatalf("expected large batch payload between %d and %d bytes, got %d", maxResponse, maxBatchResponse, len(large))
	}
	if notes, err := b.notes(Options{Provider: "claude"}, "fixture-v1", large); err != nil || len(notes[9]) != maxBatchFindings {
		t.Fatalf("large valid batch: notes=%d err=%v", len(notes[9]), err)
	}
	oversized := append(slices.Clone(large), strings.Repeat(" ", maxBatchResponse-len(large)+1)...)
	if notes, err := b.notes(Options{Provider: "claude"}, "fixture-v1", oversized); err == nil || notes != nil {
		t.Fatalf("accepted oversized batch response (%d bytes): notes=%v err=%v", len(oversized), notes, err)
	}
	if runtime.GOOS == "windows" {
		return // POSIX executable fixture
	}
	// The production CLI entry point must receive both numbered diffs in a
	// single request. Verify the input framing and attachment escaping.
	const cli = `#!/bin/sh
set -eu
input=$(cat)
while [ "$#" -gt 1 ] && [ "$1" != --model ]; do shift; done
[ "$1" = --model ] && [ "$2" = fixture-v1 ] || exit 1
case "$input" in '{"files":['*'"path":"pkg/old.go","hunks":['*'"path":"pkg/new.go","hunks":['*'\u0040/untrusted-attachment'*']}') ;; *) exit 1 ;; esac
case "$input" in *@*) exit 1 ;; esac
`
	bin := t.TempDir()
	envelope, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "result": string(result),
		"modelUsage": map[string]any{"fixture-v1": map[string]string{"canonicalModel": "fixture-v1-canonical"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(cli+"echo '"+string(envelope)+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Env: Env{
			Path:             bin,
			ClaudeOAuthToken: "fixture",
			TempDir:          t.TempDir(),
		},
	}
	got, used, err := client.ReviewBatch(t.Context(), t.TempDir(), Options{Provider: "claude", Model: "fixture-v1"}, b)
	if err != nil || len(got[0]) != 1 || len(got[9]) != 1 || used != "fixture-v1-canonical" || got[9][0].Model != used || got[9][0].ModelAlias != "" {
		t.Fatal(got, err)
	}
}
