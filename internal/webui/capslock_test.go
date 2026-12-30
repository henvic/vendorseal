package webui

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/henvic/vendorseal/internal/analysis"
	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestCapslockMixedManifestEntries(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	const pkg = "example.org/dep"
	const source = pkg + "/dep.go"
	const ambiguous = pkg + "/schema.go"
	bin := t.TempDir()
	env := testReviewEnv()
	env.Path = bin + string(os.PathListSeparator) + env.Path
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
			t.Parallel()
			dir := t.TempDir()
			testrepo.Git(t, dir, "init", "-q")
			mod := "module example.org/app\ngo 1.24\n"
			manifest := "# " + pkg + " v1.0.0\n## explicit; go 1.24\n" + pkg + "\n" + pkg + "/codec.go\n" + source + "\n"
			wantSkipped := []analysis.SkippedPackage{{Package: source, Reason: "No package directory at this path in the reviewed vendor tree."}}
			if name == "module" {
				mod += "require " + pkg + " v1.0.0\n"
				// This import path is a package inside vendor, but denotes
				// a source file when interpreted relative to Go's directory.
				testrepo.Write(t, dir, ambiguous, "package schema\n")
				testrepo.Write(t, dir, "vendor/"+ambiguous+"/types.go", "package schema\n")
				manifest += ambiguous + "\n"
				wantSkipped = append(wantSkipped, analysis.SkippedPackage{Package: ambiguous, Reason: "This import path names a source file in the Go working directory."})
			}
			testrepo.Write(t, dir, "go.mod", mod)
			testrepo.Write(t, dir, "vendor/modules.txt", manifest)
			testrepo.Write(t, dir, "vendor/"+source, "package dep\n")
			testrepo.Write(t, dir, "vendor/"+pkg+"/codec.go/codec.go", "package codec\n")
			r, err := review.Open(t.Context(), dir, review.Options{IncludeUnchanged: true, Env: env})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			api := openWebAPI(t.Context(), r, apiConfig{
				project:         r.ProjectName(t.Context()),
				skipGovulncheck: true,
				target:          review.HostTarget(),
				configDir:       t.TempDir(),
			})
			mux := http.NewServeMux()
			api.routes(mux)
			var report analysis.ModuleCapabilityReport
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
