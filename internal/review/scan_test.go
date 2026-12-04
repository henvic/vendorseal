package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestStageWorkingConfinesVendorLinks(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "vendor/example.org/dep/f.go", "package dep\n")
	if err := os.Symlink(dir, filepath.Join(dir, "vendor/example.org/dep/external")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	r, err := loadReviewFiles(t.Context(), dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.StageWorking(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "cannot analyze vendored link") {
		t.Fatalf("external link: got %v", err)
	}
}

func TestStageNestedModuleLinks(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "")
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "dep", "resources")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	r, err := Open(t.Context(), dir, Options{Base: testrepo.Tree(t, dir), IncludeUnchanged: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, stage := range []func(context.Context, string) (*ScanProject, error){r.StageWorking, r.StageBase} {
		if _, err := stage(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "check staged link") {
			t.Errorf("nested module link outside stage: %v", err)
		}
	}
}

func TestStageLinkToReviewedVendor(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "")
	if err := os.Symlink("vendor/modules.txt", filepath.Join(dir, "dependencies")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	r, err := Open(t.Context(), dir, Options{Base: testrepo.Tree(t, dir), IncludeUnchanged: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, stage := range []func(context.Context, string) (*ScanProject, error){r.StageWorking, r.StageBase} {
		p, err := stage(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.UseModules(t.Context()); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(p.Project, "dependencies")); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("link to installed vendor: %v, %v", info, err)
		}
	}
}

func TestScanInventory(t *testing.T) {
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	if err := os.Mkdir(filepath.Join(dir, "vendor"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, all := range []bool{false, true} {
		r, err := Open(t.Context(), dir, Options{IncludeUnchanged: all})
		if err != nil {
			t.Fatal(err)
		}
		for _, stage := range []func(context.Context, string) (*ScanProject, error){r.StageWorking, r.StageBase} {
			_, err := stage(t.Context(), t.TempDir())
			if (err == nil) != all {
				t.Errorf("staging empty vendor tree with IncludeUnchanged=%t: %v", all, err)
			}
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScanDigestLinks(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	testrepo.Write(t, dir, "repo/go.mod", "module example.org/app\n")
	testrepo.Write(t, src, "first", "one")
	testrepo.Write(t, src, "second", "two")
	p := ScanProject{Project: filepath.Join(dir, "repo"), dir: src, root: dir}
	link := filepath.Join(src, "link")
	if err := os.Symlink("first", link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	first, err := p.SourceDigest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("second", link); err != nil {
		t.Fatal(err)
	}
	if second, err := p.SourceDigest(t.Context()); err != nil || second == first {
		t.Fatalf("changed link: %x, %v", second, err)
	}
	if err := os.Symlink(dir, filepath.Join(src, "external")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SourceDigest(t.Context()); err == nil {
		t.Fatal("produced a cache key for an external link")
	}
}

func TestStageBaseScanProject(t *testing.T) {
	const dep = "vendor/" + testrepo.Module + "/dep.go"
	const original = "package dep\nconst Version = 1\n"
	for _, name := range []string{"tracked vendor in subdirectory", "generated workspace"} {
		t.Run(name, func(t *testing.T) {
			repo := testrepo.New(t)
			project := filepath.Join(repo, "app")
			testrepo.Write(t, project, "go.mod", testrepo.GoMod("v1.0.0", "../dep"))
			testrepo.Write(t, project, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
			if name == "generated workspace" {
				project = repo
				testrepo.Write(t, project, "go.work", "go 1.23\nuse ./app\n")
			} else {
				testrepo.Write(t, project, ".gitattributes", "vendor/** text eol=crlf\n")
				testrepo.Write(t, project, dep, original)
				testrepo.Write(t, project, "vendor/modules.txt", "# "+testrepo.Module+" v1.0.0 => ../dep\n## explicit; go 1.23\n"+testrepo.Module+"\n# "+testrepo.Module+" => ../dep\n")
			}
			const ref = "refs/tags/baseline"
			testrepo.Git(t, repo, "update-ref", ref, testrepo.Tree(t, repo))
			testrepo.Write(t, project, dep, "package changed\n")
			testrepo.Write(t, project, "vendor/modules.txt", "# "+testrepo.Module+" v2.0.0\n")
			testrepo.Write(t, repo, "app/go.mod", "module example.org/working\ngo 1.23\n")
			if name == "generated workspace" {
				testrepo.Write(t, project, "go.work", "go 1.23\nuse ./other\n")
			}
			r, err := loadReviewFiles(t.Context(), project, ref, true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// A later ref update must not change a scan requested from the open review.
			testrepo.Git(t, repo, "update-ref", ref, testrepo.Tree(t, repo))
			p, err := r.StageBase(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(p.Manifest), "# "+testrepo.Module+" v1.0.0") || p.Lines[testrepo.Module+"/dep.go"] != 2 {
				t.Fatalf("base inventory: %s, lines %v", p.Manifest, p.Lines)
			}
			if err := p.UseModules(t.Context()); err != nil {
				t.Fatal(err)
			}
			out, err := tool.Output(p.GoCommand(t.Context(), "list", "-f", "{{.Dir}}", testrepo.Module))
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(out)), "dep.go"))
			if err != nil || string(data) != original {
				t.Fatalf("analyzed base source %q, error %v", data, err)
			}
		})
	}
}

func TestStageNotebook(t *testing.T) {
	const note = NotesDir + "/note.json"
	const dep = "vendor/example.org/dep/"
	for _, tc := range []struct {
		name  string
		files map[string]string
		keep  bool
	}{
		{"review metadata", nil, false},
		{"long generated line", map[string]string{
			"generated.go": "package app\nconst data = \"" + strings.Repeat("X", 128<<10) + "\"",
		}, false},
		{"embed after long generated line", map[string]string{
			"generated.go": "package app\nimport _ \"embed\"\nconst data = \"" + strings.Repeat("X", 128<<10) + "\"\n//go:embed .vendorseal/notes/*.json\nvar body string",
		}, true},
		{"local headers", map[string]string{dep + "f.s": "#include \"local.h\"\n", dep + "local.h": "#include \"textflag.h\"\n"}, false},
		{"cgo sources", map[string]string{
			dep + "cgo.h":  "#include <stdint.h>\n",
			dep + "cpp.S":  "#include <stdint.h>\n",
			dep + "cpp.sx": "#include <stdint.h>\n",
		}, false},
		{"unused package header", map[string]string{
			dep + "f.s":     "#include \"local.h\"\n",
			dep + "local.h": "#ifndef LOCAL\n#define LOCAL\n#define include 0\n#include \"local.h\"\n#endif\n",
			dep + "cgo.h":   "#include <stdint.h>\n",
		}, false},
		{"generated header alias", map[string]string{dep + "f.s": "#include \"defs_GOOS_GOARCH.h\"\n"}, true},
		{"include outside package", map[string]string{dep + "f.s": "#include \"../../../.vendorseal/notes/note.json\"\n"}, true},
		{"transitive include", map[string]string{dep + "f.s": "#include \"local.h\"\n", dep + "local.h": "#include \"../../../.vendorseal/notes/note.json\"\n"}, true},
		{"embedded notes", map[string]string{"app.go": "package app\nimport _ \"embed\"\n//go:embed \".vendorseal/notes/*.json\"\nvar body string\n"}, true},
		{"unrelated embeds", map[string]string{
			"app.go":    "package app\nimport \"embed\"\n//go:embed *.md \"web/*\"\nvar body embed.FS\n",
			"README.md": "app", "web/index.html": "app",
		}, false},
		{"other project inputs", map[string]string{NotesDir + "/source.go": "package source\n"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testrepo.New(t)
			project := filepath.Join(repo, "app")
			testrepo.Write(t, repo, ".gitignore", "bin/\n")
			testrepo.Write(t, project, "go.mod", "module example.org/app\n")
			testrepo.Write(t, project, dep+"dep.go", "package dep\n")
			testrepo.Write(t, project, note, "{}")
			for name, data := range tc.files {
				testrepo.Write(t, project, name, data)
			}
			tree := testrepo.Tree(t, repo)
			r, err := Open(t.Context(), project, Options{Base: tree, IncludeUnchanged: true})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			digest := func(p *ScanProject, err error) [32]byte {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(p.Project, note)); (err == nil) != tc.keep || err != nil && !os.IsNotExist(err) {
					t.Errorf("staged note: %v (want present %v)", err, tc.keep)
				}
				if !tc.keep {
					if _, err := os.Stat(filepath.Join(p.Project, ".vendorseal")); !os.IsNotExist(err) {
						t.Errorf("staged empty metadata directory: %v", err)
					}
				}
				got, err := p.SourceDigest(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			base := digest(r.StageBase(t.Context(), t.TempDir()))
			if work := digest(r.StageWorking(t.Context(), t.TempDir())); work != base {
				t.Fatal("identical nested module has different baseline and working digest")
			}
			testrepo.Write(t, project, note, "{\"resolved\":true}")
			if work := digest(r.StageWorking(t.Context(), t.TempDir())); (work != base) != tc.keep {
				t.Fatalf("digest changed after editing a note: %v (want %v)", work != base, tc.keep)
			}
		})
	}
}

func TestBaseNotebookLink(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	testrepo.Write(t, outside, "notes/note.json", "{}")
	if err := os.Symlink(outside, filepath.Join(repo, ".vendorseal")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := pruneBaseNotebook(t.Context(), root, ".", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "notes/note.json")); err != nil {
		t.Fatal(err)
	}
}

func TestNestedBaseCheckout(t *testing.T) {
	dir := testrepo.New(t)
	emptyBase := testrepo.Tree(t, dir)
	testrepo.Git(t, dir, "config", "core.autocrlf", "false")
	testrepo.Write(t, dir, ".gitattributes", "app/source.txt text eol=crlf\n")
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "app/source.txt", "before\n")
	testrepo.Write(t, dir, "app/vendor/example.org/dep/dep.go", "package dep\n")
	r, err := Open(t.Context(), filepath.Join(dir, "app"), Options{Base: emptyBase, IncludeUnchanged: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StageBase(t.Context(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	r.Close()
	for _, workspace := range []bool{false, true} {
		if workspace {
			testrepo.Write(t, dir, "app/go.work", "go 1.24\nuse ../dep\n")
		}
		tree := testrepo.Tree(t, dir)
		r, err := Open(t.Context(), filepath.Join(dir, "app"), Options{Base: tree, IncludeUnchanged: true})
		if err != nil {
			t.Fatal(err)
		}
		p, err := r.StageBase(t.Context(), t.TempDir())
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(p.Project, "source.txt")); err != nil || string(got) != "before\r\n" {
			t.Fatalf("nested checkout ignored parent attributes: %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(p.Project, "..", "dep", "dep.go")); (err == nil) != workspace || err != nil && !os.IsNotExist(err) {
			t.Fatalf("sibling source present with workspace=%v: %v", workspace, err)
		}
	}
}

func TestNestedBaseLinkedSource(t *testing.T) {
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "app/go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "app/vendor/modules.txt", "")
	if err := os.Symlink("../dep", filepath.Join(dir, "app", "linked")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	r, err := Open(t.Context(), filepath.Join(dir, "app"), Options{Base: testrepo.Tree(t, dir), IncludeUnchanged: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, stage := range []func(context.Context, string) (*ScanProject, error){r.StageBase, r.StageWorking} {
		p, err := stage(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(p.Project, "linked", "dep.go")); err != nil {
			t.Fatal(err)
		}
	}
}
