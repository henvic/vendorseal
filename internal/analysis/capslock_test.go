package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unique"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func testReviewEnv() review.Env {
	return review.Env{
		Path:         os.Getenv("PATH"),
		GitExecPath:  os.Getenv("GIT_EXEC_PATH"),
		ToolchainEnv: testrepo.ToolchainEnv(),
	}
}

func openFixture(t *testing.T, dir, base string, all bool) (*review.Session, error) {
	t.Helper()
	testrepo.EnsureModule(t, dir)
	return review.Open(t.Context(), dir, review.Options{
		Base:             base,
		IncludeUnchanged: all,
		Env:              testReviewEnv(),
	})
}

func TestPackageBatches(t *testing.T) {
	t.Parallel()
	roots := []string{"a", "b", "c", "d", "e"}
	limit := &os.PathError{Op: "fork/exec", Path: "capslock", Err: commandArgLimit()}
	var calls, scanned []string
	err := runPackageBatches(roots, func(batch []string) error {
		calls = append(calls, strings.Join(batch, ""))
		if len(batch) > 2 {
			return limit
		}
		scanned = append(scanned, batch...)
		return nil
	})
	if err != nil || !slices.Equal(scanned, roots) || !slices.Equal(calls, []string{"abcde", "ab", "cde", "c", "de"}) {
		t.Fatalf("calls %v, scanned %v, error %v", calls, scanned, err)
	}
	failed := errors.New("scanner exited")
	calls = nil
	err = runPackageBatches(roots, func(batch []string) error {
		calls = append(calls, strings.Join(batch, ""))
		if len(batch) == len(roots) {
			return limit
		}
		return failed
	})
	if !errors.Is(err, failed) || !slices.Equal(calls, []string{"abcde", "ab"}) {
		t.Fatalf("calls %v, error %v", calls, err)
	}
	if err := runPackageBatches(roots[:1], func([]string) error { return limit }); !errors.Is(err, limit) {
		t.Fatalf("single-root error %v, want %v", err, limit)
	}
}

func TestCapslockCallSites(t *testing.T) {
	t.Parallel()
	sources := callSources{lines: map[string]int{"dep/file.go": 5}}
	for _, name := range []string{"sub/file.go", `sub\file.go`} {
		if _, _, ok := sources.resolve("dep", name, 5, 1); ok {
			t.Errorf("resolved qualified filename %q as file.go", name)
		}
	}
	const report = `{
  "packageInfo":[{"path":"example.org/a"},{"path":"example.org/b"},{"path":"example.org/c"}],
  "capabilityInfo":[
    {"packageDir":"example.org/a","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_TRANSITIVE","path":[
      {"package":"example.org/a","name":"example.org/a.Read"},
      {"package":"example.org/b","name":"example.org/b.Open","site":{"filename":"a.go","line":"3"}},
      {"package":"example.org/c","name":"example.org/c.Open"},{"package":"os","name":"os.Open"}]},
    {"packageDir":"example.org/a","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_TRANSITIVE","path":[
      {"package":"example.org/a","name":"example.org/a.Read"},
      {"package":"example.org/b","name":"example.org/b.Open","site":{"filename":"a.go","line":"3"}},
      {"package":"os","name":"os.Open","site":{"filename":"b.go","line":"7"}}]},
    {"packageDir":"example.org/a","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_TRANSITIVE","path":[
      {"package":"example.org/a"},{"name":"example.org/b.Open","site":{"filename":"a.go","line":"3"}}]},
    {"packageDir":"example.org/a","capabilityName":"NETWORK","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[
      {"package":"example.org/a"},{"name":"net.Dial","site":{"filename":"a.go","line":"1024"}}]},
    {"packageDir":"example.org/b","capability":"CAPABILITY_FILES","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[
      {"package":"example.org/b"},{"name":"os.Open","site":{"filename":"b.go","line":"7"}}]},
    {"packageDir":"example.org/b","capability":"CAPABILITY_FILES","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[
      {"package":"example.org/b"},{"package":"os","name":"os.Open"},{"name":"read","site":{"filename":"other.go","line":"7"}}]}]}`
	roots := []string{"example.org/a", "example.org/b", "example.org/c"}
	docs := &capabilityDocs{packages: map[string]string{"example.org/b": "example.org/b@v1.2.3"}}
	chains := chainBuilder{ids: make(map[chainLink]int)}
	got, err := readCapabilities(strings.NewReader(report), roots, callSources{lines: map[string]int{"example.org/a/a.go": 4, "example.org/b/b.go": 8}}, docs, &chains, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Capability{
		{Name: "FILES", Type: "transitive", Locations: []CapabilityLocation{{Location: Location{"example.org/a/a.go", 3, "example.org/b.Open"}, DocURL: "https://pkg.go.dev/example.org/b@v1.2.3#Open", ChainID: 1}}},
		{Name: "NETWORK", Type: "direct", Locations: []CapabilityLocation{}},
	}
	scan := CapabilityScan{Packages: got, chains: chains.links}
	if via, ok := scan.Chain(1); !ok || !slices.Equal(via, []Symbol{{Function: "os.Open"}}) {
		t.Fatalf("shortest path = %+v (ok=%t)", via, ok)
	}
	if !reflect.DeepEqual(got["example.org/a"].Capabilities, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if got["example.org/a"].LocationWarning == "" || got["example.org/b"].LocationWarning != "" {
		t.Errorf("location warnings for out-of-range site %q, absent and foreign sites %q",
			got["example.org/a"].LocationWarning, got["example.org/b"].LocationWarning)
	}
	if caps := got["example.org/b"].Capabilities; len(caps) != 1 || caps[0].Name != "FILES" || !slices.Equal(caps[0].Locations, []CapabilityLocation{{Location: Location{"example.org/b/b.go", 7, "os.Open"}}}) {
		t.Errorf("missing call site in second package: %+v", caps)
	}
	if caps := got["example.org/c"].Capabilities; caps == nil || len(caps) != 0 {
		t.Errorf("empty scanned package: %+v", got)
	}
	for _, invalid := range []string{
		`{}`,
		`{"packageInfo":[{"path":"example.org/a"}]}`,
		strings.TrimSuffix(report, "}"),
		report + "{}",
		strings.Replace(report, `"packageDir":"example.org/a"`, `"packageDir":"example.org/other"`, 1),
	} {
		if _, err := readCapabilities(strings.NewReader(invalid), roots, callSources{}, docs, &chains, ""); err == nil {
			t.Error("accepted incomplete or unexpected Capslock output")
		}
	}
}

func TestCapabilityLineDirectives(t *testing.T) {
	t.Parallel()
	const pkg = "example.org/dep"
	const file = pkg + "/dep.go"
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/"+file, `package dep
func read() {}
//line virtual/template.go:100
func a() { read() }
//line other.go:3:1
func b() { read() }
/*line virtual/block.go:70:10*/func c() { read() }
//line repeated.go:5
func d() { read() }
//line another/repeated.go:5
func e() { read() }
//line generator.y:10
func f() { read() }
//line generator.y:11
func g() { read() }
	/*line a.y:10:1*/ func h() { read() }
	/*line b.y:20:1*/ func i() { read() }
	/*line a.y:11:1*/ func j() { read() }
//line other.go:2
func k() { read() }
//line ../..:3
func l() { read() }
//line :3
func m() { read() }
//line :7
func n() { read() }
`)
	testrepo.Write(t, dir, "vendor/"+pkg+"/other.go", "package dep\n\nfunc other() {}\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/ignored.go", "//go:build ignore\n\npackage dep\n//line template.go:100\nfunc ignored() {}\n")
	r, err := openFixture(t, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	p, err := r.StageWorking(t.Context(), t.TempDir(), review.Target{})
	if err != nil {
		t.Fatal(err)
	}
	project, err := prepareCapabilities(t.Context(), r, p, false)
	if err != nil {
		t.Fatal(err)
	}
	sources, err := project.callSources(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var records []string
	for _, site := range []struct {
		name, file string
		line       int
	}{
		{"FILES", "template.go", 100}, {"FILES", "block.go", 70}, // Unique generated positions.
		{"FILES", "generator.y", 10}, {"FILES", "generator.y", 11},
		{"FILES", "a.y", 10}, {"FILES", "b.y", 20}, {"FILES", "a.y", 11},
		{"FILES", "other.go", 2},                                  // The real file has a blank line here.
		{"NETWORK", "other.go", 3}, {"NETWORK", "repeated.go", 5}, // Ambiguous real file and virtual basename.
		{"FILES", filepath.Base(p.VendorDir()), 3}, // ../.. resolves against the staged package directory.
		{"FILES", ".", 3}, {"FILES", "", 7},        // An unnamed directive reported with or without path.Base.
	} {
		records = append(records, fmt.Sprintf(`{"packageDir":%q,"capabilityName":%q,"path":[{"package":%q},{"name":"read","site":{"filename":%q,"line":"%d","column":"14"}}]}`,
			pkg, site.name, pkg, site.file, site.line))
	}
	output := fmt.Sprintf(`{"packageInfo":[{"path":%q}],"capabilityInfo":[%s]}`, pkg, strings.Join(records, ","))
	reports, err := readCapabilities(strings.NewReader(output), []string{pkg}, sources, &capabilityDocs{}, &chainBuilder{}, "")
	if err != nil {
		t.Fatal(err)
	}
	reports.compare(nil, nil)
	scan := CapabilityScan{Packages: reports}
	report := scan.ForFile(pkg, file)
	if report.LocationWarning == "" || !slices.Equal(report.Gained, []string{"FILES"}) || len(report.Capabilities) != 1 {
		t.Fatalf("physical file: %+v", report)
	}
	var lines []int
	for _, site := range report.Capabilities[0].Locations {
		lines = append(lines, site.Line)
		if site.Column != 0 {
			t.Errorf("directive-adjusted site has column %d on physical line %d", site.Column, site.Line)
		}
	}
	if want := []int{4, 7, 13, 15, 16, 17, 18, 20, 22, 24, 26}; !slices.Equal(lines, want) {
		t.Errorf("physical source lines = %v, want %v", lines, want)
	}
	other := pkg + "/other.go"
	if got := scan.ForFile(pkg, other); got.LocationWarning == "" || len(got.Capabilities) > 0 {
		t.Fatalf("unrelated file: %+v", got)
	}
	if got := reports[pkg].NamesForAI(review.Change{Path: "vendor/" + other}, "@@ -0,0 +4 @@\n+call()\n"); len(got) > 0 {
		t.Fatalf("unrelated AI hints: %v", got)
	}
	module := scan.ForModule(map[string]bool{pkg: true})
	if len(module.LocationWarnings) != 1 || len(module.NewCapabilities) != 2 || module.NewCapabilities[1].Name != "NETWORK" || module.NewCapabilities[1].Count != 0 {
		t.Fatalf("package gains and source coverage: %+v", module)
	}
}

func TestFileCapabilityChains(t *testing.T) {
	t.Parallel()
	const file = "dep/a.go"
	sym := func(name string) unique.Handle[Symbol] { return unique.Make(Symbol{Function: name}) }
	steps := []unique.Handle[Symbol]{sym("helper"), sym("os.ReadFile")}
	chains := chainBuilder{ids: make(map[chainLink]int)}
	id := chains.intern(steps)
	if id != chains.intern(steps) || len(chains.links) != 2 {
		t.Fatalf("duplicated chain: %+v", chains.links)
	}
	suffix := chains.intern(steps[1:])
	other := chains.intern([]unique.Handle[Symbol]{sym("other"), steps[1]})
	if len(chains.links) != 3 || other == id || suffix == id {
		t.Fatal("shared suffix was duplicated")
	}
	site := func(line, chain int) CapabilityLocation {
		return CapabilityLocation{Location: Location{Path: file, Line: line}, ChainID: chain}
	}
	caps := []Capability{
		{Name: "FILES", Type: "direct", Locations: []CapabilityLocation{site(1, id), site(2, id)}},
		{Name: "FILES", Type: "transitive", Locations: []CapabilityLocation{site(3, other)}},
	}
	scan := CapabilityScan{Packages: CapabilityReports{"dep": {Capabilities: caps, NewCapabilities: caps}}, chains: chains.links}
	report := scan.ForFile("dep", file)
	if !slices.Equal(report.Gained, []string{"FILES"}) || len(report.DirectChains) != 1 || !slices.Equal(report.DirectChains[id], []Symbol{{Function: "helper"}, {Function: "os.ReadFile"}}) {
		t.Fatalf("gains or inline direct explanations: %+v", report)
	}
	if via, ok := scan.Chain(other); !ok || !slices.Equal(via, []Symbol{{Function: "other"}, {Function: "os.ReadFile"}}) {
		t.Fatal("wrong order in expanded chain")
	}
}

func TestCapabilityCallSpans(t *testing.T) {
	t.Parallel()
	const prefix = "\t_ = \"🌱\u200b\"; "
	const fn = "alias.Read"
	const body = prefix + fn + "(name); " + fn + "(other)"
	source := "package dep\nfunc calls() {\n" + body + "\n\tdefer f[int]()\n}"
	site := func(line, col int) CapabilityLocation {
		return CapabilityLocation{Location: Location{Path: "dep/a.go", Line: line}, Column: col}
	}
	locations := []CapabilityLocation{
		site(3, strings.Index(body, "(name)")+1),
		site(3, strings.Index(body, "(other)")+1),
		site(3, 0), site(3, 2), site(4, 2),
	}
	reports := CapabilityReports{"dep": {Capabilities: []Capability{{Name: "FILES", Locations: locations}}}}
	report := (CapabilityScan{Packages: reports}).ForFile("dep", "dep/a.go")
	report.MarkCalls(source)
	for i, loc := range report.Capabilities[0].Locations {
		if locations[i].End != 0 {
			t.Fatal("file view mutated shared scan locations")
		}
		var start, end int
		switch i {
		case 0, 1:
			before := prefix
			if i == 1 {
				before += fn + "(name); "
			}
			start = len(utf16.Encode([]rune(display.Source(before))))
			end = start + len(fn)
		case 4:
			start, end = 7, 8
		}
		if loc.Start != start || loc.End != end {
			t.Errorf("site %d: span [%d,%d), want [%d,%d)", i, loc.Start, loc.End, start, end)
		}
	}
}

func TestModuleCapabilityLocations(t *testing.T) {
	t.Parallel()
	const file = "dep/a.go"
	const doc = "https://pkg.go.dev/os#Getenv"
	read := Location{file, 3, "os.Getenv"}
	lookup := Location{file, 3, "os.LookupEnv"}
	caps := []Capability{{Name: "READ_SYSTEM_STATE", Locations: []CapabilityLocation{
		{Location: read, Column: 10},
		{Location: read, Column: 25, DocURL: doc},
		{Location: lookup, Column: 40},
	}}}
	reports := CapabilityReports{"dep": {Capabilities: caps, NewCapabilities: caps}}
	packages := map[string]bool{"dep": true}
	module := (CapabilityScan{Packages: reports}).ForModule(packages)
	data, err := json.Marshal(module)
	if err != nil || bytes.Contains(data, []byte(`"locations":`)) {
		t.Fatalf("expected counts in the initial response: %s, %v", data, err)
	}
	want := []CapabilityLocation{{Location: read, DocURL: doc}, {Location: lookup}}
	for i, groups := range [][]ModuleCapability{module.Capabilities, module.NewCapabilities} {
		if len(groups) != 1 || groups[0].Count != len(want) {
			t.Fatalf("module summary = %+v, want one group with %d sites", groups, len(want))
		}
		got, ok := reports.ModuleLocations(packages, groups[0].Name, groups[0].Type, i == 1)
		if !ok || !slices.Equal(got, want) {
			t.Errorf("module locations = %+v, want %+v", got, want)
		}
	}
	sites := (CapabilityScan{Packages: reports}).ForFile("dep", file).Capabilities[0].Locations
	if len(sites) != 3 || sites[0].Column != 10 || sites[1].Column != 25 {
		t.Errorf("file lost column-level call sites: %+v", sites)
	}
}

func TestCapabilityDocURL(t *testing.T) {
	t.Parallel()
	const root = "example.org/dep"
	const nested = root + "/nested"
	const local = root + "/local"
	p := &review.ScanProject{Lines: map[string]int{
		root + "/dep.go": 2, nested + "/sub/sub.go": 2, local + "/file.go": 2,
	}, Manifest: []byte("# " + root + " v2.0.0+incompatible\n# " + nested + " v1.2.0 => example.org/fork v1.4.0\n# " + local + " v1.0.0 => ../local\n")}
	d := newCapabilityDocs(t.Context(), p)
	// Use a known standard library version independently of the test runner.
	gorootOut, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	d.goroot, d.tool = strings.TrimSpace(string(gorootOut)), "go1.24.0"
	for _, tc := range []struct{ pkg, name, want string }{
		{root, root + ".Read", root + "@v2.0.0+incompatible#Read"},
		{nested + "/sub", "(*" + nested + "/sub.Client).Fetch", "example.org/fork@v1.4.0/sub#Client.Fetch"},
		{root, "(" + root + ".Value).Check", root + "@v2.0.0+incompatible#Value.Check"},
		{root, root + ".Collect[[]byte]", root + "@v2.0.0+incompatible#Collect"},
		{root, "(*" + root + ".List[int]).Pick", root + "@v2.0.0+incompatible#List.Pick"},
		{"net/http", "(*net/http.Client).Do", "net/http@go1.24.0#Client.Do"},
		{"net", "net.Dial", "net@go1.24.0#Dial"},
		{local, local + ".Read", ""},
		{"unknown.example/package", "unknown.example/package.Read", ""},
		{"unknownpackage", "unknownpackage.Read", ""},
		{root, "other/package.Read", ""},
		{root, root + ".private", ""},
		{root, root + ".Read$1", ""},
		{root, "(*" + root + ".Value).Read$bound", ""},
		{root, "(" + root + ".value).Read", ""},
		{root, "(" + root + ".Value).read", ""},
	} {
		want := tc.want
		if want != "" {
			want = "https://pkg.go.dev/" + want
		}
		if got := d.symbolURL(tc.pkg, tc.name); got != want {
			t.Errorf("documentation for %s in %s = %q, want %q", tc.name, tc.pkg, got, want)
		}
	}
}

func TestFileDocURL(t *testing.T) {
	t.Parallel()
	const module = "github.com/go-logr/logr"
	for _, tc := range []struct{ file, status, version, want string }{
		{"funcr/funcr.go", "M", "v1.4.3", module + "@v1.4.3/funcr"},
		{"funcr/funcr.go", "D", "", module + "@v1.4.2/funcr"},
		{"CHANGES.md", "M", "v1.4.3", module + "@v1.4.3"},
		{"funcr/funcr.go", "M", "v1.4.3 => example.org/fork v1.5.0", "example.org/fork@v1.5.0/funcr"},
		{"funcr/funcr.go", "M", "v1.4.3 => ../local", ""},
	} {
		c := review.Change{Path: "vendor/" + module + "/" + tc.file, Module: module, Status: tc.status, OldVersion: "v1.4.2", NewVersion: tc.version}
		want := tc.want
		if want != "" {
			want = "https://pkg.go.dev/" + want
		}
		if got := FileDocURL(c); got != want {
			t.Errorf("%s (%s, %q): got %q, want %q", tc.file, tc.status, tc.version, got, want)
		}
	}
}

func TestCapabilityNamesForAI(t *testing.T) {
	t.Parallel()
	c := review.Change{Path: "vendor/pkg/file.go", Status: "M"}
	capability := func(name, path string, line int) Capability {
		return Capability{Name: name, Locations: []CapabilityLocation{{Location: Location{Path: path, Line: line, Function: "untrusted-function"}, DocURL: "untrusted-url"}}}
	}
	report := CapabilityReport{
		Capabilities: []Capability{capability("ALREADY_PRESENT", "pkg/file.go", 14)},
		NewCapabilities: []Capability{
			capability("CONTEXT", "pkg/file.go", 17),
			capability("NETWORK", "pkg/file.go", 14),
			capability("NETWORK", "pkg/file.go", 60),
			capability("OLD_LINE_NUMBER", "pkg/file.go", 4),
			capability("OTHER_FILE_ONLY", "pkg/other.go", 14),
			capability("OUTSIDE_HUNKS", "pkg/file.go", 50),
		},
	}
	if got := report.NamesForAI(c, testrepo.Patch); !slices.Equal(got, []string{"NETWORK"}) {
		t.Errorf("capability names = %q", got)
	}
	if got := report.NamesForAI(c, "@@ -14 +13,0 @@\n-deleted\n"); len(got) != 0 {
		t.Errorf("deletion-only diff supplied %q", got)
	}
	if got := report.FileComparison("pkg/file.go").Gained; !slices.Equal(got, []string{"CONTEXT", "NETWORK", "OLD_LINE_NUMBER", "OUTSIDE_HUNKS"}) {
		t.Errorf("file comparison lost call sites: %q", got)
	}
	report.ComparisonUnavailable = "skipped"
	if got := report.NamesForAI(c, testrepo.Patch); len(got) != 0 {
		t.Errorf("incomplete comparison supplied %q", got)
	}
}

func TestCapslockVendoredModule(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const pkg = "example.org/dep"
	testrepo.Write(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire "+pkg+" v1.0.0\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n## explicit; go 1.24\n"+pkg+"\n"+pkg+"/tagged\n"+pkg+"/broken\n"+pkg+"/illtyped\n"+pkg+"/dependent\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/tagged/dep.go", "//go:build vendorseal_fixture\n\npackage tagged\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/broken/dep.go", "package broken\nimport _ \"example.org/missing\"\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/illtyped/dep.go", "package illtyped\nvar _ int = true\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dependent/dep.go", "package dependent\nimport _ \""+pkg+"/illtyped\"\n")
	r, err := openFixture(t, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	bin := filepath.Join(t.TempDir(), "capslock")
	script := `#!/bin/sh
set -eu
[ "$GO111MODULE,$GOPROXY,$CGO_ENABLED,$GOFLAGS" = "on,off,0,-mod=vendor" ]
[ -f vendor/example.org/dep/dep.go ]
if [ "$2" = "-packages=example.org/dep,example.org/dep/dependent,example.org/dep/illtyped" ]; then
    echo "Some packages had errors. Aborting analysis." >&2
    exit 2
fi
[ "$*" = "-force_local_module -packages=example.org/dep -output=json" ]
echo '{"packageInfo":[{"path":"example.org/dep"}]}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(t.TempDir(), "cache")
	report, err := ScanCapabilities(t.Context(), r, CapabilityOptions{Binary: bin, CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	if report.Packages[pkg].Capabilities == nil || !strings.Contains(report.Packages[pkg+"/tagged"].Unavailable, "Build constraints") || !strings.Contains(report.Packages[pkg+"/broken"].Unavailable, "example.org/missing") {
		t.Fatalf("unexpected coverage: %+v", report)
	}
	for _, name := range []string{"illtyped", "dependent"} {
		if reason := report.Packages[pkg+"/"+name].Unavailable; !strings.Contains(reason, "cannot use true") {
			t.Errorf("%s: expected compiler diagnostic, got %q", name, reason)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(cacheDir, "vendorseal", "capslock")); err != nil || len(entries) != 0 {
		t.Fatalf("cached a scan that ran on a reduced set of roots: %v, %v", entries, err)
	}
}

func TestCapslockPackageQuerySyntax(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"tool", "work", "example.org/codec@v1.0.0", "example.org/mode=fast"} {
		if err := root.MkdirAll(name, 0700); err != nil {
			t.Fatal(err)
		}
		if capabilityTargetProblem(root, dir, name) == "" {
			t.Errorf("accepted reserved package query %q as a scan target", name)
		}
	}
}

func TestCapslockNoWorkingCoverage(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	const pkg = "example.org/dep"
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	tree := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\nvar _ int = true\n")
	r, err := openFixture(t, dir, tree, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	bin := filepath.Join(t.TempDir(), "capslock")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'Some packages had errors. Aborting analysis.' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	scan, err := ScanCapabilities(t.Context(), r, CapabilityOptions{
		Binary: bin,
		StartBaseline: func(func(context.Context) error, func(error)) {
			t.Fatal("started baseline comparison without working coverage")
		},
	})
	if err != nil || scan.Comparison != nil || !strings.Contains(scan.Packages[pkg].Unavailable, "cannot use true") {
		t.Fatalf("expected skipped package and no baseline job: %+v, %v", scan, err)
	}
}

func TestCapslockWorkingSnapshot(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	const pkg = "example.org/dep"
	const file = "vendor/" + pkg + "/f.go"
	testrepo.Write(t, dir, "go.mod", "module example.org/project\ngo 1.24\n")
	testrepo.Write(t, dir, file, "package dep\n")
	testrepo.Write(t, dir, "vendor/example.org/other/o.go", "package other\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n# example.org/other v2.0.0\n")
	r, err := openFixture(t, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	bin := filepath.Join(t.TempDir(), "capslock")
	script := `#!/bin/sh
set -eu
[ "$GO111MODULE,$GOPROXY,$GOPACKAGESDRIVER,$CGO_ENABLED,$GOFLAGS,$GOTOOLCHAIN" = "off,off,off,0,,local" ]
[ "$(cat example.org/dep/f.go)" = 'package dep' ]
[ "$(cat "$GOPATH/src/example.org/other/o.go")" = 'package other' ]
[ "$*" = '-force_local_module -packages=example.org/dep,example.org/other -output=json' ]
echo '{"packageInfo":[{"path":"example.org/dep"},{"path":"example.org/other"}]}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	opts := CapabilityOptions{Binary: bin, CacheDir: cacheDir}
	got, err := ScanCapabilities(t.Context(), r, opts)
	if err != nil || len(got.Packages) != 2 || got.Packages[pkg].Capabilities == nil {
		t.Fatalf("got %v, %v", got, err)
	}
	testrepo.Write(t, dir, file, "package changed\n")
	if _, err := ScanCapabilities(t.Context(), r, opts); !errors.Is(err, review.ErrChanged) {
		t.Fatalf("changed source: got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ScanCapabilities(ctx, r, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: got %v", err)
	}
}

func TestCapslockUnusableParentMetadata(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	const pkg = "example.org/dep"
	const source = "vendor/" + pkg + "/dep.go"
	const manifest = "# example.org/dep v1.0.0\n## explicit; go 1.24\nexample.org/dep\n"
	const mod = "module example.org/project\ngo 1.24\nrequire example.org/dep v1.0.0\n"
	const script = `#!/bin/sh
set -eu
[ "$GO111MODULE,$GOPROXY,$GOWORK" = "off,off,off" ]
[ "$PWD" -ef "$GOPATH/src" ]
[ ! -f go.mod ]
[ "$(cat example.org/dep/dep.go)" = "package dep" ]
[ "$2" = "-packages=example.org/dep" ]
echo '{"packageInfo":[{"path":"example.org/dep"}]}'
`
	bin := filepath.Join(t.TempDir(), "capslock")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, mod, work string }{
		{"inconsistent vendor", mod + "require example.org/extra v1.0.0\n", ""},
		{"malformed go.mod", "module example.org/project\nunknown directive\n", ""},
		{"absolute workspace member", mod, fmt.Sprintf("go 1.24\nuse %q\n", filepath.Join(t.TempDir(), "member"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testrepo.Git(t, dir, "init", "-q")
			testrepo.Write(t, dir, "go.mod", tc.mod)
			if tc.work != "" {
				testrepo.Write(t, dir, "go.work", tc.work)
			}
			testrepo.Write(t, dir, "vendor/modules.txt", manifest)
			testrepo.Write(t, dir, source, "package dep\n")
			r, err := openFixture(t, dir, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			opts := CapabilityOptions{Binary: bin, CacheDir: filepath.Join(t.TempDir(), "cache")}
			report, err := ScanCapabilities(t.Context(), r, opts)
			if err != nil || report.Packages[pkg].Capabilities == nil {
				t.Fatalf("scan: %v, %v", report, err)
			}
			testrepo.Write(t, dir, source, "package changed\n")
			if _, err := ScanCapabilities(t.Context(), r, opts); !errors.Is(err, review.ErrChanged) {
				t.Fatalf("expected snapshot change, got %v", err)
			}
		})
	}
}

func TestBaselineExcludedPackageReportsNewCapabilities(t *testing.T) {
	t.Parallel()
	const pkg = "example.org/dep"
	base := buildCapabilityBaseline(CapabilityReports{
		pkg: {Unavailable: "No Go files for linux/amd64.", Excluded: true},
	})
	work := CapabilityReports{
		pkg: {
			Platform:     "linux/amd64",
			Capabilities: []Capability{{Name: "NETWORK", Type: "direct"}},
		},
	}
	work.compare(base, nil)
	got := work[pkg]
	if got.ComparisonUnavailable != "" || len(got.NewCapabilities) != 1 || got.NewCapabilities[0].Name != "NETWORK" {
		t.Fatalf("newly buildable package after excluded base = %+v", got)
	}
}

func TestRunCapslockTruncatedExitError(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	const pkg = "example.org/dep"
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\nrequire "+pkg+" v1.0.0\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n## explicit; go 1.24\n"+pkg+"\n")
	r, err := openFixture(t, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	bin := filepath.Join(t.TempDir(), "capslock")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '{\"packageInfo\":[{\"path\":\"'\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanCapabilities(t.Context(), r, CapabilityOptions{Binary: bin}); err == nil || !strings.Contains(err.Error(), "capslock: exit status 1") {
		t.Fatalf("truncated crash error = %v, want capslock exit status", err)
	}
}

func TestTargetCapslockAndGovulncheck(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire example.org/dep v1.0.0\n")
	testrepo.Write(t, dir, "app.go", "package app\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n## explicit; go 1.23\nexample.org/dep/linuxonly\nexample.org/dep/darwinonly\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/linuxonly/a.go", "//go:build linux\n\npackage linuxonly\n")
	testrepo.Write(t, dir, "vendor/example.org/dep/darwinonly/a.go", "//go:build darwin\n\npackage darwinonly\n")

	r, err := openFixture(t, dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, tc := range []struct {
		target      review.Target
		wantBuild   string
		wantExclude string
	}{
		{review.Target{GOOS: "linux", GOARCH: "amd64"}, "example.org/dep/linuxonly", "example.org/dep/darwinonly"},
		{review.Target{GOOS: "darwin", GOARCH: "arm64"}, "example.org/dep/darwinonly", "example.org/dep/linuxonly"},
	} {
		p, err := r.StageWorking(t.Context(), t.TempDir(), tc.target)
		if err != nil {
			t.Fatal(err)
		}
		project, err := prepareCapabilities(t.Context(), r, p, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(project.targets) != 1 || project.targets[0] != tc.wantBuild {
			t.Errorf("%s buildable targets = %v, want [%s]", tc.target, project.targets, tc.wantBuild)
		}
		excl := project.reports[tc.wantExclude]
		wantMsg := "Build constraints exclude this package on " + tc.target.String() + " (cgo disabled)."
		if !excl.Excluded || excl.Unavailable != wantMsg || excl.Platform != tc.target.String() {
			t.Errorf("%s excluded report = %+v, want %q", tc.target, excl, wantMsg)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}
	bin := filepath.Join(t.TempDir(), "govulncheck")
	const script = `#!/bin/sh
set -eu
[ "$GOOS/$GOARCH/$CGO_ENABLED" = "linux/amd64/0" ]
printf '{"config":{"protocol_version":"v1.0.0","scan_level":"symbol"}}\n'
printf '{"sbom":{"roots":["example.org/app"],"modules":[]}}\n'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	vulnReport, err := ScanVulnerabilities(t.Context(), r, VulnOptions{
		Binary: bin,
		Target: review.Target{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("ScanVulnerabilities(linux/amd64): %v", err)
	}
	if vulnReport.Platform != "linux/amd64" {
		t.Fatalf("vuln report platform = %q, want linux/amd64", vulnReport.Platform)
	}
}

func TestCapslockSyncBaselineCancellation(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	const pkg = "example.org/dep"
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\ngo 1.24\nrequire "+pkg+" v1.0.0\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n## explicit; go 1.24\n"+pkg+"\n")
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "vendor/"+pkg+"/dep.go", "package dep\nfunc Added() {}\n")
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	t.Run("canceled", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "capslock")
		started := bin + ".base-started"
		script := `#!/bin/sh
set -eu
case " $* " in
    *" -granularity=package "*)
        : > "$0.base-started"
        exec sleep 30
        ;;
esac
echo '{"packageInfo":[{"path":"example.org/dep"}],"capabilityInfo":[{"packageDir":"example.org/dep","capabilityName":"NETWORK"}]}'
`
		if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := ScanCapabilities(ctx, r, CapabilityOptions{Binary: bin})
			errCh <- err
		}()
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				break
			}
			select {
			case err := <-errCh:
				t.Fatalf("ScanCapabilities exited before baseline started: %v", err)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled synchronous baseline error = %v, want context.Canceled", err)
		}
	})

	t.Run("baseline error degrades gracefully", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "capslock")
		script := `#!/bin/sh
set -eu
case " $* " in
    *" -granularity=package "*)
        echo "base scanner failed" >&2
        exit 1
        ;;
esac
echo '{"packageInfo":[{"path":"example.org/dep"}],"capabilityInfo":[{"packageDir":"example.org/dep","capabilityName":"NETWORK"}]}'
`
		if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		scan, err := ScanCapabilities(t.Context(), r, CapabilityOptions{Binary: bin})
		if err != nil {
			t.Fatalf("unexpected error on non-context baseline failure: %v", err)
		}
		if !scan.ComparisonFailed() {
			t.Fatal("expected ComparisonFailed() == true")
		}
		got := scan.Packages[pkg]
		if len(got.Capabilities) != 1 || got.Capabilities[0].Name != "NETWORK" || !strings.Contains(got.ComparisonUnavailable, "base scanner failed") {
			t.Fatalf("unexpected degraded report: %+v", got)
		}
	})
}
