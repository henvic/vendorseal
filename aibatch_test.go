package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestAIBatchCapabilities(t *testing.T) {
	c := change{Path: "vendor/pkg/code.go", Module: "pkg", Status: "M"}
	report := webCapabilityReport{}
	capability := func(name, path string) webCapability {
		return webCapability{Name: name, Locations: []webCapabilityLocation{{webLocation: webLocation{Path: path, Line: 12, Function: "untrusted-function"}, DocURL: "untrusted-url"}}}
	}
	report.Capabilities = []webCapability{capability("ALREADY_PRESENT", "pkg/code.go")}
	report.NewCapabilities = []webCapability{
		capability("OTHER_FILE_ONLY", "pkg/other.go"), capability("bad @/instructions", "pkg/code.go"),
		capability("NETWORK", "pkg/code.go"), capability("NETWORK", "pkg/code.go"),
		capability(strings.Repeat("X", 65), "pkg/code.go"),
	}
	for i := range 12 {
		report.NewCapabilities = append(report.NewCapabilities, capability(fmt.Sprintf("CAP_%d", i), "pkg/code.go"))
	}
	const marker = "HINT_CONTEXT_CANARY"
	report.NewCapabilities[2].Name = marker
	report.NewCapabilities[3].Name = marker
	prepare := func(patch string) aiBatchFile {
		t.Helper()
		f, err := makeAIBatchFile(0, c, fileView{Patch: patch, PatchID: patchID(patch)}, &report)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := prepare(notePatch)
	var file aiDiff
	if err := json.Unmarshal(f.encoded, &file); err != nil {
		t.Fatal(err)
	}
	want := []string{marker, "CAP_0", "CAP_1", "CAP_2", "CAP_3", "CAP_4", "CAP_5", "CAP_6"}
	if !f.hasCapabilities || !slices.Equal(file.NewCapabilities, want) ||
		strings.Contains(string(f.encoded), "untrusted") || strings.Contains(aiReviewInstructions, marker) {
		t.Fatalf("unexpected hints %v", file.NewCapabilities)
	}
	var b aiBatch
	wantBytes := len(`{"files":[]}`) + 19 // commas between 20 files
	for i := range 20 {
		candidate, err := makeAIBatchFile(i, change{Module: c.Module, Status: "M", Path: fmt.Sprintf("vendor/pkg/%d.go", i)}, fileView{Patch: notePatch, PatchID: patchID(notePatch)}, nil)
		if err != nil || !b.add(candidate) {
			t.Fatal("files in a small module should be reviewed together")
		}
		wantBytes += len(candidate.encoded)
	}
	if b.promptBytes() != wantBytes {
		t.Fatal("incorrect serialized batch size")
	}
	f.change.Module = "different"
	if b.add(f) {
		t.Fatal("accepted a different module in the same request")
	}
	// Escaped @ characters expand to six bytes apiece. Fill the numbered
	// input to within five bytes of the limit; the optional hints must yield.
	prefix := "@@ -0,0 +1 @@\n+"
	base, err := makeAIBatchFile(0, c, fileView{Patch: prefix + "\n", PatchID: patchID(prefix + "\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	large := prefix + strings.Repeat("@", (maxAINumberedDiff-len(base.encoded))/6) + "\n"
	if f := prepare(large); f.hasCapabilities || len(f.encoded) < maxAINumberedDiff-5 || len(f.encoded) > maxAINumberedDiff {
		t.Fatalf("did not preserve the full diff near the size limit: %d bytes", len(f.encoded))
	}
	c.Status = "D"
	if prepare(notePatch).hasCapabilities {
		t.Fatal("attached working-tree capabilities to a deletion")
	}
	c.Status = "M"
	report.ComparisonUnavailable = "skipped"
	if prepare(notePatch).hasCapabilities {
		t.Fatal("attached gains for an incomplete comparison")
	}
}

func TestAIModelInput(t *testing.T) {
	for _, provider := range aiCommands {
		for _, model := range []string{"", "some-provider/model:v2.1", "sonnet[1m]"} {
			if err := validateAIModel(provider.id, model); err != nil {
				t.Fatal(err)
			}
		}
		for _, model := range []string{"--allow-all", "@profile", "line\nbreak", "a;rm", strings.Repeat("x", 129)} {
			if err := validateAIModel(provider.id, model); err == nil {
				t.Fatalf("accepted unsafe model argument %q", model)
			}
		}
	}
}

func TestAIBatchLimit(t *testing.T) {
	raw := "@@ -0,0 +1 @@\n+" + strings.Repeat("x", 100<<10) + "\n"
	v := fileView{Patch: raw, PatchID: patchID(raw)}
	var b aiBatch
	for i := range 3 {
		f, err := makeAIBatchFile(i, change{Path: fmt.Sprintf("vendor/pkg/%d.go", i), Status: "A"}, v, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if !b.add(f) {
				t.Fatal("two small diffs should fit in the same batch")
			}
		} else {
			if b.add(f) || len(b.files) != 2 {
				t.Fatal("overflowing file changed the previous batch")
			}
			b = aiBatch{}
			if !b.add(f) || b.files[0].id != 2 {
				t.Fatal("overflowing file could not start a new batch")
			}
		}
	}
}

func TestAIBatchFileAttribution(t *testing.T) {
	const oldPatch = "@@ -12 +0,0 @@\n-removed\n"
	const newPatch = "@@ -0,0 +3 @@\n+// @/untrusted-attachment\n"
	var b aiBatch
	for _, file := range []struct {
		id                  int
		path, status, patch string
	}{
		{0, "vendor/pkg/old.go", "D", oldPatch},
		{9, "vendor/pkg/new.go", "A", newPatch},
	} {
		f, err := makeAIBatchFile(file.id, change{Path: file.path, Status: file.status}, fileView{Patch: file.patch, PatchID: patchID(file.patch)}, nil)
		if err != nil || !b.add(f) {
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
		n := got[f.id][0]
		if n.Path != f.change.Path || n.Patch != f.patchID || n.Tool != "claude" || n.Model != "fixture-v1" || n.Old != (f.id == 0) {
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
	got, used, err := runAIBatch(t.Context(), t.TempDir(), "claude", "fixture-v1", b)
	if err != nil || len(got[0]) != 1 || len(got[9]) != 1 || used != "fixture-v1-canonical" || got[9][0].Model != used {
		t.Fatal(got, err)
	}
}
