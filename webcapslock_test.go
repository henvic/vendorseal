package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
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
	const report = `{
  "packageInfo":[{"path":"example.org/a"},{"path":"example.org/b"},{"path":"example.org/c"}],
  "capabilityInfo":[
    {"packageDir":"example.org/a","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_TRANSITIVE","path":[
      {"package":"example.org/a","name":"example.org/a.Read"},
      {"package":"example.org/b","name":"example.org/b.Open","site":{"filename":"a.go","line":"3"}},
      {"package":"os","name":"os.Open","site":{"filename":"b.go","line":"7"}}]},
    {"packageDir":"example.org/a","capabilityName":"FILES","capabilityType":"CAPABILITY_TYPE_TRANSITIVE","path":[
      {"package":"example.org/a"},{"name":"example.org/b.Open","site":{"filename":"a.go","line":"3"}}]},
    {"packageDir":"example.org/a","capabilityName":"NETWORK","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[
      {"package":"example.org/a"},{"name":"net.Dial","site":{"filename":"a.go","line":"1024"}}]},
    {"packageDir":"example.org/b","capability":"CAPABILITY_FILES","capabilityType":"CAPABILITY_TYPE_DIRECT","path":[
      {"package":"example.org/b"},{"name":"os.Open","site":{"filename":"b.go","line":"7"}}]}]}`
	roots := []string{"example.org/a", "example.org/b", "example.org/c"}
	docs := &capabilityDocs{packages: map[string]string{"example.org/b": "example.org/b@v1.2.3"}}
	got, err := readCapabilities(strings.NewReader(report), roots, map[string]int{"example.org/a/a.go": 4, "example.org/b/b.go": 8}, docs)
	if err != nil {
		t.Fatal(err)
	}
	want := []webCapability{
		{Name: "FILES", Type: "transitive", Locations: []webCapabilityLocation{{webLocation{"example.org/a/a.go", 3, "example.org/b.Open"}, "https://pkg.go.dev/example.org/b@v1.2.3#Open"}}},
		{Name: "NETWORK", Type: "direct", Locations: []webCapabilityLocation{}},
	}
	if !reflect.DeepEqual(got["example.org/a"].Capabilities, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if caps := got["example.org/b"].Capabilities; len(caps) != 1 || caps[0].Name != "FILES" || !reflect.DeepEqual(caps[0].Locations, []webCapabilityLocation{{webLocation{"example.org/b/b.go", 7, "os.Open"}, ""}}) {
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
		if _, err := readCapabilities(strings.NewReader(invalid), roots, nil, docs); err == nil {
			t.Error("accepted incomplete or unexpected Capslock output")
		}
	}
}

func TestCapabilityDocURL(t *testing.T) {
	const root = "example.org/dep"
	const nested = root + "/nested"
	const local = root + "/local"
	p := &scanProject{dir: t.TempDir(), gopath: t.TempDir(), lines: map[string]int{
		root + "/dep.go": 2, nested + "/sub/sub.go": 2, local + "/file.go": 2,
	}, manifest: []byte("# " + root + " v2.0.0+incompatible\n# " + nested + " v1.2.0 => example.org/fork v1.4.0\n# " + local + " v1.0.0 => ../local\n")}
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
	fixtureGit(t, dir, "init", "-q")
	const pkg = "example.org/dep"
	fixtureFile(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire "+pkg+" v1.0.0\n")
	fixtureFile(t, dir, "vendor/modules.txt", "# "+pkg+" v1.0.0\n## explicit; go 1.24\n"+pkg+"\n"+pkg+"/tagged\n"+pkg+"/broken\n"+pkg+"/illtyped\n"+pkg+"/dependent\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/tagged/dep.go", "//go:build vendorseal_fixture\n\npackage tagged\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/broken/dep.go", "package broken\nimport _ \"example.org/missing\"\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/illtyped/dep.go", "package illtyped\nvar _ int = true\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/dependent/dep.go", "package dependent\nimport _ \""+pkg+"/illtyped\"\n")
	r, err := loadReviewFiles(dir, "", true)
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
	report, err := scanCapabilities(t.Context(), bin, r)
	if err != nil {
		t.Fatal(err)
	}
	if report[pkg].Capabilities == nil || !strings.Contains(report[pkg+"/tagged"].Unavailable, "Build constraints") || !strings.Contains(report[pkg+"/broken"].Unavailable, "example.org/missing") {
		t.Fatalf("unexpected coverage: %+v", report)
	}
	for _, name := range []string{"illtyped", "dependent"} {
		if reason := report[pkg+"/"+name].Unavailable; !strings.Contains(reason, "cannot use true") {
			t.Errorf("%s: expected compiler diagnostic, got %q", name, reason)
		}
	}
}

func TestCapslockWorkingSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	const pkg = "example.org/dep"
	const file = "vendor/" + pkg + "/f.go"
	fixtureFile(t, dir, "go.mod", "module example.org/project\ngo 1.24\n")
	fixtureFile(t, dir, file, "package dep\n")
	fixtureFile(t, dir, "vendor/example.org/other/o.go", "package other\n")
	fixtureFile(t, dir, "vendor/modules.txt", "# example.org/dep v1.0.0\n# example.org/other v2.0.0\n")
	r, err := loadReviewFiles(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	api := newWebAPI(t.Context(), r, "", pkg)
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
	got, err := scanCapabilities(t.Context(), bin, &api.review)
	if err != nil || len(got) != 2 || got[pkg].Capabilities == nil {
		t.Fatalf("got %v, %v", got, err)
	}
	fixtureFile(t, dir, file, "package changed\n")
	if _, err := scanCapabilities(t.Context(), bin, &api.review); !errors.Is(err, errReviewChanged) {
		t.Fatalf("changed source: got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := scanCapabilities(ctx, bin, &api.review); !errors.Is(err, context.Canceled) {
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
			fixtureGit(t, dir, "init", "-q")
			fixtureFile(t, dir, "go.mod", tc.mod)
			if tc.work != "" {
				fixtureFile(t, dir, "go.work", tc.work)
			}
			fixtureFile(t, dir, "vendor/modules.txt", manifest)
			fixtureFile(t, dir, source, "package dep\n")
			r, err := loadReviewFiles(dir, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			report, err := scanCapabilities(t.Context(), bin, r)
			if err != nil || report[pkg].Capabilities == nil {
				t.Fatalf("scan: %v, %v", report, err)
			}
			fixtureFile(t, dir, source, "package changed\n")
			if _, err := scanCapabilities(t.Context(), bin, r); !errors.Is(err, errReviewChanged) {
				t.Fatalf("expected snapshot change, got %v", err)
			}
		})
	}
}

func TestCapslockConfinesVendorLinks(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "vendor/example.org/dep/f.go", "package dep\n")
	if err := os.Symlink(dir, filepath.Join(dir, "vendor/example.org/dep/external")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	r, err := loadReviewFiles(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := prepareScanSources(t.Context(), r, filepath.Join(t.TempDir(), "src")); err == nil || !strings.Contains(err.Error(), "cannot analyze vendored link") {
		t.Fatalf("external link: got %v", err)
	}
}
