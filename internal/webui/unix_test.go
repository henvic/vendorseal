//go:build unix

package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/ai"
	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestWebCanceledDiffAllowsNoteUpdates(t *testing.T) {
	t.Parallel()
	const slow, fast = "example.org/dep/a.go", "example.org/dep/b.go"
	// The session pins Git at open. Forward setup commands and stall the cold
	// blob read on demand after the fast view has been cached.
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(bin, "git")
	if err := os.WriteFile(shim+".path", []byte(git+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
if [ -e "$0.hold" ]; then
    for arg do
        if [ "$arg" = cat-file ]; then
            : > "$0.ready"
            exec sleep 15
        fi
    done
fi
IFS= read -r git < "$0.path" || exit 1
exec "$git" "$@"
`
	if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	env := testReviewEnv()
	env.Path = bin + string(os.PathListSeparator) + env.Path
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\nexample.org/dep\n")
	testrepo.Write(t, dir, "vendor/"+slow, "before\n")
	testrepo.Git(t, dir, "add", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, "vendor/"+slow, "after\n")
	testrepo.Write(t, dir, "vendor/"+fast, "added\n")
	r, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	a := openWebAPI(t.Context(), r, apiConfig{
		project:         r.ProjectName(t.Context()),
		base:            base,
		skipCapslock:    true,
		skipGovulncheck: true,
		target:          review.HostTarget(),
		configDir:       t.TempDir(),
		cacheDir:        t.TempDir(),
	})
	a.index.AIProviders = []ai.Provider{{ID: "codex", Name: "Codex"}}
	mux := http.NewServeMux()
	a.routes(mux)
	// A scoped AI review reads both files without retaining them in the browsing cache.
	a.shared.aiBatchRun = func(context.Context, string, ai.Options, ai.Batch) (map[int][]review.Note, string, error) {
		return nil, "", nil
	}
	if rec := runScopedAI(t, a, webAIRequest{Scope: "all", Provider: "codex"}); rec.Job.Batches == 0 {
		t.Fatal("expected a batch for the test files")
	}
	var view webView
	webRequest(t, mux, "/api/file?id=1", nil, http.StatusOK, &view)

	if err := os.WriteFile(shim+".hold", nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	w := httptest.NewRecorder()
	go func() {
		defer close(done)
		mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/file?id=0", nil))
	}()
	defer func() { cancel(); <-done }()
	for {
		if _, err := os.Stat(shim + ".ready"); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for the Git read")
		case <-done:
			t.Fatalf("diff returned before starting Git: %d %s", w.Code, w.Body)
		case <-time.After(5 * time.Millisecond):
		}
	}
	id := 1
	req := webNoteChange{Action: "add", File: &id, PatchID: view.PatchID, Range: "1", Comment: "Check initialization."}
	webRequest(t, mux, "/api/notes", req, http.StatusOK, nil)
	var summary struct{ Count int }
	webRequest(t, mux, "/api/notes?summary=1", nil, http.StatusOK, &summary)
	if ctx.Err() != nil || summary.Count != 1 {
		t.Fatalf("concurrent note update and read: count %d, diff context %v", summary.Count, ctx.Err())
	}
	cancel()
	select {
	case <-done:
		if w.Code == http.StatusOK {
			t.Fatalf("served canceled diff: %s", w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Git read outlived the canceled request")
	}
}

func TestWebCapabilitiesOnDemand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const pkg = "example.org/dep"
	const other = "example.org/dep/nested"
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire (\n"+pkg+" v1.2.3\n"+other+" v1.0.0\n)\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/README.md", "Example package\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\nimport _ \"missing.invalid/pkg\"\n")
	testrepo.Write(t, dir, "vendor/"+other+"/other.go", "package other\n")
	testrepo.Write(t, dir, "vendor/"+other+"/z.go", "package other\n")
	testrepo.Write(t, dir, "vendor/"+other+"/excluded/skip.go", "//go:build ignore\n\npackage excluded\n")
	manifest := "# " + pkg + " v1.2.3\n## explicit; go 1.20\n" + pkg + "\n# " + other + " v1.0.0\n## explicit; go 1.20\n" + other + "\n" + other + "/excluded\n"
	testrepo.Write(t, dir, "vendor/modules.txt", manifest)
	testrepo.Git(t, dir, "add", "go.mod", "vendor")
	base := testrepo.Git(t, dir, "write-tree")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/"+other+"/other.go", "// changed\npackage other\n")
	testrepo.Write(t, dir, "vendor/"+other+"/sub/sub.go", "package sub\n")
	testrepo.Write(t, dir, "vendor/modules.txt", manifest+other+"/sub\n")

	// Build a PATH containing only git and go so neither scanner is discoverable.
	toolsOnly := t.TempDir()
	for _, name := range []string{"git", "go"} {
		target, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(toolsOnly, name)); err != nil {
			t.Fatal(err)
		}
	}
	missingEnv := testReviewEnv()
	missingEnv.Path = toolsOnly
	missingSession, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true, Env: missingEnv})
	if err != nil {
		t.Fatal(err)
	}
	defer missingSession.Close()
	mux := http.NewServeMux()
	missing := openWebAPI(t.Context(), missingSession, apiConfig{
		project:   missingSession.ProjectName(t.Context()),
		target:    review.HostTarget(),
		configDir: t.TempDir(),
		cacheDir:  t.TempDir(),
	})
	missing.routes(mux)
	missing.startBackgroundScans()
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	var index webIndex
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if view.CapabilityPackage != "" || index.Capabilities || index.Vulnerabilities || index.CapabilitiesSkipped || index.VulnerabilitiesSkipped {
		t.Fatal("missing scanners were advertised as available or explicitly skipped")
	}
	if scans := missing.scanSummaryInput(); scans.Capslock != "unavailable" || scans.Govulncheck != "unavailable" {
		t.Fatalf("unexpected coverage with no scanners on PATH: %+v", scans)
	}
	webRequest(t, mux, "/api/capabilities?id=0", nil, 404, nil)
	webRequest(t, mux, "/api/capabilities?module="+pkg, nil, 404, nil)
	webRequest(t, mux, "/api/vulnerabilities", nil, 404, nil)

	bin := t.TempDir()
	// The base has FILES for nested, an excluded parent, and no subpackage.
	fake := filepath.Join(bin, "capslock")
	const script = `#!/bin/sh
set -eu
case " $* " in
    *" -granularity=package "*)
        case " $* " in *" -packages=example.org/dep/nested "*) ;; *) exit 2 ;; esac
        [ "$(cat vendor/example.org/dep/nested/other.go)" = "package other" ]
        echo base >> "$0.runs"
        while [ -f "$0.holdbase" ]; do sleep 0.05; done
        if [ -f "$0.failbase" ]; then echo "base scanner failed" >&2; exit 1; fi
        echo '{"packageInfo":[{"path":"example.org/dep/nested"}],"capabilityInfo":[{"packageDir":"example.org/dep/nested","capability":"CAPABILITY_FILES","capabilityType":"CAPABILITY_TYPE_TRANSITIVE"}]}'
        exit 0 ;;
    *" -packages=example.org/dep,example.org/dep/nested,example.org/dep/nested/sub "*) ;;
    *) echo "unexpected roots: $*" >&2; exit 2 ;;
esac
if [ ! -f "$0.retried" ]; then
    touch "$0.retried"
    echo failed >> "$0.runs"
    exit 1
fi
echo work >> "$0.runs"
echo '{"packageInfo":[{"path":"example.org/dep"},{"path":"example.org/dep/nested"},{"path":"example.org/dep/nested/sub"}],"capabilityInfo":[
  {"packageDir":"example.org/dep","capabilityName":"READ_FILE","capabilityType":"CAPABILITY_TYPE_DIRECT"},
  {"packageDir":"example.org/dep/nested","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[{"package":"example.org/dep/nested"},{"package":"example.org/dep","name":"example.org/dep.Read","site":{"filename":"other.go","line":"2"}}]},
  {"packageDir":"example.org/dep/nested/sub","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[{"package":"example.org/dep/nested/sub"},{"name":"os.Stat","site":{"filename":"sub.go","line":"1"}}]},
  {"packageDir":"example.org/dep/nested","capabilityName":"NETWORK","capabilityType":"CAPABILITY_TYPE_TRANSITIVE","path":[{"package":"example.org/dep/nested"},{"package":"example.org/dep","name":"example.org/dep.Read","site":{"filename":"z.go","line":"1"}},{"name":"net.Dial","site":{"filename":"dep.go","line":"1"}}]},
  {"packageDir":"example.org/dep/nested","capabilityName":"RPC"},
  {"packageDir":"example.org/dep/nested","capabilityName":"UNANALYZED"}
]}'
`
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	scanEnv := testReviewEnv()
	scanEnv.Path = bin + string(os.PathListSeparator) + scanEnv.Path
	session, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true, Env: scanEnv})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	mux = http.NewServeMux()
	api := openWebAPI(t.Context(), session, apiConfig{
		project:   session.ProjectName(t.Context()),
		target:    review.HostTarget(),
		configDir: t.TempDir(),
		cacheDir:  filepath.Join(t.TempDir(), "cache"),
	})
	defer func() { api.tasks.stop(); api.tasks.wait() }()
	api.routes(mux)
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if view.CapabilityPackage != "" || view.CapabilityReport != nil {
		t.Fatal("README advertised file capabilities")
	}
	webRequest(t, mux, "/api/file?id=1", nil, 200, &view)
	if view.CapabilityPackage != pkg || view.CapabilityReport != nil {
		t.Fatalf("unexpected file metadata before scan: %+v", view)
	}
	const sitesURL = "/api/capability-locations?module=" + other
	const allFiles = sitesURL + "&name=FILES&type=direct&scope=all"
	webRequest(t, mux, allFiles, nil, 404, nil)
	webRequest(t, mux, "/api/capability-chains", []int{1}, 404, nil)
	webRequest(t, mux, "/api/capabilities?module="+other, nil, http.StatusConflict, nil)
	if _, err := os.Stat(fake + ".runs"); !os.IsNotExist(err) {
		t.Fatalf("expected no invocations on opening the file: %v", err)
	}
	webRequest(t, mux, "/api/capabilities?id=0", nil, 404, nil)
	webRequest(t, mux, "/api/capabilities?module=unknown", nil, 404, nil)
	webRequest(t, mux, "/api/capabilities?module="+other, struct{}{}, 500, nil)
	t.Run("working evidence while the baseline is pending", func(t *testing.T) {
		gate := fake + ".holdbase"
		if err := os.WriteFile(gate, nil, 0600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(gate)
		h := http.TimeoutHandler(mux, 10*time.Second, "working evidence waited for the baseline")
		var mod analysis.ModuleCapabilityReport
		webRequest(t, h, "/api/capabilities?module="+other+"&phase=working", struct{}{}, 200, &mod)
		if !mod.ComparisonPending || len(mod.Capabilities) != 4 || len(mod.NewCapabilities) != 0 {
			t.Fatalf("pending module: %+v", mod)
		}
		var f webView
		webRequest(t, h, "/api/file?id=5", nil, 200, &f)
		report := f.CapabilityReport
		if report == nil || !report.ComparisonPending || len(report.Gained) != 0 || len(report.Capabilities) != 1 {
			t.Fatalf("pending file: %+v", report)
		}
		var first analysis.FileCapabilities
		webRequest(t, h, "/api/capabilities?id=5&phase=working", nil, 200, &first)
		if !reflect.DeepEqual(&first, report) {
			t.Fatal("file and working-phase endpoint disagree")
		}
		chain := report.Capabilities[0].Locations[0].ChainID
		var paths map[int][]analysis.Symbol
		webRequest(t, h, "/api/capability-chains", []int{chain}, 200, &paths)
		if !slices.Equal(paths[chain], []analysis.Symbol{{Function: "net.Dial"}}) {
			t.Fatalf("working call chain: %v", paths)
		}
		webRequest(t, h, allFiles, nil, 200, nil)
		webRequest(t, h, sitesURL+"&name=FILES&type=direct&scope=new", nil, 409, nil)
		tab, leave := context.WithCancel(t.Context())
		leave()
		req := httptest.NewRequestWithContext(tab, http.MethodGet, "/", nil)
		if _, err := api.capabilityReport(req, "comparison"); !errors.Is(err, context.Canceled) {
			t.Fatalf("comparison on leaving the tab: %v", err)
		}
	})
	var delta map[string][]string
	webRequest(t, mux, "/api/capabilities?id=5&phase=comparison", nil, 200, &delta)
	if len(delta) != 1 || !slices.Equal(delta["gained"], []string{"NETWORK"}) {
		t.Fatalf("file comparison: %+v", delta)
	}
	var moduleReport analysis.ModuleCapabilityReport
	webRequest(t, mux, "/api/capabilities?module="+other, nil, 200, &moduleReport)
	var moduleDelta map[string][]analysis.ModuleCapability
	webRequest(t, mux, "/api/capabilities?module="+other+"&phase=comparison", nil, 200, &moduleDelta)
	if len(moduleDelta) != 1 || !reflect.DeepEqual(moduleDelta["newCapabilities"], moduleReport.NewCapabilities) {
		t.Fatalf("module comparison: %+v", moduleDelta)
	}
	if len(moduleReport.Capabilities) != 4 || moduleReport.Capabilities[3].Name != "UNANALYZED" ||
		len(moduleReport.Skipped) != 1 || moduleReport.Skipped[0].Package != other+"/excluded" {
		t.Fatalf("module report: %+v", moduleReport)
	}
	files := moduleReport.Capabilities[0]
	if files.Name != "FILES" || files.Count != 2 {
		t.Fatalf("module FILES summary: %+v", files)
	}
	const readDocs = "https://pkg.go.dev/example.org/dep@v1.2.3#Read"
	var sites []analysis.CapabilityLocation
	webRequest(t, mux, allFiles, nil, 200, &sites)
	if len(sites) != files.Count || sites[0].Path != other+"/other.go" || sites[1].Path != other+"/sub/sub.go" || sites[0].DocURL != readDocs {
		t.Fatalf("all FILES call sites: %+v", sites)
	}
	gains := moduleReport.NewCapabilities
	if len(gains) != 3 || gains[0].Name != "FILES" || !slices.Equal(gains[0].Packages, []string{other + "/sub"}) || gains[0].Count != 1 {
		t.Fatalf("expected FILES to be new only for the added subpackage: %+v", gains)
	}
	webRequest(t, mux, sitesURL+"&name=FILES&type=direct&scope=new", nil, 200, &sites)
	if len(sites) != gains[0].Count || sites[0].Path != other+"/sub/sub.go" {
		t.Fatalf("new FILES call sites: %+v", sites)
	}
	if gains[1].Name != "NETWORK" || !slices.Equal(gains[1].Packages, []string{other}) || gains[1].Count != 1 {
		t.Fatalf("missing transitive gain: %+v", gains[1])
	}
	webRequest(t, mux, sitesURL+"&name=NETWORK&type=transitive&scope=new", nil, 200, &sites)
	if len(sites) != gains[1].Count || sites[0].Path != other+"/z.go" {
		t.Fatalf("missing unchanged caller: %+v", sites)
	}
	if gains[2].Name != "RPC" || !slices.Equal(gains[2].Packages, []string{other}) || gains[2].Count != 0 {
		t.Fatalf("missing gain without locations: %+v", gains[2])
	}
	webRequest(t, mux, sitesURL+"&name=RPC&type=&scope=new", nil, 200, &sites)
	if sites == nil || len(sites) != 0 {
		t.Fatalf("empty group: %+v", sites)
	}
	webRequest(t, mux, sitesURL+"&name=FILES&type=transitive&scope=all", nil, 404, nil)
	webRequest(t, mux, sitesURL+"&name=FILES&type=direct&scope=other", nil, 400, nil)
	webRequest(t, mux, sitesURL+"&scope=all", nil, 400, nil)
	moduleReport = analysis.ModuleCapabilityReport{}
	webRequest(t, mux, "/api/capabilities?module="+pkg, nil, 200, &moduleReport)
	if len(moduleReport.Capabilities) != 1 || moduleReport.Capabilities[0].Name != "READ_FILE" || len(moduleReport.Skipped) != 0 || len(moduleReport.NewCapabilities) != 0 ||
		len(moduleReport.ComparisonSkipped) != 1 || moduleReport.ComparisonSkipped[0].Package != pkg {
		t.Fatalf("expected a working capability and a skipped baseline comparison in the parent module: %+v", moduleReport)
	}
	var report analysis.FileCapabilities
	webRequest(t, mux, "/api/capabilities?id=1", nil, 200, &report)
	if report.Platform == "" || report.Capabilities == nil || len(report.Capabilities) != 0 || report.ComparisonUnavailable == "" {
		t.Fatalf("unexpected empty report: %+v", report)
	}
	webRequest(t, mux, "/api/file?id=1", nil, 200, &view)
	if view.CapabilityReport == nil || len(view.CapabilityReport.Capabilities) != 0 {
		t.Fatalf("unexpected file metadata after scan: %+v", view)
	}
	webRequest(t, mux, "/api/capabilities?id=2", nil, 200, &report) // excluded/skip.go
	if report.Unavailable == "" {
		t.Fatal("package excluded by build constraints has no explanation")
	}
	report = analysis.FileCapabilities{}
	webRequest(t, mux, "/api/capabilities?id=3", nil, 200, &report) // other.go
	if len(report.Capabilities) != 1 || report.Capabilities[0].Name != "FILES" || report.Capabilities[0].Locations[0].DocURL != readDocs ||
		len(report.Gained) != 0 || report.ComparisonUnavailable != "" {
		t.Fatalf("unexpected report for second module: %+v", report)
	}
	webRequest(t, mux, "/api/file?id=3", nil, 200, &view)
	if view.CapabilityReport == nil || len(view.CapabilityReport.Capabilities) != 1 || view.CapabilityReport.Capabilities[0].Locations[0].Path != other+"/other.go" {
		t.Fatalf("wrong file capabilities in file response: %+v", view)
	}
	view = webView{}
	webRequest(t, mux, "/api/file?id=5", nil, 200, &view) // unchanged z.go, served from the cached scan
	if view.CapabilityReport == nil || len(view.CapabilityReport.Gained) != 1 || view.CapabilityReport.Gained[0] != "NETWORK" {
		t.Fatalf("unchanged caller missing its new capability: %+v", view.CapabilityReport)
	}
	chainID := view.CapabilityReport.Capabilities[0].Locations[0].ChainID
	if chainID == 0 || len(view.CapabilityReport.DirectChains) != 0 {
		t.Fatalf("transitive evidence in file response: %+v", view.CapabilityReport)
	}
	report = analysis.FileCapabilities{}
	webRequest(t, mux, "/api/capabilities?id=5", nil, 200, &report)
	if !reflect.DeepEqual(&report, view.CapabilityReport) {
		t.Fatalf("file endpoints disagree: %+v vs %+v", report, view.CapabilityReport)
	}
	var paths map[int][]analysis.Symbol
	webRequest(t, mux, "/api/capability-chains", []int{chainID, chainID}, 200, &paths)
	if len(paths) != 1 || !slices.Equal(paths[chainID], []analysis.Symbol{{Function: "net.Dial"}}) {
		t.Fatalf("call chains: %+v", paths)
	}
	webRequest(t, mux, "/api/capability-chains", []int{0}, 404, nil)
	webRequest(t, mux, "/api/capability-chains", []int{chainID, chainID + 100}, 404, nil)
	webRequest(t, mux, "/api/capabilities?id=6", nil, 404, nil) // vendor/modules.txt
	webRequest(t, mux, "/api/capabilities?id=-1", nil, 404, nil)
	if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != "failed\nwork\nbase\n" {
		t.Fatalf("Capslock invocations: %q, %v", data, err)
	}
	// Reopen with a narrower catalog. The cache covers the whole scan.
	mux = http.NewServeMux()
	reopened := newWebAPI(t.Context(), session, "", pkg)
	reopened.shared.userCacheDir = api.shared.userCacheDir
	reopened.routes(mux)
	moduleReport = analysis.ModuleCapabilityReport{}
	webRequest(t, mux, "/api/capabilities?module="+pkg, struct{}{}, 200, &moduleReport)
	if len(moduleReport.ComparisonSkipped) != 1 || moduleReport.ComparisonSkipped[0].Package != pkg {
		t.Fatalf("cached baseline lost skipped package: %+v", moduleReport)
	}
	if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != "failed\nwork\nbase\n" {
		t.Fatalf("Capslock invocations on reopen: %q, %v", data, err)
	}
	var restored map[int][]analysis.Symbol
	webRequest(t, mux, "/api/capability-chains", []int{chainID}, 200, &restored)
	if !maps.EqualFunc(restored, paths, slices.Equal) {
		t.Fatalf("cached chain: got %v, want %v", restored, paths)
	}
	webRequest(t, mux, "/api/capabilities?module="+other, nil, 404, nil)
	webRequest(t, mux, allFiles, nil, 404, nil)

	t.Run("compare cached evidence against an empty base", func(t *testing.T) {
		r, err := review.Open(t.Context(), dir, review.Options{IncludeUnchanged: true, Env: scanEnv}) // HEAD is unborn.
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		a := openWebAPI(t.Context(), r, apiConfig{
			project:   r.ProjectName(t.Context()),
			target:    review.HostTarget(),
			configDir: t.TempDir(),
			cacheDir:  api.shared.userCacheDir,
		})
		mux := http.NewServeMux()
		a.routes(mux)
		var got analysis.FileCapabilities
		webRequest(t, mux, "/api/capabilities?id=3", struct{}{}, 200, &got)
		if !slices.Equal(got.Gained, []string{"FILES"}) {
			t.Fatalf("gains against the empty base: %v", got.Gained)
		}
		if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != "failed\nwork\nbase\n" {
			t.Fatalf("Capslock invocations on changing base: %q, %v", data, err)
		}
	})

	// A baseline failure leaves the working call sites usable without asserting gains.
	testrepo.Write(t, bin, "capslock.failbase", "")
	if err := os.WriteFile(fake, []byte(script+"\n# upgraded scanner\n"), 0755); err != nil {
		t.Fatal(err)
	}
	mux = http.NewServeMux()
	upgraded := newWebAPI(t.Context(), session, "", "")
	upgraded.shared.userCacheDir = api.shared.userCacheDir
	upgraded.routes(mux)
	report = analysis.FileCapabilities{}
	webRequest(t, mux, "/api/capabilities?id=5", struct{}{}, 200, &report)
	if len(report.Capabilities) != 1 || report.Capabilities[0].Name != "NETWORK" ||
		len(report.Gained) != 0 || !strings.Contains(report.ComparisonUnavailable, "base scanner failed") {
		t.Fatalf("working report after baseline failure: %+v", report)
	}
	webRequest(t, mux, sitesURL+"&name=NETWORK&type=transitive&scope=all", nil, 200, &sites)
	if len(sites) != 1 || sites[0].Path != other+"/z.go" {
		t.Fatalf("working module locations after baseline failure: %+v", sites)
	}
	webRequest(t, mux, sitesURL+"&name=NETWORK&type=transitive&scope=new", nil, 404, nil)

	// Browsing a failed comparison keeps its working evidence. Explicit retry
	// reruns only the baseline and publishes the result for every open view.
	webRequest(t, mux, "/api/capabilities?id=5&phase=comparison", nil, 500, nil)
	var pending analysis.FileCapabilities
	webRequest(t, mux, "/api/capabilities?id=5&phase=working", nil, 200, &pending)
	if !pending.ComparisonPending || len(pending.Capabilities) != 1 {
		t.Fatalf("working evidence after comparison failed: %+v", pending)
	}
	if err := os.Remove(fake + ".failbase"); err != nil {
		t.Fatal(err)
	}
	var retried analysis.FileComparison
	webRequest(t, mux, "/api/capabilities?id=5&phase=comparison", struct{}{}, 200, &retried)
	if !slices.Equal(retried.Gained, []string{"NETWORK"}) {
		t.Fatalf("retry in the same session: %+v", retried)
	}
	mux = http.NewServeMux()
	retry := newWebAPI(t.Context(), session, "", "")
	retry.shared.userCacheDir = api.shared.userCacheDir
	retry.routes(mux)
	report = analysis.FileCapabilities{}
	webRequest(t, mux, "/api/capabilities?id=5", struct{}{}, 200, &report)
	if report.ComparisonUnavailable != "" || !slices.Equal(report.Gained, []string{"NETWORK"}) {
		t.Fatalf("retry after failed baseline: %+v", report)
	}
	const runs = "failed\nwork\nbase\nwork\nbase\nbase\n"
	if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != runs {
		t.Fatalf("Capslock invocations after scanner upgrade and baseline retry: %q, %v", data, err)
	}

	// Editing working code invalidates just the detailed report.
	testrepo.Write(t, dir, "vendor/"+other+"/other.go", "// changed again\npackage other\n")
	edited, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true, Env: scanEnv})
	if err != nil {
		t.Fatal(err)
	}
	defer edited.Close()
	after := openWebAPI(t.Context(), edited, apiConfig{
		project:   edited.ProjectName(t.Context()),
		target:    review.HostTarget(),
		configDir: t.TempDir(),
		cacheDir:  api.shared.userCacheDir,
	})
	mux = http.NewServeMux()
	after.routes(mux)
	webRequest(t, mux, "/api/capabilities?module="+other, struct{}{}, 200, nil)
	if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != runs+"work\n" {
		t.Fatalf("Capslock invocations after source edit: %q, %v", data, err)
	}
}

func TestCapslockEquivalentInputs(t *testing.T) {
	t.Parallel()
	const pkg = "example.org/dep"
	const vendor = "vendor/" + pkg + "/"
	const mod = "module example.org/app\ngo 1.24\nrequire " + pkg + " v1.0.0\n"
	const script = `#!/bin/sh
set -eu
case " $* " in
    *" -granularity=package "*) echo base >> "$0.runs" ;;
    *) echo working >> "$0.runs" ;;
esac
echo '{"packageInfo":[{"path":"example.org/dep"}],"capabilityInfo":[{"packageDir":"example.org/dep","capabilityName":"FILES"}]}'
`
	for _, tc := range []struct {
		name                  string
		before, after         map[string]string
		wantBase, unavailable bool
	}{
		{name: "identical"},
		{name: "docs license and tests", after: map[string]string{
			vendor + "README.md": "updated", vendor + "LICENSE": "new", vendor + "dep_test.go": "package dep\nfunc testOnly() {}\n",
		}},
		{name: "changed Go source", after: map[string]string{vendor + "dep.go": "package dep\nfunc Added() {}\n"}, wantBase: true},
		{name: "changed parent manifest", after: map[string]string{"go.mod": mod + "// different base\n"}, wantBase: true},
		{name: "changed workspace", after: map[string]string{"go.work": "go 1.24\nuse .\n"}, wantBase: true},
		{name: "changed embed", before: map[string]string{vendor + "dep.go": "package dep\nimport _ \"embed\"\n//go:embed *.md\nvar body string\n"},
			after: map[string]string{vendor + "README.md": "updated"}, wantBase: true},
		{name: "unrelated embed", before: map[string]string{vendor + "dep.go": "package dep\nimport _ \"embed\"\n//go:embed data.json\nvar body string\n", vendor + "data.json": "{}"},
			after: map[string]string{vendor + "README.md": "updated"}},
		{name: "transitive embed", before: map[string]string{
			vendor + "dep.go":  "package dep\nimport _ \"example.org/app/assets\"\n",
			"assets/assets.go": "package assets\nimport _ \"embed\"\n//go:embed *.md\nvar body string\n",
			"assets/README.md": "old",
		}, after: map[string]string{"assets/README.md": "updated"}, wantBase: true},
		{name: "native package", before: map[string]string{vendor + "f.s": "// assembly\n"},
			after: map[string]string{vendor + "README.md": "updated"}, wantBase: true},
		{name: "base excluded by test package", before: map[string]string{vendor + "dep_test.go": "package unrelated\n"},
			after: map[string]string{vendor + "dep_test.go": "package dep\n"}, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			testrepo.Git(t, dir, "init", "-q")
			testrepo.Write(t, dir, "go.mod", mod)
			testrepo.Write(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n## explicit; go 1.24\n"+pkg+"\n")
			testrepo.Write(t, dir, vendor+"dep.go", "package dep\n")
			testrepo.Write(t, dir, vendor+"README.md", "old")
			for name, data := range tc.before {
				testrepo.Write(t, dir, name, data)
			}
			tree := testrepo.Tree(t, dir)
			for name, data := range tc.after {
				testrepo.Write(t, dir, name, data)
			}
			r, err := openFixture(t, dir, tree, true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			bin := filepath.Join(t.TempDir(), "capslock")
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			a := newWebAPI(t.Context(), r, "", "")
			a.shared.userCacheDir = "" // Exercise comparison without a persistent cache hit.
			scan, err := a.scanCapabilities(t.Context(), bin, r)
			a.tasks.wait()
			if err != nil {
				t.Fatal(err)
			}
			got := scan.Latest("").Packages[pkg]
			if len(got.Capabilities) != 1 || got.Capabilities[0].Name != "FILES" || len(got.NewCapabilities) != 0 ||
				(got.ComparisonUnavailable != "") != tc.unavailable {
				t.Fatalf("comparison: %+v", got)
			}
			want := "working\n"
			if tc.wantBase {
				want += "base\n"
			}
			if runs, err := os.ReadFile(bin + ".runs"); err != nil || string(runs) != want {
				t.Fatalf("Capslock invocations: got %q, %v, want %q", runs, err, want)
			}
		})
	}
}

func TestWebVulnerabilitiesOnDemand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const dep = "example.org/dep"
	const other = "example.org/other"
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire (\n"+dep+" v1.2.3\n"+other+" v1.0.0\n)\n")
	testrepo.Write(t, dir, "main.go", "package main\nimport (_ \""+dep+"\"; _ \""+other+"\")\nfunc main(){}\n")
	testrepo.Write(t, dir, "vendor/"+dep+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/"+other+"/other.go", "package other\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.2.3\n## explicit; go 1.20\n"+dep+"\n# "+other+" v1.0.0\n## explicit; go 1.20\n"+other+"\n")
	bin := t.TempDir()
	fake := filepath.Join(bin, "govulncheck")
	const script = `#!/bin/sh
set -eu
[ -f main.go ]
[ -f vendor/example.org/dep/dep.go ]
[ -f vendor/example.org/other/other.go ]
[ "$*" = "-json ./..." ] || exit 2
echo scan >> "$0.runs"
echo '{"config":{"protocol_version":"v1.0.0","scan_level":"symbol","scan_mode":"source"}}'
echo '{"SBOM":{"roots":["example.org/parent"],"modules":[{"path":"example.org/parent"},{"path":"example.org/dep","version":"v1.2.3"}]}}'
`
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	env := testReviewEnv()
	env.Path = bin + string(os.PathListSeparator) + env.Path
	session, err := review.Open(t.Context(), dir, review.Options{IncludeUnchanged: true, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	mux := http.NewServeMux()
	openWebAPI(t.Context(), session, apiConfig{
		project:   session.ProjectName(t.Context()),
		target:    review.HostTarget(),
		configDir: t.TempDir(),
		cacheDir:  t.TempDir(),
	}).routes(mux)
	var index webIndex
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if !index.Vulnerabilities {
		t.Fatal("expected project vulnerability scan")
	}
	var summary struct{ Vulnerabilities *int }
	webRequest(t, mux, "/api/notes?summary=1", nil, 200, &summary)
	if summary.Vulnerabilities != nil {
		t.Fatal("unexpected vulnerability count before scan")
	}
	webRequest(t, mux, "/api/file?id=0", nil, 200, nil)
	webRequest(t, mux, "/api/file?id=1", nil, 200, nil)
	webRequest(t, mux, "/api/vulnerabilities", nil, http.StatusConflict, nil)
	if _, err := os.Stat(fake + ".runs"); !os.IsNotExist(err) {
		t.Fatalf("govulncheck ran when browsing files: %v", err)
	}

	// Two tabs ask for the same project report. Opening another file or
	// requesting the report again must reuse the result.
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/vulnerabilities", nil))
			responses <- w
		}()
	}
	for range 2 {
		if w := <-responses; w.Code != http.StatusOK {
			t.Fatalf("project scan returned %d: %s", w.Code, w.Body.String())
		}
	}
	var report analysis.VulnReport
	webRequest(t, mux, "/api/file?id=0", nil, 200, nil)
	webRequest(t, mux, "/api/vulnerabilities", nil, 200, &report)
	if report.Platform == "" || report.Findings == nil || len(report.Findings) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	webRequest(t, mux, "/api/notes?summary=1", nil, 200, &summary)
	if summary.Vulnerabilities == nil || *summary.Vulnerabilities != len(report.Findings) {
		t.Fatal("summary missing completed scan count")
	}
	if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != "scan\n" {
		t.Fatalf("govulncheck invocations: %q, %v", data, err)
	}
	mux = http.NewServeMux()
	newWebAPI(t.Context(), session, "", "example.org/missing").routes(mux)
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if !index.Vulnerabilities || len(index.Files) != 0 {
		t.Fatal("expected a project scan even with an empty file catalog")
	}
	webRequest(t, mux, "/api/vulnerabilities", struct{}{}, 200, nil)
}

func TestBrowserOpenerUsesReviewedWorktree(t *testing.T) {
	t.Parallel()
	repo, installed := testrepo.New(t), t.TempDir()
	module := filepath.Join(repo, "app")
	testrepo.Write(t, module, "go.mod", "module example.org/app\n")
	local := filepath.Join(repo, "bin")
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	testrepo.Write(t, local, opener, "#!/bin/sh\nexit 91\n")
	testrepo.Write(t, installed, opener, "#!/bin/sh\nprintf '%s\\n' \"$PATH\" > \"$0.path\"\n")
	for _, dir := range []string{local, installed} {
		if err := os.Chmod(filepath.Join(dir, opener), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pathEnv := strings.Join([]string{".", local, installed}, string(os.PathListSeparator))
	if err := openBrowser(t.Context(), tool.SearchPath(module, pathEnv), "about:blank"); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(installed)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(installed, opener+".path"))
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Errorf("%s inherited PATH %q, want %q (%v)", opener, got, want, err)
	}
}

func TestLaunchRetry(t *testing.T) {
	t.Parallel()
	dir, bin := testrepo.New(t), t.TempDir()
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire example.org/dep v1.2.3\n")
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \"example.org/dep\"\n")
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	env := testReviewEnv()
	env.Path = bin + string(os.PathListSeparator) + env.Path
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var stderr, stdout bytes.Buffer
	opts := Options{NoBrowser: true, SkipCapslock: true, SkipGovulncheck: true, Env: env, ConfigDir: t.TempDir(), CacheDir: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := Run(ctx, dir, opts); err == nil || !strings.Contains(err.Error(), "missing go.sum entry") || stdout.Len() != 0 {
		t.Fatalf("-no-browser should fail before printing a URL: %v, %q", err, &stdout)
	}
	out, w := io.Pipe()
	opts.NoBrowser, opts.Stdout = false, w
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = Run(ctx, dir, opts)
		w.CloseWithError(runErr)
	}()
	defer func() { cancel(); out.Close(); <-done }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + u.Host
	poll := func(ticket, query string, status int) *launchIssue {
		t.Helper()
		for {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/_vendorseal/open"+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			query = ""
			req.Header.Set("Authorization", "Bearer "+ticket)
			req.Header.Set("Origin", origin)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var data struct {
				Token string
				Issue *launchIssue
			}
			err = json.NewDecoder(resp.Body).Decode(&data)
			resp.Body.Close()
			if err != nil || resp.StatusCode != status || data.Token != "" && data.Issue != nil {
				t.Fatalf("unexpected launch response: HTTP %d, %v", resp.StatusCode, err)
			}
			if data.Issue != nil || data.Token != "" || status != http.StatusOK {
				return data.Issue
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	first := poll(u.Fragment, "", 200)
	if first == nil || first.Retry == "" || first.Command != "go mod tidy" || !strings.Contains(first.Details, "\n\t") {
		t.Fatalf("missing checksum guidance: %+v", first)
	}
	if poll("invalid", "?retry="+first.Retry, 401) != nil {
		t.Fatal("invalid launch ticket exposed failure details")
	}
	if again := poll(u.Fragment, "", 200); again == nil || again.Retry != first.Retry {
		t.Fatal("polling or unauthorized retry restarted preparation")
	}
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ninvalid directive\n")
	second := poll(u.Fragment, "?retry="+first.Retry, 200)
	if second == nil || second.Command != "" || second.Retry == first.Retry || !strings.Contains(second.Details, "go.mod:2") {
		t.Fatalf("expected new parse error: %+v", second)
	}
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.2.3", "./dep"))
	if stale := poll(u.Fragment, "?retry="+first.Retry, 200); stale == nil || stale.Retry != second.Retry {
		t.Fatal("another tab's stale button retried the new failure")
	}
	if issue := poll(u.Fragment, "?retry="+second.Retry, 200); issue != nil {
		t.Fatalf("retry failed: %+v", issue)
	}
	cancel()
	<-done
	if runErr != nil || !strings.Contains(stderr.String(), "go mod tidy") || strings.Contains(stderr.String(), "⟦U+000A⟧") {
		t.Fatalf("shutdown: %v, %s", runErr, &stderr)
	}
}

func TestRunWaitsForBrowserOpener(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	testrepo.EnsureModule(t, dir)

	bin := t.TempDir()
	const script = "#!/bin/sh\necho $$ > \"$0.pid\"\nexec sleep 30\n"
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	helper := filepath.Join(bin, opener)
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	env := testReviewEnv()
	env.Path = bin + string(os.PathListSeparator) + env.Path
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	var diagnostics bytes.Buffer
	var runErr error
	go func() {
		defer close(done)
		runErr = Run(ctx, dir, Options{SkipCapslock: true, SkipGovulncheck: true, Env: env, ConfigDir: t.TempDir(), CacheDir: t.TempDir(), Stdout: io.Discard, Stderr: &diagnostics})
	}()
	defer func() { cancel(); <-done }()
	var pid int
	for pid == 0 {
		if data, err := os.ReadFile(helper + ".pid"); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		select {
		case <-done:
			t.Fatalf("server exited before browser opener was ready: %v, %s", runErr, &diagnostics)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done
	if runErr != nil || diagnostics.String() != "Opening browser…\nPress Ctrl+C to stop the review server.\n" {
		t.Fatalf("shutdown: %v, %s", runErr, &diagnostics)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("browser opener %d still present after shutdown: %v", pid, err)
	}
}

func TestNestedReviewToolPaths(t *testing.T) {
	t.Parallel()
	repo := testrepo.New(t)
	module := filepath.Join(repo, "app")
	testrepo.Write(t, module, "go.mod", "module example.org/app\ngo 1.23\n")
	testrepo.Write(t, module, "vendor/dep/file.go", "package dep\n")
	testrepo.Write(t, repo, ".codex/auth.json", "{}")
	local, installed, links := filepath.Join(repo, "bin"), t.TempDir(), t.TempDir()
	writeTool := func(dir, name, body string) {
		t.Helper()
		testrepo.Write(t, dir, name, body)
		if err := os.Chmod(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"git", "go", "capslock", "govulncheck", "codex"} {
		writeTool(local, name, "#!/bin/sh\nexit 91\n")
		if err := os.Symlink(filepath.Join(local, name), filepath.Join(links, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"capslock", "govulncheck", "codex"} {
		writeTool(installed, name, "#!/bin/sh\nexec go version\n")
	}
	alias := filepath.Join(t.TempDir(), "bin")
	if err := os.Symlink(local, alias); err != nil {
		t.Fatal(err)
	}
	env := testReviewEnv()
	env.Path = strings.Join([]string{".", local, alias, links, installed, env.Path}, string(os.PathListSeparator))
	aiClient := &ai.Client{
		Env: ai.Env{
			Path:    env.Path,
			TempDir: t.TempDir(),
		},
	}
	r, err := review.Open(t.Context(), module, review.Options{IncludeUnchanged: true, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	api := openWebAPI(t.Context(), r, apiConfig{
		project:   r.ProjectName(t.Context()),
		target:    review.HostTarget(),
		configDir: t.TempDir(),
		cacheDir:  t.TempDir(),
		aiClient:  aiClient,
	})
	for name, got := range map[string]string{"capslock": api.capslock.binary, "govulncheck": api.govulncheck.binary} {
		want, err := filepath.EvalSymlinks(filepath.Join(installed, name))
		if err != nil || got != want {
			t.Fatalf("%s discovery: got %q, want %q (%v)", name, got, want, err)
		}
	}
	project, err := r.StageWorking(t.Context(), t.TempDir(), review.Target{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Output(project.Command(t.Context(), api.govulncheck.binary))
	if err != nil || !strings.HasPrefix(string(out), "go version ") {
		t.Fatalf("scanner's Go lookup: %q, %v", out, err)
	}

	// The production web adapter receives the same boundary for login data.
	mux := http.NewServeMux()
	api.routes(mux)
	id := 0
	var file webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &file)
	config := filepath.Join(repo, ".codex")
	alias = filepath.Join(t.TempDir(), "config")
	if err := os.Symlink(config, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{config, alias} {
		aiClient.Env.CodexHome = path
		var failure struct{ Error string }
		webRequest(t, mux, "/api/ai-review", webAIRequest{File: &id, PatchID: file.PatchID, Provider: "codex"}, 500, &failure)
		if !strings.Contains(failure.Error, "reviewed project") {
			t.Fatalf("sign-in path %q: %s", path, failure.Error)
		}
	}
}

func TestBackgroundAndSkippedScans(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const dep = "example.org/dep"
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire "+dep+" v1.0.0\n")
	testrepo.Write(t, dir, "main.go", "package main\nimport _ \""+dep+"\"\nfunc main(){}\n")
	testrepo.Write(t, dir, "vendor/"+dep+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n## explicit; go 1.24\n"+dep+"\n")
	capsScript := `#!/bin/sh
set -eu
echo ran >> "$0.runs"
echo '{"packageInfo":[{"path":"example.org/dep"}],"capabilityInfo":[]}'
`
	vulnScript := `#!/bin/sh
set -eu
echo ran >> "$0.runs"
echo '{"config":{"protocol_version":"v1.0.0","scan_level":"symbol","scan_mode":"source"}}'
echo '{"SBOM":{"roots":["example.org/parent"],"modules":[{"path":"example.org/parent"},{"path":"example.org/dep","version":"v1.0.0"}]}}'
`
	for _, tc := range []struct {
		name               string
		skipCaps, skipVuln bool
	}{
		{"both automatic", false, false},
		{"skip capslock", true, false},
		{"skip govulncheck", false, true},
		{"skip both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			for name, body := range map[string]string{"capslock": capsScript, "govulncheck": vulnScript} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0755); err != nil {
					t.Fatal(err)
				}
			}
			env := testReviewEnv()
			env.Path = bin + string(os.PathListSeparator) + env.Path
			session, err := review.Open(t.Context(), dir, review.Options{IncludeUnchanged: true, Env: env})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			api := openWebAPI(t.Context(), session, apiConfig{
				project:         "example.org/parent",
				skipCapslock:    tc.skipCaps,
				skipGovulncheck: tc.skipVuln,
				target:          review.HostTarget(),
				configDir:       t.TempDir(),
				cacheDir:        filepath.Join(t.TempDir(), "cache"),
			})
			mux := http.NewServeMux()
			api.routes(mux)
			var index webIndex
			webRequest(t, mux, "/api/review", nil, 200, &index)
			if index.Capabilities != !tc.skipCaps || index.CapabilitiesSkipped != tc.skipCaps ||
				index.Vulnerabilities != !tc.skipVuln || index.VulnerabilitiesSkipped != tc.skipVuln {
				t.Fatalf("index = %+v", index)
			}
			api.startBackgroundScans()
			api.tasks.wait()
			if tc.skipCaps {
				if _, err := os.Stat(filepath.Join(bin, "capslock.runs")); !os.IsNotExist(err) {
					t.Fatalf("capslock ran despite skip: %v", err)
				}
				webRequest(t, mux, "/api/capabilities?module="+dep, nil, 404, nil)
			} else {
				if _, err := os.Stat(filepath.Join(bin, "capslock.runs")); err != nil {
					t.Fatalf("capslock did not run automatically: %v", err)
				}
				webRequest(t, mux, "/api/capabilities?module="+dep+"&phase=working", nil, 200, nil)
			}
			if tc.skipVuln {
				if _, err := os.Stat(filepath.Join(bin, "govulncheck.runs")); !os.IsNotExist(err) {
					t.Fatalf("govulncheck ran despite skip: %v", err)
				}
				webRequest(t, mux, "/api/vulnerabilities", nil, 404, nil)
			} else {
				if _, err := os.Stat(filepath.Join(bin, "govulncheck.runs")); err != nil {
					t.Fatalf("govulncheck did not run automatically: %v", err)
				}
				var report analysis.VulnReport
				webRequest(t, mux, "/api/vulnerabilities", nil, 200, &report)
				if report.Platform == "" {
					t.Fatalf("unexpected vulnerability report: %+v", report)
				}
			}
		})
	}
}
