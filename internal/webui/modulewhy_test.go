package webui

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestModuleWhy(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	const old = "example.org/legacy"
	const lib = "example.org/lib"
	const unused = "example.org/unused"
	write := func(name, content string) { testrepo.Write(t, dir, name, content) }
	write("go.mod", "module example.org/app\n\ngo 1.25\nrequire (\n "+old+" v1.0.0 // indirect\n)\n")
	write("app.go", "package app\n")
	write("app_test.go", "package app_test\nimport _ \""+old+"\"\n")
	write("vendor/modules.txt", "# "+old+" v1.0.0\n## explicit; go 1.25\n"+old+"\n")
	write("vendor/"+old+"/pkg.go", "package legacy\n")
	base := testrepo.Tree(t, dir)
	if err := os.Remove(filepath.Join(dir, "vendor", old, "pkg.go")); err != nil {
		t.Fatal(err)
	}
	write("go.work", "go 1.25\nuse (\n .\n ./service\n)\n")
	write("go.mod", "module example.org/app\ngo 1.25\nrequire "+lib+" v1.0.0 // indirect\n")
	write("app_test.go", "package app_test\n")
	write("service/go.mod", "module example.org/service\ngo 1.25\n\nrequire \""+lib+"\" v1.0.0\n")
	write("service/source.go", "package service\nimport _ \""+lib+"/sub\"\n")
	write("vendor/modules.txt", "## workspace\n# "+lib+" v1.0.0\n## explicit; go 1.25\n"+lib+"/sub\n# "+unused+" v1.0.0\n"+unused+"\n")
	write("vendor/"+lib+"/sub/pkg.go", "package sub\n")
	write("vendor/"+unused+"/pkg.go", "package unused\n")

	r, err := review.Open(t.Context(), dir, review.Options{Base: base, IncludeUnchanged: true, Env: testReviewEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := newWebAPI(t.Context(), r, base, "")
	mux := http.NewServeMux()
	a.routes(mux)
	for _, tc := range []struct {
		name, kind, file string
		line             int
		chain            []string
	}{
		{lib, "Direct", "service/go.mod", 4, []string{"example.org/service", lib + "/sub"}},
		{unused, "Unlisted", "", 0, nil},
		{old, "Indirect", "go.mod", 5, []string{"example.org/app", "example.org/app [test]", old}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := a.index.ModuleDependencies[tc.name]
			if dep.Kind != tc.kind || dep.File != tc.file || dep.Line != tc.line {
				t.Fatalf("requirement = %+v, want %s %s:%d", dep, tc.kind, tc.file, tc.line)
			}
			var why moduleWhy
			webRequest(t, mux, "/api/module-why?module="+url.QueryEscape(tc.name), struct{}{}, 200, &why)
			if !slices.Equal(why.Packages, tc.chain) || why.Platform == "" || why.Tool {
				t.Errorf("path = %+v, want %v", why, tc.chain)
			}
		})
	}
	webRequest(t, mux, "/api/module-why?module=example.org/unknown", struct{}{}, 404, nil)
}
