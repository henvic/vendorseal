//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWebCapabilitiesOnDemand(t *testing.T) {
	dir := t.TempDir()
	const pkg = "example.org/dep"
	const other = "example.org/dep/nested"
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire (\n"+pkg+" v1.2.3\n"+other+" v1.0.0\n)\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/README.md", "Example package\n")
	fixtureFile(t, dir, "vendor/"+pkg+"/dep.go", "//go:build ignore\n\npackage dep\n")
	fixtureFile(t, dir, "vendor/"+other+"/other.go", "package other\n")
	fixtureFile(t, dir, "vendor/"+other+"/z.go", "package other\n")
	fixtureFile(t, dir, "vendor/"+other+"/excluded/skip.go", "//go:build ignore\n\npackage excluded\n")
	manifest := "# " + pkg + " v1.2.3\n## explicit; go 1.20\n" + pkg + "\n# " + other + " v1.0.0\n## explicit; go 1.20\n" + other + "\n" + other + "/excluded\n"
	fixtureFile(t, dir, "vendor/modules.txt", manifest)
	fixtureGit(t, dir, "add", "go.mod", "vendor")
	base := fixtureGit(t, dir, "write-tree")
	fixtureFile(t, dir, "vendor/"+pkg+"/dep.go", "package dep\n")
	fixtureFile(t, dir, "vendor/"+other+"/other.go", "// changed\npackage other\n")
	fixtureFile(t, dir, "vendor/"+other+"/sub/sub.go", "package sub\n")
	fixtureFile(t, dir, "vendor/modules.txt", manifest+other+"/sub\n")
	review, err := loadReviewFiles(dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer review.Close()
	bin := t.TempDir()
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", bin)
	mux := http.NewServeMux()
	newWebAPI(t.Context(), review, "", "").routes(mux)
	var view webView
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	var index webIndex
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if view.CapabilityPackage != "" || index.Capabilities || index.Vulnerabilities {
		t.Fatal("advertised an analyzer with an empty PATH")
	}
	webRequest(t, mux, "/api/capabilities?id=0", nil, 404, nil)
	webRequest(t, mux, "/api/capabilities?module="+pkg, nil, 404, nil)
	webRequest(t, mux, "/api/vulnerabilities", nil, 404, nil)

	t.Setenv("PATH", bin+string(os.PathListSeparator)+origPath)
	// The base has FILES for nested, an excluded parent, and no subpackage.
	fake := filepath.Join(bin, "capslock")
	const script = `#!/bin/sh
set -eu
case " $* " in
    *" -granularity=package "*)
        case " $* " in *" -packages=example.org/dep/nested "*) ;; *) exit 2 ;; esac
        [ "$(cat vendor/example.org/dep/nested/other.go)" = "package other" ]
        echo base >> "$0.runs"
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
	mux = http.NewServeMux()
	newWebAPI(t.Context(), review, "", "").routes(mux)
	webRequest(t, mux, "/api/file?id=0", nil, 200, &view)
	if view.CapabilityPackage != "" || view.CapabilityReport != nil {
		t.Fatal("README advertised file capabilities")
	}
	webRequest(t, mux, "/api/file?id=1", nil, 200, &view)
	if view.CapabilityPackage != pkg || view.CapabilityReport != nil {
		t.Fatalf("unexpected file metadata before scan: %+v", view)
	}
	if _, err := os.Stat(fake + ".runs"); !os.IsNotExist(err) {
		t.Fatalf("expected no invocations on opening the file: %v", err)
	}
	webRequest(t, mux, "/api/capabilities?id=0", nil, 404, nil)
	webRequest(t, mux, "/api/capabilities?module=unknown", nil, 404, nil)
	webRequest(t, mux, "/api/capabilities?module="+other, nil, 500, nil)
	var moduleReport webModuleCapabilityReport
	webRequest(t, mux, "/api/capabilities?module="+other, nil, 200, &moduleReport)
	if len(moduleReport.Capabilities) != 4 || moduleReport.Capabilities[3].Name != "UNANALYZED" ||
		len(moduleReport.Skipped) != 1 || moduleReport.Skipped[0].Package != other+"/excluded" {
		t.Fatalf("module report: %+v", moduleReport)
	}
	files := moduleReport.Capabilities[0]
	if files.Name != "FILES" || len(files.Locations) != 2 || files.Locations[0].Path != other+"/other.go" || files.Locations[1].Path != other+"/sub/sub.go" {
		t.Fatalf("expected both changed and unchanged packages in module locations: %+v", files)
	}
	const readDocs = "https://pkg.go.dev/example.org/dep@v1.2.3#Read"
	if files.Locations[0].DocURL != readDocs {
		t.Errorf("module view documentation = %q, want %q", files.Locations[0].DocURL, readDocs)
	}
	gains := moduleReport.NewCapabilities
	if len(gains) != 3 || gains[0].Name != "FILES" || !slices.Equal(gains[0].Packages, []string{other + "/sub"}) ||
		len(gains[0].Locations) != 1 || gains[0].Locations[0].Path != other+"/sub/sub.go" {
		t.Fatalf("expected FILES to be new only for the added subpackage: %+v", gains)
	}
	if gains[1].Name != "NETWORK" || !slices.Equal(gains[1].Packages, []string{other}) ||
		len(gains[1].Locations) != 1 || gains[1].Locations[0].Path != other+"/z.go" {
		t.Fatalf("missing transitive gain on unchanged caller: %+v", gains[1])
	}
	if gains[2].Name != "RPC" || !slices.Equal(gains[2].Packages, []string{other}) || len(gains[2].Locations) != 0 {
		t.Fatalf("missing package gain without a source location: %+v", gains[2])
	}
	moduleReport = webModuleCapabilityReport{}
	webRequest(t, mux, "/api/capabilities?module="+pkg, nil, 200, &moduleReport)
	if len(moduleReport.Capabilities) != 1 || moduleReport.Capabilities[0].Name != "READ_FILE" || len(moduleReport.Skipped) != 0 || len(moduleReport.NewCapabilities) != 0 ||
		len(moduleReport.ComparisonSkipped) != 1 || moduleReport.ComparisonSkipped[0].Package != pkg {
		t.Fatalf("expected a working capability and a skipped baseline comparison in the parent module: %+v", moduleReport)
	}
	var report webCapabilityReport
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
	report = webCapabilityReport{}
	webRequest(t, mux, "/api/capabilities?id=3", nil, 200, &report) // other.go
	if len(report.Capabilities) != 1 || report.Capabilities[0].Name != "FILES" || report.Capabilities[0].Locations[0].DocURL != readDocs ||
		len(report.NewCapabilities) != 0 || report.ComparisonUnavailable != "" {
		t.Fatalf("unexpected report for second module: %+v", report)
	}
	webRequest(t, mux, "/api/file?id=3", nil, 200, &view)
	if view.CapabilityReport == nil || len(view.CapabilityReport.Capabilities) != 1 || view.CapabilityReport.Capabilities[0].Locations[0].Path != other+"/other.go" {
		t.Fatalf("wrong file capabilities in file response: %+v", view)
	}
	view = webView{}
	webRequest(t, mux, "/api/file?id=5", nil, 200, &view) // unchanged z.go, served from the cached scan
	if view.CapabilityReport == nil || len(view.CapabilityReport.NewCapabilities) != 1 || view.CapabilityReport.NewCapabilities[0].Name != "NETWORK" {
		t.Fatalf("unchanged caller missing its new capability: %+v", view.CapabilityReport)
	}
	webRequest(t, mux, "/api/capabilities?id=6", nil, 404, nil) // vendor/modules.txt
	webRequest(t, mux, "/api/capabilities?id=-1", nil, 404, nil)
	if data, err := os.ReadFile(fake + ".runs"); err != nil || string(data) != "failed\nwork\nbase\n" {
		t.Fatalf("Capslock invocations: %q, %v", data, err)
	}
	// A catalog filter limits the files the UI can show. It still scans both modules.
	mux = http.NewServeMux()
	newWebAPI(t.Context(), review, "", pkg).routes(mux)
	webRequest(t, mux, "/api/capabilities?module="+pkg, nil, 200, nil)
	webRequest(t, mux, "/api/capabilities?module="+other, nil, 404, nil)

	// A baseline failure leaves the working call sites usable without asserting gains.
	fixtureFile(t, bin, "capslock.failbase", "")
	mux = http.NewServeMux()
	newWebAPI(t.Context(), review, "", "").routes(mux)
	report = webCapabilityReport{}
	webRequest(t, mux, "/api/capabilities?id=5", nil, 200, &report)
	if len(report.Capabilities) != 1 || report.Capabilities[0].Name != "NETWORK" ||
		len(report.NewCapabilities) != 0 || !strings.Contains(report.ComparisonUnavailable, "base scanner failed") {
		t.Fatalf("working report after baseline failure: %+v", report)
	}
}

func TestWebVulnerabilitiesOnDemand(t *testing.T) {
	dir := t.TempDir()
	const dep = "example.org/dep"
	const other = "example.org/other"
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.mod", "module example.org/parent\ngo 1.24\nrequire (\n"+dep+" v1.2.3\n"+other+" v1.0.0\n)\n")
	fixtureFile(t, dir, "main.go", "package main\nimport (_ \""+dep+"\"; _ \""+other+"\")\nfunc main(){}\n")
	fixtureFile(t, dir, "vendor/"+dep+"/dep.go", "package dep\n")
	fixtureFile(t, dir, "vendor/"+other+"/other.go", "package other\n")
	fixtureFile(t, dir, "vendor/modules.txt", "# "+dep+" v1.2.3\n## explicit; go 1.20\n"+dep+"\n# "+other+" v1.0.0\n## explicit; go 1.20\n"+other+"\n")
	review, err := loadReviewFiles(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer review.Close()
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
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOVULNDB", "")
	mux := http.NewServeMux()
	newWebAPI(t.Context(), review, "", "").routes(mux)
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
	if _, err := os.Stat(fake + ".runs"); !os.IsNotExist(err) {
		t.Fatalf("govulncheck ran when browsing files: %v", err)
	}

	// Two tabs ask for the same project report. Opening another file or
	// requesting the report again must reuse the result.
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/vulnerabilities", nil))
			responses <- w
		}()
	}
	for range 2 {
		if w := <-responses; w.Code != http.StatusOK {
			t.Fatalf("project scan returned %d: %s", w.Code, w.Body.String())
		}
	}
	var report webVulnReport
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
	newWebAPI(t.Context(), review, "", "example.org/missing").routes(mux)
	webRequest(t, mux, "/api/review", nil, 200, &index)
	if !index.Vulnerabilities || len(index.Files) != 0 {
		t.Fatal("expected a project scan even with an empty file catalog")
	}
	webRequest(t, mux, "/api/vulnerabilities", nil, 200, nil)
}

func TestWebSignals(t *testing.T) {
	if flag.Arg(0) == "web" {
		if err := run(flag.Args(), false, os.Stdout, os.Stderr); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-q")
	fixtureFile(t, dir, "go.mod", "module example.org/app\n")
	fixtureFile(t, dir, "vendor/dep.go", "package dep\n")

	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWebSignals$", "--", "web", "-no-open", dir)
			cmd.Stderr = os.Stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cancel()
					cmd.Wait()
				}
			}()
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.ParseRequestURI(strings.TrimPrefix(strings.TrimSpace(line), "Open "))
			if err != nil {
				t.Fatal(err)
			}
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "tcp", u.Host)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Wait until the handler is reading the request body before signaling the process.
			_, err = fmt.Fprintf(conn, "POST %sapi/notes HTTP/1.1\r\nHost: %s\r\nOrigin: http://%s\r\nContent-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", u.Path, u.Host, u.Host)
			if err != nil {
				t.Fatal(err)
			}
			responses := bufio.NewReader(conn)
			readStatus := func(want int) {
				t.Helper()
				resp, err := http.ReadResponse(responses, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != want {
					t.Fatalf("got %s, want status %d", resp.Status, want)
				}
			}
			readStatus(http.StatusContinue)
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			for {
				probe, err := dialer.DialContext(ctx, "tcp", u.Host)
				if errors.Is(err, syscall.ECONNREFUSED) {
					break
				}
				if err == nil {
					probe.Close()
				} else if !errors.Is(err, syscall.ECONNRESET) {
					t.Fatal(err)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, err := fmt.Fprint(conn, "{}"); err != nil {
				t.Fatal(err)
			}
			readStatus(http.StatusBadRequest)
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
