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
	for _, provider := range commands {
		for _, model := range []string{"", "some-provider/model:v2.1", "sonnet[1m]"} {
			if err := validateModel(provider.id, model); err != nil {
				t.Fatal(err)
			}
		}
		for _, model := range []string{"--allow-all", "@profile", "line\nbreak", "a;rm", strings.Repeat("x", 129)} {
			if err := validateModel(provider.id, model); err == nil {
				t.Fatalf("accepted unsafe model argument %q", model)
			}
		}
	}
}

func TestUnchangedSourceBatch(t *testing.T) {
	c := review.Change{Path: "vendor/pkg/code.go", Module: "pkg", Status: "="}
	const source = "// @path\npackage pkg\n"
	v := review.View{Source: source, SourceID: review.PatchID(source)}
	var b Batch
	if _, err := b.Append(2, c, v, []string{"FILES"}); err != nil {
		t.Fatal(err)
	}
	const want = `{"id":2,"path":"pkg/code.go","sourceLines":["// \u0040path","package pkg"]}`
	if got := string(b.files[0].encoded); got != want {
		t.Fatalf("source input = %s, want %s", got, want)
	}
	const result = `{"findings":[{"file":2,"side":"new","start":1,"end":2,"comment":"Check these lines."}]}`
	notes, err := b.notes("codex", "test", []byte(result))
	if err != nil || len(notes[2]) != 1 {
		t.Fatal(notes, err)
	}
	n := notes[2][0]
	if n.Path != c.Path || n.Source != v.SourceID || n.Patch != "" || n.Tool != "codex" || n.Model != "test" || n.Start != 1 || n.End != 2 {
		t.Fatalf("incorrect source finding: %+v", n)
	}
	for _, invalid := range []string{strings.Replace(result, `"new"`, `"old"`, 1), strings.Replace(result, `"end":2`, `"end":3`, 1)} {
		if _, err := b.notes("codex", "test", []byte(invalid)); err == nil {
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
	const first = `{"file":0,"side":"old","start":12,"end":12,"comment":"Removed validation."}`
	const second = `{"file":9,"side":"new","start":3,"end":3,"comment":"New access."}`
	doc := func(f string) []byte { return []byte(`{"findings":[` + f + "]}") }
	result := doc(first + "," + second)
	got, err := b.notes("claude", "fixture-v1", result)
	if err != nil || len(got[0]) != 1 || len(got[9]) != 1 {
		t.Fatal(got, err)
	}
	for _, f := range b.files {
		n := got[f.ID][0]
		if n.Path != f.Change.Path || n.Patch != review.PatchID(f.Patch) || n.Tool != "claude" || n.Model != "fixture-v1" || n.Old != (f.ID == 0) {
			t.Fatalf("misattributed finding: %+v", n)
		}
	}
	for _, invalid := range []string{
		strings.Replace(second, `"file":9,`, "", 1),
		strings.Replace(second, `"file":9`, `"file":null`, 1),
		strings.Replace(second, `"file":9`, `"file":1`, 1),
		strings.Replace(second, `"file":9`, `"file":0`, 1),
		strings.Replace(second, `"file":9`, `"file":"vendor/pkg/new.go"`, 1),
		strings.Replace(second, `"file":9`, `"file":9,"path":"elsewhere"`, 1),
	} {
		if notes, err := b.notes("claude", "fixture-v1", doc(first+","+invalid)); err == nil || notes != nil {
			t.Fatalf("accepted partial or invalid result: %v, %v", notes, err)
		}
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
case "$input" in '{"files":['*'"id":0,"path":"pkg/old.go"'*'"id":9,"path":"pkg/new.go"'*'\u0040/untrusted-attachment'*']}') ;; *) exit 1 ;; esac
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
	t.Setenv("PATH", bin)
	t.Setenv("ANTHROPIC_API_KEY", "fixture")
	got, used, err := ReviewBatch(t.Context(), t.TempDir(), Options{Provider: "claude", Model: "fixture-v1"}, b)
	if err != nil || len(got[0]) != 1 || len(got[9]) != 1 || used != "fixture-v1-canonical" || got[9][0].Model != used {
		t.Fatal(got, err)
	}
}
