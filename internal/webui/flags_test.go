package webui

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestFollowUpFlags(t *testing.T) {
	dir, userDir := testrepo.New(t), t.TempDir()
	const dep = "example.org/dep"
	const path = "vendor/" + dep + "/env.go"
	const old = "old\n" + "\n\n\n\n\n\n" + "last\n"
	const work = "\tnew\u202e\n" + "\n\n\n\n\n\n" + "last\n"
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n")
	testrepo.Write(t, dir, path, old)
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, path, work)
	open := func(base, module string) (*webAPI, *http.ServeMux) {
		t.Helper()
		r, err := openFixture(t, dir, base, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		api := newWebAPI(t.Context(), r, base, module)
		api.checklist.userDir = userDir
		mux := http.NewServeMux()
		api.routes(mux)
		return api, mux
	}
	view := func(mux *http.ServeMux) webView {
		t.Helper()
		var v webView
		webRequest(t, mux, "/api/file?id=0", nil, 200, &v)
		return v
	}
	queue := func(mux *http.ServeMux) []webFlag {
		t.Helper()
		var response struct{ Flags []webFlag }
		webRequest(t, mux, "/api/flags", nil, 200, &response)
		if response.Flags == nil {
			t.Fatal("expected a flags array")
		}
		return response.Flags
	}
	set := func(mux *http.ServeMux, anchor flagAnchor, present bool, status int) {
		t.Helper()
		body := struct {
			flagAnchor
			File    int  `json:"file"`
			Flagged bool `json:"flagged"`
		}{anchor, 0, present}
		webRequest(t, mux, "/api/flags", body, status, nil)
	}
	api, mux := open(base, dep)
	v := view(mux)
	removed := flagAnchor{PatchID: v.PatchID, Old: true, Line: 1}
	added := flagAnchor{PatchID: v.PatchID, Line: 1}
	outside := flagAnchor{SourceID: v.SourceID, Line: 8}
	set(mux, added, false, 200)
	if len(queue(mux)) != 0 {
		t.Fatal("expected empty queue")
	}
	if _, err := os.Stat(filepath.Join(userDir, "vendorseal")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading or clearing absent state created the flags directory: %v", err)
	}
	for _, a := range []flagAnchor{removed, added, outside, added} {
		set(mux, a, true, 200)
	}
	expected := []webFlag{
		{flagAnchor: removed, Excerpt: "old", Row: excerptLine{1, 0, "del", "old", 1, 1, 1}},
		{flagAnchor: added, Excerpt: "new⟦U+202E⟧", Row: excerptLine{0, 1, "add", "\tnew⟦U+202E⟧", 2, 1, 0}},
		{flagAnchor: outside, Excerpt: "last", Row: excerptLine{0, 8, "source", "last", 8, 0, 0}},
	}
	if got := queue(mux); !slices.Equal(got, expected) {
		t.Fatalf("queue = %+v, want %+v", got, expected)
	}
	if got := view(mux).Flags; !slices.Equal(got, expected) {
		t.Fatalf("file flags = %+v, want %+v", got, expected)
	}
	if _, err := os.Stat(filepath.Join(dir, ".vendorseal")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("flagging wrote to the project notebook: %v", err)
	}
	if marks, err := api.checklist.load(); err != nil || len(marks) > 0 {
		t.Fatalf("flags affected Reviewed marks: %v, %v", marks, err)
	}
	set(mux, flagAnchor{SourceID: v.SourceID, Old: true, Line: 1}, true, 422)
	set(mux, flagAnchor{SourceID: v.SourceID, Line: 9}, true, 422)
	set(mux, flagAnchor{PatchID: v.PatchID, Line: 8}, true, 422)
	set(mux, flagAnchor{PatchID: v.PatchID, SourceID: v.SourceID, Line: 1}, true, 400)
	set(mux, flagAnchor{PatchID: v.SourceID, Line: 1}, true, 409)
	webRequest(t, mux, "/api/flags", map[string]any{"file": 0, "line": 1, "sourceID": v.SourceID}, 400, nil)
	api.files[0].GeneratedManifest = true
	set(mux, added, true, 400)
	if got := queue(mux); len(got) != 0 {
		t.Fatalf("generated manifest returned flags: %+v", got)
	}
	api.files[0].GeneratedManifest = false
	_, scoped := open(base, "another.example/module")
	if got := queue(scoped); len(got) != 0 {
		t.Fatalf("flags from outside module scope: %+v", got)
	}
	_, resumed := open(base, dep)
	if got := queue(resumed); !slices.Equal(got, expected) {
		t.Fatalf("reopened queue = %+v", got)
	}
	set(resumed, removed, false, 200)
	set(resumed, removed, false, 200)
	if got := queue(mux); !slices.Equal(got, expected[1:]) {
		t.Fatalf("cleared flag affected another anchor: %+v", got)
	}
	newBase := testrepo.Tree(t, dir)
	_, againstWork := open(newBase, dep)
	if got := queue(againstWork); !slices.Equal(got, expected[2:]) {
		t.Fatalf("only the full-source flag should survive a different diff: %+v", got)
	}
	testrepo.Write(t, dir, path, "replaced\n")
	set(mux, added, true, 409)
	set(mux, outside, false, 409)
	var skipped struct {
		Flags   []webFlag
		Warning string
	}
	webRequest(t, mux, "/api/flags", nil, 200, &skipped)
	if len(skipped.Flags) != 0 || !strings.Contains(skipped.Warning, "Reopen") {
		t.Fatalf("changed file should be skipped with a warning: %+v", skipped)
	}
	_, changed := open(base, dep)
	if got := queue(changed); len(got) != 0 {
		t.Fatalf("flags attached to changed source or patch: %+v", got)
	}
}

func TestFlagOnDeletedSource(t *testing.T) {
	c := review.Change{Status: "D"}
	v := review.View{Source: "a\n\n", SourceID: review.PatchID("a\n\n")}
	anchor := flagAnchor{SourceID: v.SourceID, Old: true, Line: 2}
	want := webFlag{flagAnchor: anchor, File: 3, Context: "a", Row: excerptLine{2, 0, "source", "", 2, 0, 0}}
	if got := flagsInView(t.Context(), 3, c, v, []flagAnchor{anchor}); !slices.Equal(got, []webFlag{want}) {
		t.Fatalf("flag on empty last line of deleted source = %+v", got)
	}
}

func TestFlagContext(t *testing.T) {
	patch := "@@ -7,2 +9,2 @@\n-\t旧,\n-},\n+\t新\u202e,\n+},\n@@ -30 +40 @@\n-}\n+}\n"
	long := strings.Repeat("x", 239) + "界"
	source := long + "\n);\n\n},\n\n"
	v := review.View{Patch: patch, Source: source, PatchID: review.PatchID(patch), SourceID: review.PatchID(source)}
	flags := []flagAnchor{
		{PatchID: v.PatchID, Old: true, Line: 8},
		{PatchID: v.PatchID, Line: 10},
		{PatchID: v.PatchID, Old: true, Line: 30},
		{PatchID: v.PatchID, Line: 40},
		{SourceID: v.SourceID, Line: 4},
		{SourceID: v.SourceID, Line: 5},
	}
	want := []webFlag{
		{flagAnchor: flags[0], Excerpt: "},", Context: "旧,", Row: excerptLine{8, 0, "del", "},", 2, 1, 9}},
		{flagAnchor: flags[1], Excerpt: "},", Context: "新⟦U+202E⟧,", Row: excerptLine{0, 10, "add", "},", 4, 1, 0}},
		{flagAnchor: flags[2], Excerpt: "}", Row: excerptLine{30, 0, "del", "}", 5, 2, 40}},
		{flagAnchor: flags[3], Excerpt: "}", Row: excerptLine{0, 40, "add", "}", 6, 2, 0}},
		{flagAnchor: flags[4], Excerpt: "},", Context: strings.Repeat("x", 239) + "…", Row: excerptLine{0, 4, "source", "},", 4, 0, 0}},
		{flagAnchor: flags[5], Row: excerptLine{0, 5, "source", "", 5, 0, 0}},
	}
	if got := flagsInView(t.Context(), 0, review.Change{Status: "M"}, v, flags); !slices.Equal(got, want) {
		t.Errorf("flagsInView() = %+v, want %+v", got, want)
	}
}

func TestFlagsAndNotesShareDiffRows(t *testing.T) {
	v := review.View{
		PatchID: "diff", SourceID: "file",
		Patch:  "@@ -1 +1,2 @@\n a\n+b\n@@ -3 +4 @@\n \tcall()\n",
		Source: "a\nb\ngap\n\tcall()\n",
	}
	anchors := []flagAnchor{
		{PatchID: v.PatchID, Old: true, Line: 3},
		{PatchID: v.PatchID, Line: 4},
		{SourceID: v.SourceID, Line: 4},
	}
	flags := flagsInView(t.Context(), 0, review.Change{Status: "M"}, v, anchors)
	if len(flags) != len(anchors) {
		t.Fatalf("got %d flags, want %d", len(flags), len(anchors))
	}
	want := excerptLine{3, 4, "context", "\tcall()", 3, 2, 0}
	source := excerptLine{0, 4, "source", "\tcall()", 4, 0, 0}
	if flags[0].Row != want || flags[1].Row != want || flags[2].Row != source {
		t.Fatalf("flags on both sides of context and full source: %+v", flags)
	}
	for _, flag := range flags {
		n := review.Note{Source: flag.SourceID, Patch: flag.PatchID, Old: flag.Old, Start: flag.Line, End: flag.Line}
		if !slices.Equal(excerptForNote(t, v, n), []excerptLine{flag.Row}) {
			t.Errorf("note and flag at %+v should share row %+v", flag.flagAnchor, flag.Row)
		}
	}
}
