package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
)

func TestLocalBatches(t *testing.T) {
	t.Parallel()
	const patch = "@@ -0,0 +1 @@\n+package dep\n"
	v := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	for _, provider := range []string{"ollama", "lmstudio", "local", "codex"} {
		b := (&Client{}).NewBatch(provider)
		for i := range 3 {
			change := review.Change{Path: fmt.Sprintf("vendor/example.org/dep/%d.go", i), Module: "example.org/dep", Status: "A"}
			full, err := b.Append(i, change, v, nil)
			if err != nil {
				t.Fatal(err)
			}
			if provider == "codex" {
				if full.Len() != 0 || b.Len() != i+1 {
					t.Fatal("cloud batch split unexpectedly")
				}
			} else if b.Len() != 1 || full.Len() != min(i, 1) || b.File(0).ID != i {
				t.Errorf("%s file %d: emitted %d files, kept %d", provider, i, full.Len(), b.Len())
			}
		}
	}
}

func ollamaTestClient(t *testing.T, chat func([]localLine, []string) (int, string)) *Client {
	t.Helper()
	return &Client{LocalOnly: true, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/tags" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"model":"test:latest"}]}`))}, nil
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/chat" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		var req struct {
			Truncate, Shift, Stream *bool
			Messages                []struct{ Content string }
			Format                  json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		for _, opt := range []*bool{req.Truncate, req.Shift, req.Stream} {
			if opt == nil || *opt {
				t.Fatal("Ollama must explicitly disable truncation, shifting and streaming")
			}
		}
		var prompt struct {
			Path  string
			Lines []localLine
		}
		if len(req.Messages) != 2 || json.Unmarshal([]byte(req.Messages[1].Content), &prompt) != nil || prompt.Path != "example.org/dep/a.go" {
			t.Fatal("missing local review prompt")
		}
		var anchors []string
		for _, line := range prompt.Lines {
			if line[0] != "" {
				anchors = append(anchors, line[0])
			}
		}
		want, _ := json.Marshal((&modelSelection{anchors: anchors}).localSchema())
		if len(anchors) == 0 || !bytes.Equal(req.Format, want) {
			t.Fatal("schema does not match the lines in this request")
		}
		status, body := chat(prompt.Lines, anchors)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func ollamaReply(anchor string) string {
	content := fmt.Sprintf(`{"findings":[{"anchor":%q,"comment":"Fixture.","redFlag":false}]}`, anchor)
	return fmt.Sprintf(`{"model":"test:latest","done":true,"done_reason":"stop","message":{"role":"assistant","content":%q}}`, content)
}

func TestOllamaRetry(t *testing.T) {
	t.Parallel()
	const patch = "@@ -5,2 +5,2 @@\n context\n-old\n+new\n@@ -42 +42 @@\n-old2\n+new2\n"
	change := review.Change{Path: "vendor/example.org/dep/a.go", Status: "M"}
	view := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	opts := Options{Provider: "ollama", Model: "test"}
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%v", invalid), func(t *testing.T) {
			var seen []string
			rejected := 0
			client := ollamaTestClient(t, func(lines []localLine, anchors []string) (int, string) {
				if len(anchors) > 2 {
					rejected++
					return 400, `{"error":"the prompt is longer than the context length currently available to the model"}`
				}
				seen = append(seen, anchors...)
				if invalid && !slices.Contains(anchors, "old:6") {
					return 200, ollamaReply("old:6") // Valid in this file, absent from this excerpt.
				}
				return 200, ollamaReply(anchors[0])
			})
			notes, model, err := client.ReviewFile(t.Context(), "", opts, change, view, nil)
			if invalid {
				if err == nil || !strings.Contains(err.Error(), "outside the supplied excerpt") || len(notes) != 0 {
					t.Fatalf("invalid anchor returned notes=%v, err=%v", notes, err)
				}
				return
			}
			if err != nil || model != "test:latest" || rejected == 0 || !slices.Equal(seen, []string{"old:6", "new:6", "old:42", "new:42"}) {
				t.Fatalf("anchors=%v, model=%s, rejected=%d, error=%v", seen, model, rejected, err)
			}
			if len(notes) < 2 || !notes[0].Old || notes[0].Start != 6 || notes[0].End != 6 || notes[len(notes)-1].Start != 42 {
				t.Fatalf("incorrect line mapping: %+v", notes)
			}
		})
	}
}

func TestOllamaIncomplete(t *testing.T) {
	t.Parallel()
	const patch = "@@ -0,0 +1 @@\n+hello\n"
	change := review.Change{Path: "vendor/example.org/dep/a.go", Status: "A"}
	view := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{400, `{"error":"private input exceeds the context length"}`, "context window"},
		{200, `{"done":false,"message":{"content":"private"}}`, "incomplete"},
		{200, `{"done":true,"done_reason":"length","message":{"content":"private"}}`, "truncated"},
	} {
		client := ollamaTestClient(t, func([]localLine, []string) (int, string) { return tc.status, tc.body })
		notes, _, err := client.ReviewFile(t.Context(), "", Options{Provider: "local", Model: "test"}, change, view, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private") || len(notes) != 0 {
			t.Errorf("notes=%v, error=%v, want %q", notes, err, tc.want)
		}
		if tc.status == 400 && !errors.Is(err, errLocalContext) {
			t.Errorf("expected a context window error, got %v", err)
		}
	}
}

func TestLMStudioExcerpts(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"a", strings.Repeat("<&", 16)} {
		t.Run(fmt.Sprintf("width=%d", len(line)), func(t *testing.T) {
			source := strings.Repeat(line+"\n", localLineLimit+1)
			change := review.Change{Path: "vendor/example.org/dep/a.go", Status: "="}
			view := review.View{Source: source, SourceID: review.PatchID(source)}
			var total, requests, promptBytes int
			client := &Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != "http://127.0.0.1:1234/v1/chat/completions" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				var req struct {
					Messages []struct{ Content string }
					Format   struct {
						JSONSchema struct {
							Schema json.RawMessage
						} `json:"json_schema"`
					} `json:"response_format"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
					t.Fatalf("invalid chat request: %v", err)
				}
				input := req.Messages[1].Content
				var prompt localExcerpt
				if err := json.Unmarshal([]byte(input), &prompt); err != nil || !prompt.Unchanged || len(prompt.Lines) == 0 ||
					len(prompt.Lines) > localLineLimit || len(input) > localInputLimit {
					t.Fatalf("invalid excerpt: %d bytes, %d lines, %v", len(input), len(prompt.Lines), err)
				}
				requests++
				promptBytes += len(input)
				for _, got := range prompt.Lines {
					total++
					if got != (localLine{fmt.Sprintf("new:%d", total), line}) {
						t.Fatalf("line %d = %v", total, got)
					}
				}
				want, _ := json.Marshal((&modelSelection{anchors: prompt.anchors()}).localSchema())
				if !bytes.Equal(req.Format.JSONSchema.Schema, want) {
					t.Fatal("wrong LM Studio schema")
				}
				content := fmt.Sprintf(`{"findings":[{"anchor":"new:%d","comment":"Fixture.","redFlag":false}]}`, total)
				reply := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, content)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
			})}
			opts := Options{Provider: "lmstudio", Model: "org/test"}
			b := client.NewBatch(opts.Provider)
			if _, err := b.Append(12, change, view, nil); err != nil {
				t.Fatal(err)
			}
			byFile, _, err := client.ReviewBatch(t.Context(), "", opts, b)
			if err != nil || requests < 2 || b.Requests() != requests || total != localLineLimit+1 || b.PromptBytes() != promptBytes {
				t.Fatalf("requests=%d, plannedReq=%d, lines=%d, planned=%d, sent=%d, error=%v", requests, b.Requests(), total, b.PromptBytes(), promptBytes, err)
			}
			notes := byFile[12]
			if len(notes) != requests || notes[len(notes)-1].End != total || notes[0].Source != view.SourceID {
				t.Fatalf("unchanged source notes: %+v", notes)
			}
		})
	}
}

func TestLocalContextFallback(t *testing.T) {
	t.Parallel()
	const patch = "@@ -0,0 +1 @@\n+package dep\n"
	view := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	opts := Options{Provider: "local", Model: "test"}
	calls := 0
	client := &Client{
		Env: Env{LocalURL: "http://localhost:9000"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"context_length_exceeded"}}`))}, nil
			}
			const reply = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[{\"anchor\":\"new:1\",\"comment\":\"Fixture.\",\"redFlag\":false}]}"}}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
		}),
	}
	b := client.NewBatch(opts.Provider)
	for id, path := range []string{"a.go", "b.go"} {
		change := review.Change{Path: "vendor/example.org/dep/" + path, Status: "A", Module: "example.org/dep"}
		if full, err := b.Append(id, change, view, nil); err != nil || full.Len() != 0 {
			t.Fatalf("batch append: %v, %d files", err, full.Len())
		}
	}
	notes, _, err := client.ReviewBatch(t.Context(), "", opts, b)
	if err != nil || calls != 3 || len(notes[0]) != 1 || len(notes[1]) != 1 || notes[0][0].Path != b.File(0).Change.Path || notes[1][0].Path != b.File(1).Change.Path {
		t.Fatalf("fallback after %d calls: notes=%v, error=%v", calls, notes, err)
	}
}

func TestExcerptCoordinatedFindingLimits(t *testing.T) {
	t.Parallel()
	makePatch := func(lines int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", lines)
		for i := 1; i <= lines; i++ {
			fmt.Fprintf(&b, "+line%d\n", i)
		}
		return b.String()
	}
	makeReply := func(model string, anchors []string, count int, redFlag bool) string {
		findings := make([]localFinding, 0, count)
		for i := range count {
			findings = append(findings, localFinding{
				Anchor:  anchors[i],
				Comment: fmt.Sprintf("Finding %d.", i+1),
				RedFlag: redFlag,
			})
		}
		content, _ := json.Marshal(struct {
			Findings []localFinding `json:"findings"`
		}{Findings: findings})
		return fmt.Sprintf(`{"model":%q,"done":true,"done_reason":"stop","message":{"role":"assistant","content":%q}}`, model, string(content))
	}

	// Two excerpts each returning 9 valid findings (18 total) must succeed and
	// preserve each excerpt's reported model attribution.
	patch2 := makePatch(localLineLimit + 10)
	change := review.Change{Path: "vendor/example.org/dep/a.go", Module: "example.org/dep", Status: "A"}
	view2 := review.View{Patch: patch2, PatchID: review.PatchID(patch2)}
	excerptIdx := 0
	client := ollamaTestClient(t, func(_ []localLine, anchors []string) (int, string) {
		excerptIdx++
		return 200, makeReply(fmt.Sprintf("model-%d", excerptIdx), anchors, 9, false)
	})
	notes, _, err := client.ReviewFile(t.Context(), "", Options{Provider: "ollama", Model: "test"}, change, view2, nil)
	if err != nil || len(notes) != 18 {
		t.Fatalf("two-excerpt 9+9 findings: len=%d, err=%v", len(notes), err)
	}
	if notes[0].Model != "model-1" || notes[9].Model != "model-2" {
		t.Fatalf("two-excerpt models = [%q, %q], want [model-1, model-2]", notes[0].Model, notes[9].Model)
	}

	// Five compliant excerpts returning 16 red flags each (80 total) must
	// retain all 80 validated findings without silently omitting any.
	patch5 := makePatch(4*localLineLimit + 20)
	view5 := review.View{Patch: patch5, PatchID: review.PatchID(patch5)}
	c := ollamaTestClient(t, func(_ []localLine, anchors []string) (int, string) {
		return 200, makeReply("test:latest", anchors, maxFindings, true)
	})
	got, _, err := c.ReviewFile(t.Context(), "", Options{Provider: "ollama", Model: "test"}, change, view5, nil)
	if err != nil || len(got) != 5*maxFindings {
		t.Fatalf("5x16 red-flag review: len=%d, want %d, err=%v", len(got), 5*maxFindings, err)
	}

	// A single excerpt violating the per-request 16-finding limit is still rejected.
	overClient := ollamaTestClient(t, func(_ []localLine, anchors []string) (int, string) {
		return 200, makeReply("test:latest", anchors, maxFindings+1, false)
	})
	if bad, _, err := overClient.ReviewFile(t.Context(), "", Options{Provider: "ollama", Model: "test"}, change, view2, nil); err == nil || len(bad) != 0 {
		t.Fatalf("single excerpt with 17 findings: len=%d, err=%v", len(bad), err)
	}

	// Multi-file batch fallback validation errors report batch rollback.
	const smallPatch = "@@ -0,0 +1 @@\n+package dep\n"
	smallView := review.View{Patch: smallPatch, PatchID: review.PatchID(smallPatch)}
	calls := 0
	batchClient := &Client{
		Env: Env{LocalURL: "http://localhost:9000"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"context_length_exceeded"}`))}, nil
			}
			if calls == 2 {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}]}`))}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[{\"anchor\":\"new:99\",\"comment\":\"Bad.\",\"redFlag\":false}]}"}}]}`))}, nil
		}),
	}
	b := batchClient.NewBatch("local")
	for id, path := range []string{"a.go", "b.go"} {
		c := review.Change{Path: "vendor/example.org/dep/" + path, Status: "A", Module: "example.org/dep"}
		if _, err := b.Append(id, c, smallView, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := batchClient.ReviewBatch(t.Context(), "", Options{Provider: "local", Model: "test"}, b); err == nil || !strings.Contains(err.Error(), "no findings from this batch were saved") {
		t.Fatalf("multi-file fallback validation error = %v, want batch rollback note", err)
	}
}

func TestExcerptAdaptiveChunking(t *testing.T) {
	t.Parallel()
	// Across multiple excerpts of one file, once excerpt 1 learns the server's
	// context budget, excerpt 2 starts within that budget without repeating rejections.
	var b strings.Builder
	lines := localLineLimit + 64
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", lines)
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&b, "+const line%03d = %q\n", i, strings.Repeat("x", 16))
	}
	patch := b.String()
	change := review.Change{Path: "vendor/example.org/dep/a.go", Module: "example.org/dep", Status: "A"}
	view := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	const limitBytes = 2500
	// Lines[0] is the hunk header, so the first 256 excerpt lines cover new:1..255
	// and the second excerpt begins at new:256 (localLineLimit).
	excerpt2Start := fmt.Sprintf("new:%d", localLineLimit)
	var rejected, succeeded int
	var seenExcerpt2 bool
	client := ollamaTestClient(t, func(got []localLine, anchors []string) (int, string) {
		ex := localExcerpt{Path: "example.org/dep/a.go", Lines: got}
		if len(anchors) > 0 && anchors[0] == excerpt2Start {
			seenExcerpt2 = true
		}
		if len(ex.prompt()) > limitBytes {
			rejected++
			if seenExcerpt2 {
				t.Errorf("excerpt 2 repeated oversized request (%d bytes)", len(ex.prompt()))
			}
			return 400, `{"error":"prompt is longer than the context length"}`
		}
		succeeded++
		return 200, `{"model":"test:latest","done":true,"done_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}`
	})
	if _, _, err := client.ReviewFile(t.Context(), "", Options{Provider: "ollama", Model: "test"}, change, view, nil); err != nil {
		t.Fatal(err)
	}
	if rejected == 0 || !seenExcerpt2 || succeeded < 3 {
		t.Fatalf("adaptive chunking: rejected=%d succeeded=%d seenExcerpt2=%v", rejected, succeeded, seenExcerpt2)
	}

	// Single-file context fallback on a custom local server immediately splits
	// the file instead of re-sending all lines on the first excerpt request.
	var sb strings.Builder
	sb.WriteString("@@ -0,0 +1,20 @@\n")
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&sb, "+const item%02d = %q\n", i, strings.Repeat("y", 20))
	}
	smallPatch := sb.String()
	smallView := review.View{Patch: smallPatch, PatchID: review.PatchID(smallPatch)}
	var requests []int
	localClient := &Client{
		Env: Env{LocalURL: "http://127.0.0.1:9000/v1"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct {
				Messages []struct{ Content string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			requests = append(requests, len(req.Messages[1].Content))
			if len(requests) == 1 {
				return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Context size has been exceeded."}}`))}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}]}`))}, nil
		}),
	}
	if _, _, err := localClient.ReviewFile(t.Context(), "", Options{Provider: "local", Model: "test"}, change, smallView, nil); err != nil {
		t.Fatal(err)
	}
	if len(requests) < 3 || requests[1] >= requests[0] {
		t.Fatalf("single-file fallback did not split immediately: request sizes = %v", requests)
	}

	// An early long line in a 255-line excerpt must not leave the remaining
	// short lines pinned at 2 lines per request.
	var mixed strings.Builder
	mixed.WriteString("@@ -0,0 +1,255 @@\n")
	fmt.Fprintf(&mixed, "+const big = %q\n", strings.Repeat("z", 3800))
	for i := 2; i <= 255; i++ {
		fmt.Fprintf(&mixed, "+var v%d = %d\n", i, i)
	}
	mixedPatch := mixed.String()
	mixedView := review.View{Patch: mixedPatch, PatchID: review.PatchID(mixedPatch)}
	mixedRequests := 0
	mixedClient := ollamaTestClient(t, func(got []localLine, _ []string) (int, string) {
		mixedRequests++
		ex := localExcerpt{Path: "example.org/dep/a.go", Lines: got}
		if len(ex.prompt()) > 4000 {
			return 400, `{"error":"prompt is longer than the context length"}`
		}
		return 200, `{"model":"test:latest","done":true,"done_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}`
	})
	if _, _, err := mixedClient.ReviewFile(t.Context(), "", Options{Provider: "ollama", Model: "test"}, change, mixedView, nil); err != nil {
		t.Fatal(err)
	}
	if mixedRequests > 20 {
		t.Fatalf("255-line mixed file took %d requests, expected adaptive re-packing within <=20", mixedRequests)
	}
}
