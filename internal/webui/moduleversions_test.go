package webui

import (
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestModuleVersions(t *testing.T) {
	dir := testrepo.New(t)
	proxy := t.TempDir()
	path := filepath.ToSlash(proxy)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	t.Setenv("GOPROXY", (&url.URL{Scheme: "file", Path: path}).String())
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GONOPROXY", "none")
	t.Setenv("GOMODCACHE", t.TempDir())
	const dep = "example.org/codec"
	const helper = "example.org/helper"
	testrepo.Write(t, dir, "go.mod", "module example.org/service\n\ngo 1.23\n\nrequire "+dep+" v1.0.0\nrequire "+helper+" v1.0.0\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# "+dep+" v1.0.0\n"+dep+"\n# "+helper+" v1.0.0\n"+helper+"\n")
	testrepo.Write(t, dir, "vendor/"+dep+"/lib.go", "package codec\n")
	testrepo.Write(t, dir, "vendor/"+helper+"/lib.go", "package helper\n")
	base := testrepo.Tree(t, dir)
	r, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	api := newWebAPI(t.Context(), r, base, "")
	if api.index.Workspace || !api.index.Vendored {
		t.Error("vendored module should require go mod vendor")
	}
	mux := http.NewServeMux()
	api.routes(mux)

	// The proxy only serves release metadata. No source archives are available.
	for _, path := range []string{dep, helper} {
		prefix := path + "/@v/"
		latest := "v1.0.0"
		if path == dep {
			latest = "v1.2.0"
		}
		testrepo.Write(t, proxy, prefix+"list", latest+"\n")
		testrepo.Write(t, proxy, prefix+latest+".info", fmt.Sprintf(`{"Version":%q,"Time":"2025-01-01T00:00:00Z"}`, latest))
		testrepo.Write(t, proxy, prefix+latest+".mod", "module "+path+"\n\ngo 1.23\n")
	}
	var report review.VersionReport
	webRequest(t, mux, "/api/module-versions", struct{}{}, 200, &report)
	if report.Checked != 2 || len(report.Newer) != 1 || report.Newer[0] != (review.VersionUpdate{Path: dep, Before: "v1.0.0", After: "v1.2.0"}) {
		t.Fatalf("versions: %+v", report)
	}
	var one review.VersionReport
	webRequest(t, mux, "/api/module-versions?module="+dep, struct{}{}, 200, &one)
	if one.Checked != 1 || len(one.Newer) != 1 || one.Newer[0] != report.Newer[0] {
		t.Fatalf("single module lookup: %+v", one)
	}
	var current review.VersionReport
	webRequest(t, mux, "/api/module-versions?module="+helper, struct{}{}, 200, &current)
	if current.Checked != 1 || len(current.Newer) != 0 {
		t.Fatalf("current module: %+v", current)
	}
	webRequest(t, mux, "/api/module-versions?module=unknown", struct{}{}, 404, nil)
	webRequest(t, mux, "/api/module-versions?module=", struct{}{}, 404, nil)
	// A partial failure must not hide a successful result or suggest
	// that a replaced, removed or unreachable module is up to date.
	reviewFiles := []review.Change{
		{Module: dep, NewVersion: "v1.0.0"},
		{Module: dep, NewVersion: "v1.0.0"},
		{Module: "example.org/removed", OldVersion: "v1.0.0"},
		{Module: "example.org/local", NewVersion: "v1.0.0 => ./local"},
		{Module: "example.org/missing", NewVersion: "v1.0.0"},
	}
	mixed, err := r.NewerVersions(t.Context(), reviewFiles)
	if err != nil || mixed.Checked != 1 || len(mixed.Newer) != 1 || len(mixed.Unchecked) != 1 || mixed.Unchecked[0] != "example.org/missing" || len(mixed.Replaced) != 1 {
		t.Fatalf("mixed results: %+v, %v", mixed, err)
	}
	t.Setenv("GOPROXY", "off")
	var offline review.VersionReport
	webRequest(t, mux, "/api/module-versions", struct{}{}, 200, &offline)
	if offline.Checked != 0 || len(offline.Unchecked) != 2 || len(offline.Newer) != 0 {
		t.Fatalf("offline: %+v", offline)
	}
}
