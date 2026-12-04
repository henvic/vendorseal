package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unique"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestPackageBatches(t *testing.T) {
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
	if err != nil || !reflect.DeepEqual(scanned, roots) || !reflect.DeepEqual(calls, []string{"abcde", "ab", "cde", "c", "de"}) {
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
	if !errors.Is(err, failed) || !reflect.DeepEqual(calls, []string{"abcde", "ab"}) {
		t.Fatalf("calls %v, error %v", calls, err)
	}
	if err := runPackageBatches(roots[:1], func([]string) error { return limit }); err != limit {
		t.Fatalf("single-root error %v, want %v", err, limit)
	}
}

func TestCapslockCallSites(t *testing.T) {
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
	got, err := readCapabilities(strings.NewReader(report), roots, callSources{lines: map[string]int{"example.org/a/a.go": 4, "example.org/b/b.go": 8}}, docs, &chains)
	if err != nil {
		t.Fatal(err)
	}
	want := []webCapability{
		{Name: "FILES", Type: "transitive", Locations: []webCapabilityLocation{{webLocation: webLocation{"example.org/a/a.go", 3, "example.org/b.Open"}, DocURL: "https://pkg.go.dev/example.org/b@v1.2.3#Open", ChainID: 1}}},
		{Name: "NETWORK", Type: "direct", Locations: []webCapabilityLocation{}},
	}
	scan := capabilityScan{packages: got, chains: chains.links}
	if via := scan.chain(1); !reflect.DeepEqual(via, []webSymbol{{Function: "os.Open"}}) {
		t.Fatalf("shortest path = %+v", via)
	}
	if !reflect.DeepEqual(got["example.org/a"].Capabilities, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if got["example.org/a"].LocationWarning == "" || got["example.org/b"].LocationWarning != "" {
		t.Errorf("location warnings for out-of-range site %q, absent and foreign sites %q",
			got["example.org/a"].LocationWarning, got["example.org/b"].LocationWarning)
	}
	if caps := got["example.org/b"].Capabilities; len(caps) != 1 || caps[0].Name != "FILES" || !reflect.DeepEqual(caps[0].Locations, []webCapabilityLocation{{webLocation: webLocation{"example.org/b/b.go", 7, "os.Open"}}}) {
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
		if _, err := readCapabilities(strings.NewReader(invalid), roots, callSources{}, docs, &chains); err == nil {
			t.Error("accepted incomplete or unexpected Capslock output")
		}
	}
}

func TestCapabilityLineDirectives(t *testing.T) {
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
	p, err := r.StageWorking(t.Context(), t.TempDir())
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
	reports, err := readCapabilities(strings.NewReader(output), []string{pkg}, sources, &capabilityDocs{}, &chainBuilder{})
	if err != nil {
		t.Fatal(err)
	}
	reports.compare(nil, nil)
	scan := capabilityScan{packages: reports}
	report := scan.forFile(pkg, file)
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
	if got := scan.forFile(pkg, other); got.LocationWarning == "" || len(got.Capabilities) > 0 {
		t.Fatalf("unrelated file: %+v", got)
	}
	if got := reports[pkg].namesForAI(review.Change{Path: "vendor/" + other}, "@@ -0,0 +4 @@\n+call()\n"); len(got) > 0 {
		t.Fatalf("unrelated AI hints: %v", got)
	}
	module := scan.forModule(map[string]bool{pkg: true})
	if len(module.LocationWarnings) != 1 || len(module.NewCapabilities) != 2 || module.NewCapabilities[1].Name != "NETWORK" || module.NewCapabilities[1].Count != 0 {
		t.Fatalf("package gains and source coverage: %+v", module)
	}
}

func TestFileCapabilityChains(t *testing.T) {
	const file = "dep/a.go"
	sym := func(name string) unique.Handle[webSymbol] { return unique.Make(webSymbol{Function: name}) }
	steps := []unique.Handle[webSymbol]{sym("helper"), sym("os.ReadFile")}
	chains := chainBuilder{ids: make(map[chainLink]int)}
	id := chains.intern(steps)
	if id != chains.intern(steps) || len(chains.links) != 2 {
		t.Fatalf("duplicated chain: %+v", chains.links)
	}
	suffix := chains.intern(steps[1:])
	other := chains.intern([]unique.Handle[webSymbol]{sym("other"), steps[1]})
	if len(chains.links) != 3 || other == id || suffix == id {
		t.Fatal("shared suffix was duplicated")
	}
	site := func(line, chain int) webCapabilityLocation {
		return webCapabilityLocation{webLocation: webLocation{Path: file, Line: line}, ChainID: chain}
	}
	caps := []webCapability{
		{Name: "FILES", Type: "direct", Locations: []webCapabilityLocation{site(1, id), site(2, id)}},
		{Name: "FILES", Type: "transitive", Locations: []webCapabilityLocation{site(3, other)}},
	}
	scan := capabilityScan{packages: capabilityReports{"dep": {Capabilities: caps, NewCapabilities: caps}}, chains: chains.links}
	report := scan.forFile("dep", file)
	if !slices.Equal(report.Gained, []string{"FILES"}) || len(report.DirectChains) != 1 || !slices.Equal(report.DirectChains[id], []webSymbol{{Function: "helper"}, {Function: "os.ReadFile"}}) {
		t.Fatalf("gains or inline direct explanations: %+v", report)
	}
	if !slices.Equal(scan.chain(other), []webSymbol{{Function: "other"}, {Function: "os.ReadFile"}}) {
		t.Fatal("wrong order in expanded chain")
	}
}

func TestCapabilityCallSpans(t *testing.T) {
	const prefix = "\t_ = \"🌱\u200b\"; "
	const fn = "alias.Read"
	const body = prefix + fn + "(name); " + fn + "(other)"
	source := "package dep\nfunc calls() {\n" + body + "\n\tdefer f[int]()\n}"
	site := func(line, col int) webCapabilityLocation {
		return webCapabilityLocation{webLocation: webLocation{Path: "dep/a.go", Line: line}, Column: col}
	}
	locations := []webCapabilityLocation{
		site(3, strings.Index(body, "(name)")+1),
		site(3, strings.Index(body, "(other)")+1),
		site(3, 0), site(3, 2), site(4, 2),
	}
	reports := capabilityReports{"dep": {Capabilities: []webCapability{{Name: "FILES", Locations: locations}}}}
	report := (capabilityScan{packages: reports}).forFile("dep", "dep/a.go")
	report.markCalls(source)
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
	const file = "dep/a.go"
	const doc = "https://pkg.go.dev/os#Getenv"
	read := webLocation{file, 3, "os.Getenv"}
	lookup := webLocation{file, 3, "os.LookupEnv"}
	caps := []webCapability{{Name: "READ_SYSTEM_STATE", Locations: []webCapabilityLocation{
		{webLocation: read, Column: 10},
		{webLocation: read, Column: 25, DocURL: doc},
		{webLocation: lookup, Column: 40},
	}}}
	reports := capabilityReports{"dep": {Capabilities: caps, NewCapabilities: caps}}
	packages := map[string]bool{"dep": true}
	module := (capabilityScan{packages: reports}).forModule(packages)
	data, err := json.Marshal(module)
	if err != nil || bytes.Contains(data, []byte(`"locations":`)) {
		t.Fatalf("expected counts in the initial response: %s, %v", data, err)
	}
	want := []webCapabilityLocation{{webLocation: read, DocURL: doc}, {webLocation: lookup}}
	for i, groups := range [][]webModuleCapability{module.Capabilities, module.NewCapabilities} {
		if len(groups) != 1 || groups[0].Count != len(want) {
			t.Fatalf("module summary = %+v, want one group with %d sites", groups, len(want))
		}
		got, ok := reports.moduleLocations(packages, capabilityKey{groups[0].Name, groups[0].Type}, i == 1)
		if !ok || !slices.Equal(got, want) {
			t.Errorf("module locations = %+v, want %+v", got, want)
		}
	}
	sites := (capabilityScan{packages: reports}).forFile("dep", file).Capabilities[0].Locations
	if len(sites) != 3 || sites[0].Column != 10 || sites[1].Column != 25 {
		t.Errorf("file lost column-level call sites: %+v", sites)
	}
}

func TestCapabilityDocURL(t *testing.T) {
	const root = "example.org/dep"
	const nested = root + "/nested"
	const local = root + "/local"
	p := &review.ScanProject{Lines: map[string]int{
		root + "/dep.go": 2, nested + "/sub/sub.go": 2, local + "/file.go": 2,
	}, Manifest: []byte("# " + root + " v2.0.0+incompatible\n# " + nested + " v1.2.0 => example.org/fork v1.4.0\n# " + local + " v1.0.0 => ../local\n")}
	d := newCapabilityDocs(t.Context(), p)
	// Use a known standard library version independently of the test runner.
	d.goroot, d.tool = runtime.GOROOT(), "go1.24.0"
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

func TestCapslockVendoredModule(t *testing.T) {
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
	api := newWebAPI(t.Context(), r, "", "")
	api.userCacheDir = filepath.Join(t.TempDir(), "cache")
	report, err := api.scanCapabilities(t.Context(), bin, r)
	if err != nil {
		t.Fatal(err)
	}
	if report.packages[pkg].Capabilities == nil || !strings.Contains(report.packages[pkg+"/tagged"].Unavailable, "Build constraints") || !strings.Contains(report.packages[pkg+"/broken"].Unavailable, "example.org/missing") {
		t.Fatalf("unexpected coverage: %+v", report)
	}
	for _, name := range []string{"illtyped", "dependent"} {
		if reason := report.packages[pkg+"/"+name].Unavailable; !strings.Contains(reason, "cannot use true") {
			t.Errorf("%s: expected compiler diagnostic, got %q", name, reason)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(api.userCacheDir, "vendorseal", "capslock")); err != nil || len(entries) != 0 {
		t.Fatalf("cached a scan that ran on a reduced set of roots: %v, %v", entries, err)
	}
}

func TestCapslockMixedManifestEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	const pkg = "example.org/dep"
	const source = pkg + "/dep.go"
	const ambiguous = pkg + "/schema.go"
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A directory ending in .go is a valid package. Both valid roots must
	// reach Capslock together, regardless of how Go loaded the project.
	script := `#!/bin/sh
set -eu
[ "$2" = "-packages=example.org/dep,example.org/dep/codec.go" ]
echo '{"packageInfo":[{"path":"example.org/dep"},{"path":"example.org/dep/codec.go"}],"capabilityInfo":[{"packageDir":"example.org/dep","capabilityName":"FILES"},{"packageDir":"example.org/dep/codec.go","capabilityName":"NETWORK"}]}'
`
	if err := os.WriteFile(filepath.Join(bin, "capslock"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"module", "GOPATH fallback"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			testrepo.Git(t, dir, "init", "-q")
			mod := "module example.org/app\ngo 1.24\n"
			manifest := "# " + pkg + " v1.0.0\n## explicit; go 1.24\n" + pkg + "\n" + pkg + "/codec.go\n" + source + "\n"
			wantSkipped := []webSkippedPackage{{source, "No package directory at this path in the reviewed vendor tree."}}
			if name == "module" {
				mod += "require " + pkg + " v1.0.0\n"
				// This import path is a package inside vendor, but denotes
				// a source file when interpreted relative to Go's directory.
				testrepo.Write(t, dir, ambiguous, "package schema\n")
				testrepo.Write(t, dir, "vendor/"+ambiguous+"/types.go", "package schema\n")
				manifest += ambiguous + "\n"
				wantSkipped = append(wantSkipped, webSkippedPackage{ambiguous, "This import path names a source file in the Go working directory."})
			}
			testrepo.Write(t, dir, "go.mod", mod)
			testrepo.Write(t, dir, "vendor/modules.txt", manifest)
			testrepo.Write(t, dir, "vendor/"+source, "package dep\n")
			testrepo.Write(t, dir, "vendor/"+pkg+"/codec.go/codec.go", "package codec\n")
			r, err := openFixture(t, dir, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			api := newWebAPI(t.Context(), r, "", "")
			api.userCacheDir = ""
			mux := http.NewServeMux()
			api.routes(mux)
			var report webModuleCapabilityReport
			webRequest(t, mux, "/api/capabilities?module="+pkg, struct{}{}, http.StatusOK, &report)
			if len(report.Capabilities) != 2 || report.Capabilities[0].Name != "FILES" || report.Capabilities[1].Name != "NETWORK" {
				t.Errorf("capabilities from valid packages = %+v", report.Capabilities)
			}
			if want := []string{pkg, pkg + "/codec.go"}; !slices.Equal(report.Analyzed, want) {
				t.Errorf("analyzed packages = %v, want %v", report.Analyzed, want)
			}
			if !slices.Equal(report.Skipped, wantSkipped) {
				t.Errorf("skipped packages = %+v, want %+v", report.Skipped, wantSkipped)
			}
		})
	}
}

func TestCapslockPackageQuerySyntax(t *testing.T) {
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
	api := newWebAPI(t.Context(), r, "", "")
	api.userCacheDir = ""
	scan, err := api.scanCapabilities(t.Context(), bin, r)
	api.workers.Wait()
	if err != nil || scan.comparison != nil || !strings.Contains(scan.packages[pkg].Unavailable, "cannot use true") {
		t.Fatalf("expected skipped package and no baseline job: %+v, %v", scan, err)
	}
}

func TestCapslockWorkingSnapshot(t *testing.T) {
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
	api := newWebAPI(t.Context(), r, "", pkg)
	api.userCacheDir = filepath.Join(t.TempDir(), "cache")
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
	got, err := api.scanCapabilities(t.Context(), bin, api.review)
	if err != nil || len(got.packages) != 2 || got.packages[pkg].Capabilities == nil {
		t.Fatalf("got %v, %v", got, err)
	}
	testrepo.Write(t, dir, file, "package changed\n")
	if _, err := api.scanCapabilities(t.Context(), bin, api.review); !errors.Is(err, review.ErrChanged) {
		t.Fatalf("changed source: got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := api.scanCapabilities(ctx, bin, api.review); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: got %v", err)
	}
}

func TestCapslockUnusableParentMetadata(t *testing.T) {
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
			api := newWebAPI(t.Context(), r, "", "")
			api.userCacheDir = filepath.Join(t.TempDir(), "cache")
			report, err := api.scanCapabilities(t.Context(), bin, r)
			if err != nil || report.packages[pkg].Capabilities == nil {
				t.Fatalf("scan: %v, %v", report, err)
			}
			testrepo.Write(t, dir, source, "package changed\n")
			if _, err := api.scanCapabilities(t.Context(), bin, r); !errors.Is(err, review.ErrChanged) {
				t.Fatalf("expected snapshot change, got %v", err)
			}
		})
	}
}
