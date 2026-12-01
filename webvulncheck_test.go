package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestGovulncheckFindings(t *testing.T) {
	project := filepath.Join(t.TempDir(), "project")
	const config = `{"config":{"protocol_version":"v1.0.0","scan_level":"symbol"}}`
	const sbom = `{"SBOM":{"roots":["example.org/app/cmd","example.org/worker"],"modules":[{"path":"../local"},{"path":"../local"}]}}`
	const called = `{"finding":{"osv":"GO-2026-1234","fixed_version":"v1.4.0","trace":[
		{"module":"example.org/dep","version":"v1.2.0","package":"example.org/dep","function":"X","position":{"filename":"dep.go","line":2}},
		{"module":"example.org/fork","version":"v2.0.0","package":"example.org/entry/sub","function":"Y","position":{"filename":"../entry/sub/lib.go","line":6}},
		{"module":"../local","package":"example.org/local","function":"Read","position":{"filename":"../project/vendor/example.org/local/local.go","line":4}},
		{"module":"example.org/app","package":"example.org/app/cmd","function":"main","position":{"filename":"cmd/main.go","line":7}},
		{"module":"example.org/worker","package":"example.org/worker","function":"Run","position":{"filename":"worker.go","line":3}}
	]}}`
	const more = `{"finding":{"osv":"GO-2026-1234","fixed_version":"v1.4.0","trace":[{"module":"example.org/dep","version":"v1.2.0"}]}}
{"osv":{"id":"GO-2026-1234","summary":"Example advisory"}}
{"osv":{"id":"GO-2026-0000","summary":"Database record without a finding"}}
{"finding":{"osv":"GO-2026-2345","trace":[{"module":"stdlib","version":"v1.20.1","package":"net"}]}}
{"finding":{"osv":"GO-2026-3456","trace":[{"module":"a","version":"v1.0.0"}]}}`
	lines := map[string]int{"example.org/dep/dep.go": 3, "example.org/entry/sub/lib.go": 12, "example.org/local/local.go": 5}
	absolute := filepath.ToSlash(filepath.Join(filepath.Dir(project), "local"))
	locals := map[string]string{"../local": "example.org/local", absolute: "example.org/local"}
	foreignFile := strings.NewReplacer("../entry/sub/lib.go", "../entry/other/lib.go", `"line":6`, `"line":7`).Replace(called)
	absoluteCall := strings.NewReplacer(`"module":"../local"`, `"module":"`+absolute+`"`, `"line":4`, `"line":5`).Replace(called)
	got, err := readVulnerabilities([]byte(config+more+called+absoluteCall+foreignFile+sbom), project, lines, locals)
	if err != nil {
		t.Fatal(err)
	}
	want := webVulnReport{Platform: runtime.GOOS + "/" + runtime.GOARCH, Unversioned: []string{"example.org/local"}, Findings: []webVulnerability{
		{ID: "GO-2026-1234", Summary: "Example advisory", Level: "called", Module: "example.org/dep", Version: "v1.2.0", FixedVersion: "v1.4.0", Locations: []webVulnLocation{
			{webLocation{"example.org/app/cmd/main.go", 7, "main"}, true},
			{webLocation{"example.org/dep/dep.go", 2, "X"}, false},
			{webLocation{"example.org/entry/sub/lib.go", 6, "Y"}, false},
			{webLocation{"example.org/local/local.go", 4, "Read"}, false},
			{webLocation{"example.org/local/local.go", 5, "Read"}, false},
			{webLocation{"example.org/worker/worker.go", 3, "Run"}, true},
		}},
		{ID: "GO-2026-2345", Level: "imported", Module: "stdlib", Version: "v1.20.1", Locations: []webVulnLocation{}},
		{ID: "GO-2026-3456", Level: "required", Module: "a", Version: "v1.0.0", Locations: []webVulnLocation{}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	clean, err := readVulnerabilities([]byte(config+sbom), project, lines, locals)
	if err != nil || len(clean.Findings) != 0 || len(clean.Unversioned) != 1 {
		t.Fatalf("empty report: %+v, %v", clean, err)
	}
	for _, s := range []string{"", config + sbom[:len(sbom)-9], config + `{"SBOM":{"roots":[]}}`, strings.Replace(config, "symbol", "module", 1) + sbom, config + sbom + `{"finding":{"osv":"GO-2026-1234","trace":[]}}`} {
		if _, err := readVulnerabilities([]byte(s), project, lines, locals); err == nil {
			t.Errorf("accepted incomplete report %q", s)
		}
	}
}

func TestGovulncheckProject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	for _, name := range []string{"module", "module with linked source", "workspace"} {
		t.Run(name, func(t *testing.T) {
			dir := snapshotRepo(t)
			project := filepath.Join(dir, "app")
			fixtureFile(t, project, "go.mod", appModule("v1.0.0", "../dep"))
			fixtureFile(t, project, "app.go", "package app\nimport _ \""+testModule+"\"\n")
			if name == "module with linked source" {
				fixtureFile(t, dir, "shared/source.go", "package app\n")
				if err := os.Symlink("../shared/source.go", filepath.Join(project, "linked.go")); err != nil {
					t.Fatal(err)
				}
			}
			if name == "workspace" {
				project = dir
				fixtureFile(t, dir, "go.work", "go 1.23\nuse (\n ./app\n ./tool\n)\n")
				fixtureFile(t, dir, "tool/go.mod", "module example.org/tool\n\ngo 1.23\n")
				fixtureFile(t, dir, "tool/tool.go", "package tool\n")
			} else {
				// A checked-in vendor tree can differ from its replacement source.
				fixtureFile(t, project, "vendor/"+testModule+"/dep.go", "package dep\nconst Version = 1\n")
				fixtureFile(t, project, "vendor/modules.txt", "# "+testModule+" v1.0.0 => ../dep\n## explicit; go 1.23\n"+testModule+"\n# "+testModule+" => ../dep\n")
			}
			r, err := loadReviewFiles(project, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			fixtureFile(t, dir, "dep/dep.go", "package dep\nconst Version = 2\n")
			t.Setenv("APP_DIR", filepath.Join(dir, "app"))
			bin := filepath.Join(t.TempDir(), "govulncheck")
			const stub = `#!/bin/sh
set -eu
[ "$GO111MODULE,$GOPROXY,$GOPACKAGESDRIVER,$CGO_ENABLED,$GOFLAGS,$GOTOOLCHAIN" = "on,off,off,0,-mod=vendor,local" ]
[ -f app.go ]
[ -f go.mod ]
[ "$(pwd -P)" != "$(cd "$APP_DIR" && pwd -P)" ]
[ "$1,$2,$3" = "-json,-db,file:///fixture" ]
shift 3
if [ "$GOWORK" = off ]; then
	[ "$#,$1" = "1,./..." ]
	if [ -L linked.go ]; then
		[ -f linked.go ]
	else
		[ ! -e ../dep ]
	fi
	[ "$(go list "$@")" = example.org/app ]
	vendor=vendor
else
	[ -f "$GOWORK" ]
	[ "$#,$1,$2" = "2,./...,../tool/..." ]
	[ "$(go list "$@")" = "example.org/app
example.org/tool" ]
	vendor=../vendor
fi
grep -q 'Version = 1' "$vendor/example.org/dep/dep.go"
replacement=$(go list -f '{{.Module.Replace.Path}}' example.org/dep)
echo '{"config":{"protocol_version":"v1.0.0","scan_level":"symbol"}}'
printf '{"SBOM":{"roots":["example.org/app"],"modules":[{"path":"%s"}]}}\n' "$replacement"
`
			t.Setenv("GOVULNDB", "file:///fixture")
			if err := os.WriteFile(bin, []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			report, err := scanVulnerabilities(t.Context(), bin, r)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(report.Unversioned, []string{testModule}) {
				t.Errorf("unversioned modules: %v", report.Unversioned)
			}
		})
	}
}
