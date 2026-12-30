package review

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestParseRange(t *testing.T) {
	t.Parallel()
	valid := []struct {
		spec string
		want RangeSpec
	}{
		{"main..feature", RangeSpec{Base: "main", Target: "feature"}},
		{"main...feature", RangeSpec{Base: "main", Target: "feature", MergeBase: true}},
		{"HEAD~1..HEAD", RangeSpec{Base: "HEAD~1", Target: "HEAD"}},
		{"v1.2.0..v1.3.0", RangeSpec{Base: "v1.2.0", Target: "v1.3.0"}},
		{"a82dc71^..a82dc71", RangeSpec{Base: "a82dc71^", Target: "a82dc71"}},
		{"origin/main...HEAD", RangeSpec{Base: "origin/main", Target: "HEAD", MergeBase: true}},
		{"origin/main...feature/oauth", RangeSpec{Base: "origin/main", Target: "feature/oauth", MergeBase: true}},
	}
	for _, tc := range valid {
		got, err := ParseRange(tc.spec)
		if err != nil {
			t.Errorf("ParseRange(%q): unexpected error: %v", tc.spec, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseRange(%q) = %+v, want %+v", tc.spec, got, tc.want)
		}
	}
	invalid := []string{
		"",
		"main",
		"..",
		"...",
		"main..",
		"..feature",
		"main...",
		"...feature",
		"main....feature",
		"a..b..c",
		"a...b..c",
		"a..b...c",
		" main..feature",
		"main..feature ",
		"main.. feature",
		"main ..feature",
		"main...feature..",
		"main..feature...",
	}
	for _, spec := range invalid {
		if got, err := ParseRange(spec); err == nil {
			t.Errorf("ParseRange(%q) = %+v, want error", spec, got)
		}
	}
}

func commitAll(t *testing.T, dir, msg string) string {
	t.Helper()
	testrepo.Git(t, dir, "add", "-A")
	testrepo.Git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-q", "-m", msg)
	return testrepo.Git(t, dir, "rev-parse", "HEAD")
}

func TestRangeDirectAndMergeBase(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/a v1.0.0\n## explicit\nexample.org/a\n# example.org/b v1.0.0\n## explicit\nexample.org/b\n")
	testrepo.Write(t, dir, "vendor/example.org/a/a.go", "package a\nconst V = 1\n")
	testrepo.Write(t, dir, "vendor/example.org/b/b.go", "package b\nconst V = 1\n")
	baseCommit := commitAll(t, dir, "base")
	testrepo.Git(t, dir, "branch", "-M", "main")

	// Diverge feature branch from baseCommit.
	testrepo.Git(t, dir, "checkout", "-q", "-b", "feature")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/a v1.1.0\n## explicit\nexample.org/a\n# example.org/b v1.0.0\n## explicit\nexample.org/b\n")
	testrepo.Write(t, dir, "vendor/example.org/a/a.go", "package a\nconst V = 2\n")
	featCommit := commitAll(t, dir, "feature update a")

	// Advance main with a different dependency change.
	testrepo.Git(t, dir, "checkout", "-q", "main")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/a v1.0.0\n## explicit\nexample.org/a\n# example.org/b v1.1.0\n## explicit\nexample.org/b\n")
	testrepo.Write(t, dir, "vendor/example.org/b/b.go", "package b\nconst V = 2\n")
	mainCommit := commitAll(t, dir, "main update b")

	// Direct two-dot range sees both a (1->2) and b (2->1).
	direct, err := Open(t.Context(), dir, Options{Range: "main..feature", IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	if got := direct.Comparison(); got != (Comparison{
		Range: "main..feature", Base: "main", Target: "feature", MergeBase: false,
		BaseCommit: mainCommit, TargetCommit: featCommit,
	}) {
		t.Fatalf("direct comparison = %+v", got)
	}
	var directPaths []string
	for _, c := range direct.Changes {
		directPaths = append(directPaths, c.Path)
	}
	if len(directPaths) != 3 { // a.go, b.go, modules.txt
		t.Fatalf("main..feature changes = %v, want a.go, b.go, and modules.txt", directPaths)
	}

	// Three-dot merge-base range sees only feature's change to a (and modules.txt), not b.
	pr, err := Open(t.Context(), dir, Options{Range: "main...feature", IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	if got := pr.Comparison(); got != (Comparison{
		Range: "main...feature", Base: "main", Target: "feature", MergeBase: true,
		BaseCommit: baseCommit, TargetCommit: featCommit,
	}) {
		t.Fatalf("merge-base comparison = %+v", got)
	}
	var prPaths []string
	for _, c := range pr.Changes {
		prPaths = append(prPaths, c.Path)
	}
	for _, p := range prPaths {
		if strings.Contains(p, "example.org/b/") {
			t.Fatalf("main...feature unexpectedly included main-only change %q (all=%v)", p, prPaths)
		}
	}
	counts, err := pr.CountLines(t.Context(), pr.Changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) != len(pr.Changes) {
		t.Fatalf("CountLines len = %d, want %d", len(counts), len(pr.Changes))
	}
	for i, c := range pr.Changes {
		if c.Path == "vendor/example.org/a/a.go" {
			if counts[i] != (LineCounts{Added: 1, Deleted: 1}) {
				t.Errorf("a.go line counts = %+v, want {1 1}", counts[i])
			}
			v, err := pr.CachedFile(t.Context(), c)
			if err != nil || !strings.Contains(v.Patch, "-const V = 1") || !strings.Contains(v.Patch, "+const V = 2") {
				t.Fatalf("a.go view = %+v, err=%v", v, err)
			}
		}
	}

	// Base and Range together must be rejected.
	if _, err := Open(t.Context(), dir, Options{Base: "main", Range: "main..feature", Env: testEnv()}); err == nil {
		t.Fatal("expected error when both Base and Range are set")
	}
}

func TestRangeMergeBaseErrors(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	commitAll(t, dir, "initial")
	testrepo.Git(t, dir, "branch", "-M", "main")

	// 1. Unrelated orphan branch -> no common ancestor.
	testrepo.Git(t, dir, "checkout", "-q", "--orphan", "orphan")
	testrepo.Write(t, dir, "vendor/other.go", "package other\n")
	commitAll(t, dir, "orphan")
	if _, err := Open(t.Context(), dir, Options{Range: "main...orphan", Env: testEnv()}); err == nil ||
		!strings.Contains(err.Error(), "no common ancestor") || !strings.Contains(err.Error(), "main..orphan") {
		t.Fatalf("unrelated merge-base error = %v, want actionable message", err)
	}

	// 2. Criss-cross merge -> multiple equally valid merge bases.
	testrepo.Git(t, dir, "checkout", "-q", "main")
	testrepo.Git(t, dir, "checkout", "-q", "-b", "branch-a")
	testrepo.Write(t, dir, "a.txt", "a1\n")
	a1 := commitAll(t, dir, "a1")

	testrepo.Git(t, dir, "checkout", "-q", "main")
	testrepo.Git(t, dir, "checkout", "-q", "-b", "branch-b")
	testrepo.Write(t, dir, "b.txt", "b1\n")
	b1 := commitAll(t, dir, "b1")

	testrepo.Git(t, dir, "checkout", "-q", "branch-a")
	testrepo.Git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "merge", "-q", "--no-edit", b1)

	testrepo.Git(t, dir, "checkout", "-q", "branch-b")
	testrepo.Git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "merge", "-q", "--no-edit", a1)

	if _, err := Open(t.Context(), dir, Options{Range: "branch-a...branch-b", Env: testEnv()}); err == nil ||
		!strings.Contains(err.Error(), "multiple merge bases") || !strings.Contains(err.Error(), "..") {
		t.Fatalf("criss-cross merge-base error = %v, want actionable multiple-merge-bases message", err)
	}

	// 3. Missing ref in range.
	if _, err := Open(t.Context(), dir, Options{Range: "main..does-not-exist", Env: testEnv()}); err == nil {
		t.Fatal("expected error for missing ref")
	}
}

func TestRangeWorkingTreeIsolation(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire example.org/dep v1.0.0\n")
	testrepo.Write(t, dir, "main.go", "package main\nimport _ \"example.org/dep\"\nfunc main() {}\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit; go 1.23\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst Version = 1\n")
	c1 := commitAll(t, dir, "v1")
	testrepo.Git(t, dir, "branch", "-M", "main")

	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire example.org/dep v1.1.0\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.1.0\n## explicit; go 1.23\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst Version = 2\n")
	c2 := commitAll(t, dir, "v2")

	type snapshotResult struct {
		project    string
		changes    []string
		patch      string
		counts     []LineCounts
		reqs       map[string]Requirement
		workDigest [32]byte
		baseDigest [32]byte
		importPath []string
	}
	capture := func() snapshotResult {
		t.Helper()
		r, err := Open(t.Context(), dir, Options{Range: c1 + ".." + c2, IncludeUnchanged: true, Env: testEnv()})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var res snapshotResult
		res.project = r.ProjectName(t.Context())
		for _, c := range r.Changes {
			res.changes = append(res.changes, c.Status+":"+c.Path+":"+c.OldVersion+"->"+c.NewVersion)
			if err := r.Validate(c); err != nil {
				t.Fatalf("Validate(%s): %v", c.Path, err)
			}
			if c.Path == "vendor/example.org/dep/dep.go" {
				v, err := r.CachedFile(t.Context(), c)
				if err != nil {
					t.Fatal(err)
				}
				res.patch = v.Patch
			}
		}
		res.counts, err = r.CountLines(t.Context(), r.Changes)
		if err != nil {
			t.Fatal(err)
		}
		res.reqs, err = r.Requirements(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		workStage, err := r.StageWorking(t.Context(), t.TempDir(), Target{})
		if err != nil {
			t.Fatal(err)
		}
		res.workDigest, err = workStage.SourceDigest(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		paths, err := workStage.ImportPaths(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		res.importPath = paths["example.org/dep"].Packages
		baseStage, err := r.StageBase(t.Context(), t.TempDir(), Target{})
		if err != nil {
			t.Fatal(err)
		}
		res.baseDigest, err = baseStage.SourceDigest(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	before := capture()

	// Switch to another branch and heavily mutate the working tree.
	testrepo.Git(t, dir, "checkout", "-q", "-b", "dirty-branch")
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse ./other\n")
	testrepo.Write(t, dir, "other/go.mod", "module example.org/other\n\ngo 1.23\n")
	testrepo.Write(t, dir, "go.mod", "module example.org/mutated\n\ngo 1.23\n\nrequire example.org/evil v9.9.9\n")
	testrepo.Write(t, dir, "main.go", "package main\nfunc main() { panic(\"dirty\") }\n")
	if err := os.Remove(filepath.Join(dir, "vendor/example.org/dep/dep.go")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, "vendor/example.org/evil/evil.go", "package evil\n")

	after := capture()

	if before.project != after.project || before.project != "example.org/app" {
		t.Errorf("project changed: before=%q after=%q", before.project, after.project)
	}
	if strings.Join(before.changes, "\n") != strings.Join(after.changes, "\n") {
		t.Errorf("changes differ:\nbefore: %v\nafter:  %v", before.changes, after.changes)
	}
	if before.patch != after.patch {
		t.Errorf("patch differs:\nbefore:\n%s\nafter:\n%s", before.patch, after.patch)
	}
	if len(before.counts) != len(after.counts) || before.counts[0] != after.counts[0] {
		t.Errorf("line counts differ: before=%+v after=%+v", before.counts, after.counts)
	}
	if before.reqs["example.org/dep"] != after.reqs["example.org/dep"] || after.reqs["example.org/evil"] != (Requirement{}) {
		t.Errorf("requirements leaked working tree: before=%+v after=%+v", before.reqs, after.reqs)
	}
	if before.workDigest != after.workDigest {
		t.Errorf("working stage digest changed despite immutable range")
	}
	if before.baseDigest != after.baseDigest {
		t.Errorf("base stage digest changed despite immutable range")
	}
	if strings.Join(before.importPath, " -> ") != strings.Join(after.importPath, " -> ") || len(after.importPath) == 0 {
		t.Errorf("import paths differ: before=%v after=%v", before.importPath, after.importPath)
	}
}

func TestRangeProjectDiscoveryAndGeneratedSnapshots(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	// Workspace in committed revisions with member svc and standalone tool outside workspace.
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse ./svc\n")
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n\nrequire example.org/localdep v0.0.0\n\nreplace example.org/localdep => ../localdep\n")
	testrepo.Write(t, dir, "svc/cmd/main.go", "package main\nimport _ \"example.org/localdep\"\nfunc main() {}\n")
	testrepo.Write(t, dir, "localdep/go.mod", "module example.org/localdep\n\ngo 1.23\n")
	testrepo.Write(t, dir, "localdep/dep.go", "package localdep\nconst X = 1\n")
	c1 := commitAll(t, dir, "c1")

	testrepo.Write(t, dir, "localdep/dep.go", "package localdep\nconst X = 2\n")
	c2 := commitAll(t, dir, "c2")

	// Remove go.work in working tree so only the pinned revisions contain it.
	if err := os.Remove(filepath.Join(dir, "go.work")); err != nil {
		t.Fatal(err)
	}

	r, err := Open(t.Context(), filepath.Join(dir, "svc", "cmd"), Options{Range: c1 + ".." + c2, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	wantRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.Dir != wantRoot {
		t.Fatalf("discovered root = %q, want workspace root %q", r.Dir, wantRoot)
	}
	baseIn, workIn := r.SourceInputs()
	if baseIn != "go.work" || workIn != "go.work" {
		t.Fatalf("source inputs = (%q, %q), want (go.work, go.work)", baseIn, workIn)
	}
	var found bool
	for _, c := range r.Changes {
		if c.Path == "vendor/example.org/localdep/dep.go" {
			found = true
			v, err := r.CachedFile(t.Context(), c)
			if err != nil || !strings.Contains(v.Patch, "-const X = 1") || !strings.Contains(v.Patch, "+const X = 2") {
				t.Fatalf("generated range patch = %+v, err=%v", v, err)
			}
		}
	}
	if !found {
		t.Fatalf("missing changed localdep file in generated workspace range: %+v", r.Changes)
	}

	// Conversely, an uncommitted go.work on disk must not hijack a range whose
	// commits have no go.work.
	solo := testrepo.New(t)
	testrepo.Write(t, solo, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n")
	testrepo.Write(t, solo, "svc/vendor/modules.txt", "# example.org/lib v1.0.0\n## explicit\nexample.org/lib\n")
	testrepo.Write(t, solo, "svc/vendor/example.org/lib/lib.go", "package lib\nconst V = 1\n")
	s1 := commitAll(t, solo, "s1")
	testrepo.Write(t, solo, "svc/vendor/example.org/lib/lib.go", "package lib\nconst V = 2\n")
	s2 := commitAll(t, solo, "s2")
	testrepo.Write(t, solo, "go.work", "go 1.23\nuse ./svc\n")
	testrepo.Write(t, solo, "vendor/modules.txt", "# example.org/wrong v1.0.0\n## explicit\nexample.org/wrong\n")
	testrepo.Write(t, solo, "vendor/example.org/wrong/w.go", "package wrong\n")
	sr, err := Open(t.Context(), filepath.Join(solo, "svc"), Options{Range: s1 + ".." + s2, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close()
	wantSvc, err := filepath.EvalSymlinks(filepath.Join(solo, "svc"))
	if err != nil {
		t.Fatal(err)
	}
	if sr.Dir != wantSvc || len(sr.Changes) != 1 || sr.Changes[0].Path != "vendor/example.org/lib/lib.go" {
		t.Fatalf("uncommitted go.work leaked into range discovery: dir=%q changes=%+v", sr.Dir, sr.Changes)
	}
}

func TestRangeWorkspaceTransition(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	// Base: workspace at "." uses ./svc and holds vendor/ with dep v1.
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse ./svc\n")
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n\nrequire example.org/dep v1.0.0\n")
	testrepo.Write(t, dir, "svc/main.go", "package main\nimport _ \"example.org/dep\"\nfunc main() {}\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "## workspace\n# example.org/dep v1.0.0\n## explicit; go 1.23\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst Version = 1\n")
	withWork := commitAll(t, dir, "workspace v1")

	// Target: remove go.work and root vendor/; ./svc becomes standalone with dep v2.
	if err := os.Remove(filepath.Join(dir, "go.work")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "vendor")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, "svc/go.mod", "module example.org/svc\n\ngo 1.23\n\nrequire example.org/dep v1.1.0\n")
	testrepo.Write(t, dir, "svc/vendor/modules.txt", "# example.org/dep v1.1.0\n## explicit; go 1.23\nexample.org/dep\n")
	testrepo.Write(t, dir, "svc/vendor/example.org/dep/dep.go", "package dep\nconst Version = 2\n")
	standalone := commitAll(t, dir, "standalone v2")

	svcDir := filepath.Join(dir, "svc")
	wantSvc, err := filepath.EvalSymlinks(svcDir)
	if err != nil {
		t.Fatal(err)
	}
	wantRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Removing go.work must compare workspace dep v1 against standalone dep v2 (not delete dep).
	r, err := Open(t.Context(), svcDir, Options{Range: withWork + ".." + standalone, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Dir != wantSvc || r.ProjectName(t.Context()) != "example.org/svc" {
		t.Fatalf("removed-workspace project = (%q, %q), want (%q, example.org/svc)", r.Dir, r.ProjectName(t.Context()), wantSvc)
	}
	var found bool
	for _, c := range r.Changes {
		if c.Path != "vendor/example.org/dep/dep.go" {
			continue
		}
		found = true
		if c.Status != "M" || c.OldVersion != "v1.0.0" || c.NewVersion != "v1.1.0" {
			t.Fatalf("dep.go change = %+v, want M v1.0.0->v1.1.0", c)
		}
		v, err := r.CachedFile(t.Context(), c)
		if err != nil || !strings.Contains(v.Patch, "-const Version = 1") || !strings.Contains(v.Patch, "+const Version = 2") {
			t.Fatalf("dep.go patch = %q, err=%v", v.Patch, err)
		}
	}
	if !found {
		t.Fatalf("dep.go missing from workspace->standalone changes: %+v", r.Changes)
	}
	for _, baseSide := range []bool{true, false} {
		reqs, err := r.Requirements(t.Context(), baseSide)
		if err != nil || reqs["example.org/dep"].Line == 0 {
			t.Fatalf("Requirements(base=%t) = %+v, err=%v", baseSide, reqs, err)
		}
	}
	for _, stage := range []func() (*ScanProject, error){
		func() (*ScanProject, error) { return r.StageBase(t.Context(), t.TempDir(), Target{}) },
		func() (*ScanProject, error) { return r.StageWorking(t.Context(), t.TempDir(), Target{}) },
	} {
		p, err := stage()
		if err != nil {
			t.Fatal(err)
		}
		paths, err := p.ImportPaths(t.Context())
		if err != nil || len(paths["example.org/dep"].Packages) == 0 {
			t.Fatalf("ImportPaths = %+v, err=%v", paths, err)
		}
	}

	// Reverse direction (adding go.work) also pairs standalone v2 against workspace v1.
	rev, err := Open(t.Context(), svcDir, Options{Range: standalone + ".." + withWork, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer rev.Close()
	if rev.Dir != wantRoot {
		t.Fatalf("added-workspace root = %q, want %q", rev.Dir, wantRoot)
	}
	found = false
	for _, c := range rev.Changes {
		if c.Path == "vendor/example.org/dep/dep.go" {
			found = true
			if c.Status != "M" || c.OldVersion != "v1.1.0" || c.NewVersion != "v1.0.0" {
				t.Fatalf("reverse dep.go change = %+v, want M v1.1.0->v1.0.0", c)
			}
		}
	}
	if !found {
		t.Fatalf("dep.go missing from standalone->workspace changes: %+v", rev.Changes)
	}
}

func TestResolveTreeAtomicOnMovingRef(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\nconst V = 1\n")
	c1 := commitAll(t, dir, "c1")
	t1 := testrepo.Git(t, dir, "rev-parse", c1+"^{tree}")
	testrepo.Git(t, dir, "branch", "-M", "moving")

	testrepo.Write(t, dir, "vendor/dep.go", "package dep\nconst V = 2\n")
	c2 := commitAll(t, dir, "c2")
	// Reset moving back to c1 so c2 is ready to advance to during resolution.
	testrepo.Git(t, dir, "update-ref", "refs/heads/moving", c1)

	git, repo, _, err := repoLocation(t.Context(), dir, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	// Bare tree object hashes must still resolve with an empty commit hash.
	gotTree, gotCommit, err := git.resolveTree(t.Context(), repo, t1, false)
	if err != nil || gotTree != t1 || gotCommit != "" {
		t.Fatalf("bare tree resolveTree = (%q, %q, %v), want (%q, \"\", nil)", gotTree, gotCommit, err, t1)
	}
	if runtime.GOOS == "windows" {
		t.Skip("moving-ref wrapper script uses POSIX sh")
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "moved")
	wrapper := filepath.Join(bin, "git-shim")
	script := "#!/bin/sh\nset -eu\n" +
		"out=$(\"" + git.binary + "\" \"$@\")\n" +
		"if [ ! -e \"" + marker + "\" ]; then\n" +
		"  : > \"" + marker + "\"\n" +
		"  \"" + git.binary + "\" -C \"" + repo + "\" update-ref refs/heads/moving \"" + c2 + "\"\n" +
		"fi\n" +
		"printf '%s\\n' \"$out\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	shim := git
	shim.binary = wrapper
	tree, commit, err := shim.resolveTree(t.Context(), repo, "moving", false)
	if err != nil {
		t.Fatal(err)
	}
	if commit != c1 || tree != t1 {
		t.Fatalf("moving branch mismatched commit and tree: got (%s, %s), want (%s, %s)", commit, tree, c1, t1)
	}
}

func TestRangeVendorOnlyAndMissingProjectSide(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	// Commit 0: before any Go project or vendor/ exists.
	testrepo.Write(t, dir, "README.md", "docs only\n")
	preProject := commitAll(t, dir, "pre-project")

	// Commit 1: vendor-only revision (committed vendor/, no go.mod).
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst V = 1\n")
	vendorOnly := commitAll(t, dir, "vendor-only v1")

	// Commit 2: module with go.mod and modified vendor/.
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.1.0\n## explicit\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst V = 2\n")
	withMod := commitAll(t, dir, "module v2")

	// Commit 3: remove go.mod again while modifying vendor/ to v3.
	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.2.0\n## explicit\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/dep.go", "package dep\nconst V = 3\n")
	vendorOnlyTarget := commitAll(t, dir, "vendor-only v3")

	// 1. Missing base project initializes emptySource and HasBase() == false.
	added, err := Open(t.Context(), dir, Options{Range: preProject + ".." + withMod, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer added.Close()
	if added.HasBase() {
		t.Fatal("HasBase() = true for pre-project base, want false")
	}
	if baseIn, workIn := added.SourceInputs(); baseIn != "empty" || workIn != "vendor/" {
		t.Fatalf("SourceInputs = (%q, %q), want (\"empty\", \"vendor/\")", baseIn, workIn)
	}

	// 2. Vendor-only base -> module with vendor shows dep.go as Modified (not Added).
	vToMod, err := Open(t.Context(), dir, Options{Range: vendorOnly + ".." + withMod, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer vToMod.Close()
	if !vToMod.HasBase() {
		t.Fatal("HasBase() = false for vendor-only base, want true")
	}
	if baseIn, workIn := vToMod.SourceInputs(); baseIn != "vendor/" || workIn != "vendor/" {
		t.Fatalf("vendor-only base SourceInputs = (%q, %q), want (\"vendor/\", \"vendor/\")", baseIn, workIn)
	}
	var found bool
	for _, c := range vToMod.Changes {
		if c.Path == "vendor/example.org/dep/dep.go" {
			found = true
			if c.Status != "M" || c.OldVersion != "v1.0.0" || c.NewVersion != "v1.1.0" {
				t.Fatalf("vendor-only -> module dep.go = %+v, want M v1.0.0->v1.1.0", c)
			}
		}
	}
	if !found {
		t.Fatalf("dep.go missing in vendor-only -> module: %+v", vToMod.Changes)
	}

	// 3. Module with vendor -> vendor-only target shows dep.go as Modified (not Deleted).
	modToV, err := Open(t.Context(), dir, Options{Range: withMod + ".." + vendorOnlyTarget, IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer modToV.Close()
	if baseIn, workIn := modToV.SourceInputs(); baseIn != "vendor/" || workIn != "vendor/" {
		t.Fatalf("vendor-only target SourceInputs = (%q, %q), want (\"vendor/\", \"vendor/\")", baseIn, workIn)
	}
	found = false
	for _, c := range modToV.Changes {
		if c.Path == "vendor/example.org/dep/dep.go" {
			found = true
			if c.Status != "M" || c.OldVersion != "v1.1.0" || c.NewVersion != "v1.2.0" {
				t.Fatalf("module -> vendor-only dep.go = %+v, want M v1.1.0->v1.2.0", c)
			}
			v, err := modToV.CachedFile(t.Context(), c)
			if err != nil || !strings.Contains(v.Patch, "-const V = 2") || !strings.Contains(v.Patch, "+const V = 3") {
				t.Fatalf("module -> vendor-only patch = %q, err=%v", v.Patch, err)
			}
		}
	}
	if !found {
		t.Fatalf("dep.go missing in module -> vendor-only: %+v", modToV.Changes)
	}
}
