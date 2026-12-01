package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageBaseScanProject(t *testing.T) {
	const dep = "vendor/" + testModule + "/dep.go"
	const original = "package dep\nconst Version = 1\n"
	for _, name := range []string{"tracked vendor in subdirectory", "generated workspace"} {
		t.Run(name, func(t *testing.T) {
			repo := snapshotRepo(t)
			project := filepath.Join(repo, "app")
			fixtureFile(t, project, "go.mod", appModule("v1.0.0", "../dep"))
			fixtureFile(t, project, "app.go", "package app\nimport _ \""+testModule+"\"\n")
			if name == "generated workspace" {
				project = repo
				fixtureFile(t, project, "go.work", "go 1.23\nuse ./app\n")
			} else {
				fixtureFile(t, project, ".gitattributes", "vendor/** text eol=crlf\n")
				fixtureFile(t, project, dep, original)
				fixtureFile(t, project, "vendor/modules.txt", "# "+testModule+" v1.0.0 => ../dep\n## explicit; go 1.23\n"+testModule+"\n# "+testModule+" => ../dep\n")
			}
			const ref = "refs/tags/baseline"
			fixtureGit(t, repo, "update-ref", ref, snapshotBase(t, repo))
			fixtureFile(t, project, dep, "package changed\n")
			fixtureFile(t, project, "vendor/modules.txt", "# "+testModule+" v2.0.0\n")
			fixtureFile(t, repo, "app/go.mod", "module example.org/working\ngo 1.23\n")
			if name == "generated workspace" {
				fixtureFile(t, project, "go.work", "go 1.23\nuse ./other\n")
			}
			r, err := loadReviewFiles(project, ref, true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// A later ref update must not change a scan requested from the open review.
			fixtureGit(t, repo, "update-ref", ref, snapshotBase(t, repo))
			p, err := stageBaseScanProject(t.Context(), r, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(p.manifest), "# "+testModule+" v1.0.0") || p.lines[testModule+"/dep.go"] != 2 {
				t.Fatalf("base inventory: %s, lines %v", p.manifest, p.lines)
			}
			if err := p.useModules(t.Context()); err != nil {
				t.Fatal(err)
			}
			out, err := commandOutput(p.command(t.Context(), "go", "list", "-f", "{{.Dir}}", testModule))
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
