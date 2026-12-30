package analysis

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestGovulncheckFindings(t *testing.T) {
	t.Parallel()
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
	const more = `{"finding":{"osv":"GO-2026-1234","trace":[{"module":"example.org/dep","version":"v1.2.0"}]}}
{"osv":{"id":"GO-2026-1234","summary":"Example advisory"}}
{"osv":{"id":"GO-2026-0000","summary":"Database record without a finding"}}
{"finding":{"osv":"GO-2026-2345","trace":[{"module":"stdlib","version":"v1.20.1","package":"net"}]}}
{"finding":{"osv":"GO-2026-3456","trace":[{"module":"a","version":"v1.0.0"}]}}`
	lines := map[string]int{"example.org/dep/dep.go": 3, "example.org/entry/sub/lib.go": 12, "example.org/local/local.go": 5}
	absolute := filepath.ToSlash(filepath.Join(filepath.Dir(project), "local"))
	locals := map[string]string{"../local": "example.org/local", absolute: "example.org/local"}
	foreignFile := strings.NewReplacer("../entry/sub/lib.go", "../entry/other/lib.go", `"line":6`, `"line":7`, "v1.4.0", "v1.5.0").Replace(called)
	absoluteCall := strings.NewReplacer(`"module":"../local"`, `"module":"`+absolute+`"`, `"line":4`, `"line":5`).Replace(called)
	got, err := readVulnerabilities([]byte(config+more+called+absoluteCall+foreignFile+sbom), project, lines, locals, "")
	if err != nil {
		t.Fatal(err)
	}
	want := VulnReport{Platform: runtime.GOOS + "/" + runtime.GOARCH, Unversioned: []string{"example.org/local"}, Findings: []Vulnerability{
		{ID: "GO-2026-1234", Summary: "Example advisory", Level: "called", Module: "example.org/dep", Version: "v1.2.0", FixedVersion: "v1.4.0", Locations: []VulnLocation{
			{Location{"example.org/app/cmd/main.go", 7, "main"}, true},
			{Location{"example.org/dep/dep.go", 2, "X"}, false},
			{Location{"example.org/entry/sub/lib.go", 6, "Y"}, false},
			{Location{"example.org/local/local.go", 4, "Read"}, false},
			{Location{"example.org/local/local.go", 5, "Read"}, false},
			{Location{"example.org/worker/worker.go", 3, "Run"}, true},
		}},
		{ID: "GO-2026-2345", Level: "imported", Module: "stdlib", Version: "v1.20.1", Locations: []VulnLocation{}},
		{ID: "GO-2026-3456", Level: "required", Module: "a", Version: "v1.0.0", Locations: []VulnLocation{}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	clean, err := readVulnerabilities([]byte(config+sbom), project, lines, locals, "")
	if err != nil || len(clean.Findings) != 0 || len(clean.Unversioned) != 1 {
		t.Fatalf("empty report: %+v, %v", clean, err)
	}
	for _, s := range []string{"", config + sbom[:len(sbom)-9], config + `{"SBOM":{"roots":[]}}`, strings.Replace(config, "symbol", "module", 1) + sbom, config + sbom + `{"finding":{"osv":"GO-2026-1234","trace":[]}}`} {
		if _, err := readVulnerabilities([]byte(s), project, lines, locals, ""); err == nil {
			t.Errorf("accepted incomplete report %q", s)
		}
	}
}

func TestGovulncheckDiagnostic(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("x", 2046)
	for _, tc := range []struct{ tail, want string }{
		{"é", "é"}, {"éz", "é…"}, {"界z", "…"}, {"\xffz", "…"},
	} {
		if got := vulnScanError(prefix + tc.tail).Error(); got != "govulncheck: "+prefix+tc.want {
			t.Errorf("truncating tail %q yielded %q", tc.tail, strings.TrimPrefix(got, "govulncheck: "+prefix))
		}
	}
}

func TestVendoredLocalModules(t *testing.T) {
	t.Parallel()
	const manifest = `## workspace
# example.org/dep v1.0.0 => ./old
## explicit
# example.org/dep v1.2.0 => ./dep
## explicit
example.org/dep/sub
# example.org/remote v1.0.0 => example.org/fork v1.1.0
example.org/remote
# example.org/unused v1.0.0 => ./dep
# example.org/other v1.0.0 => ./other
`
	want := map[string]string{"./dep": "example.org/dep"}
	if got := vendoredLocalModules([]byte(manifest)); !maps.Equal(got, want) {
		t.Errorf("local replacement paths = %v, want %v", got, want)
	}
}

func TestGovulncheckProject(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	for _, name := range []string{"module", "module with linked source", "workspace"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := testrepo.New(t)
			project := filepath.Join(dir, "app")
			testrepo.Write(t, project, "go.mod", testrepo.GoMod("v1.0.0", "../dep"))
			testrepo.Write(t, project, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
			if name == "module with linked source" {
				testrepo.Write(t, dir, "shared/source.go", "package app\n")
				if err := os.Symlink("../shared/source.go", filepath.Join(project, "linked.go")); err != nil {
					t.Fatal(err)
				}
			}
			if name == "workspace" {
				project = dir
				testrepo.Write(t, dir, "go.work", "go 1.23\nuse (\n ./app\n ./tool\n)\n")
				testrepo.Write(t, dir, "tool/go.mod", "module example.org/tool\n\ngo 1.23\n")
				testrepo.Write(t, dir, "tool/tool.go", "package tool\n")
			} else {
				// A checked-in vendor tree can differ from its replacement source.
				testrepo.Write(t, project, "vendor/"+testrepo.Module+"/dep.go", "package dep\nconst Version = 1\n")
				testrepo.Write(t, project, "vendor/modules.txt", "# "+testrepo.Module+" v1.0.0 => ../dep\n## explicit; go 1.23\n"+testrepo.Module+"\n# "+testrepo.Module+" => ../dep\n")
			}
			r, err := openFixture(t, project, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			testrepo.Write(t, dir, "dep/dep.go", "package dep\nconst Version = 2\n")
			bin := filepath.Join(t.TempDir(), "govulncheck")
			if err := os.WriteFile(bin+".appdir", []byte(filepath.Join(dir, "app")+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			const stub = `#!/bin/sh
set -eu
IFS= read -r APP_DIR < "$0.appdir"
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
			if err := os.WriteFile(bin, []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			report, err := ScanVulnerabilities(t.Context(), r, VulnOptions{
				Binary: bin,
				DB:     "file:///fixture",
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(report.Unversioned, []string{testrepo.Module}) {
				t.Errorf("unversioned modules: %v", report.Unversioned)
			}
		})
	}
}
