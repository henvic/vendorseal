package webui

import (
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestBrowseUnchangedSnapshot(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	base := testrepo.Tree(t, dir)
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.Changes) != 0 || len(r.Inventory) != 2 {
		t.Fatalf("got %d changes, %d total files", len(r.Changes), len(r.Inventory))
	}
	index := newWebAPI(t.Context(), r, base, "").index
	if index.Workspace || index.Vendored {
		t.Error("generated module snapshot should not require workspace or vendor commands")
	}
	if index.BaseSource != "From go.mod" || index.WorkingSource != "From go.mod" {
		t.Errorf("dependency sources = %q → %q", index.BaseSource, index.WorkingSource)
	}
	files := index.Files
	if len(files) != 2 || files[0].GeneratedManifest || files[1].Path != "modules.txt" || !files[1].GeneratedManifest {
		t.Fatalf("generated file catalog: %+v", files)
	}
	c := r.Inventory[0]
	if c.Module != testrepo.Module || c.Path != "vendor/"+testrepo.Module+"/dep.go" || c.Status != "=" {
		t.Fatalf("unexpected dependency: %+v", c)
	}
	testrepo.Write(t, dir, "dep/dep.go", "package dep\nconst Version = 2\n")
	view, err := r.CachedFile(t.Context(), c)
	if err != nil || view.Source != "package dep\nconst Version = 1\n" || view.SourceID == "" || view.Patch != "" {
		t.Fatalf("opening generated source: %+v, %v", view, err)
	}
}

func TestWorkspaceSourceAfterModuleBase(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	base := testrepo.Tree(t, dir)
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse .\n")
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	index := newWebAPI(t.Context(), r, base, "").index
	if !index.Workspace || index.Vendored {
		t.Error("generated workspace snapshot should not require vendoring")
	}
	if index.BaseSource != "From go.mod" || index.WorkingSource != "From go.work" {
		t.Errorf("dependency sources = %q → %q", index.BaseSource, index.WorkingSource)
	}
}

func TestVendoredWorkspaceSource(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.work", "go 1.23\nuse ./app\n")
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\n\ngo 1.23\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "## workspace\n")
	base := testrepo.Tree(t, dir)
	r, err := openFixture(t, dir, base, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	index := newWebAPI(t.Context(), r, base, "").index
	if !index.Workspace || !index.Vendored {
		t.Error("vendored workspace should require go work vendor")
	}
}
