package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// ImportPath is a shortest chain of packages from a project package or declared tool.
type ImportPath struct {
	Packages []string
	Tool     bool
}

// importPackage is a node in the package import graph built from go list output.
type importPackage struct {
	module     string
	imports    []string
	main, tool bool
}

// ImportPaths resolves imports using the staged vendor directory. Unlike go mod
// why, go list honors -mod=vendor, including in an offline workspace.
func (p *ScanProject) ImportPaths(ctx context.Context) (map[string]ImportPath, error) {
	if err := p.UseModules(ctx); err != nil {
		return nil, err
	}
	cmd := p.GoCommand(ctx, "list", "-e", "-deps", "-json=ImportPath,Module,Match,Imports,TestImports,XTestImports,Error", "all", "tool")
	out, err := tool.Output(cmd)
	if err != nil {
		return nil, fmt.Errorf("list vendored packages: %w", err)
	}
	graph := make(map[string]importPackage)
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var pkg struct {
			ImportPath string
			Module     *struct {
				Path string
				Main bool
			}
			Match, Imports, TestImports, XTestImports []string
			Error                                     *struct{}
		}
		if err := dec.Decode(&pkg); err != nil {
			return nil, err
		}
		if pkg.Module == nil || pkg.Error != nil {
			continue
		}
		// Treat each main package's tests as a distinct hop, as go mod why does.
		if pkg.Module.Main && len(pkg.TestImports)+len(pkg.XTestImports) > 0 {
			test := pkg.ImportPath + " [test]"
			graph[test] = importPackage{imports: append(pkg.TestImports, pkg.XTestImports...)}
			pkg.Imports = append(pkg.Imports, test)
		}
		graph[pkg.ImportPath] = importPackage{module: pkg.Module.Path, imports: pkg.Imports, main: pkg.Module.Main, tool: slices.Contains(pkg.Match, "tool")}
	}
	return shortestImports(graph), nil
}

// shortestImports finds a deterministic shortest import chain to each non-main
// module, preferring production over test paths and main packages over declared tools.
func shortestImports(graph map[string]importPackage) map[string]ImportPath {
	paths := make(map[string]ImportPath)
	bfs := func(roots []string, allowTest, tool bool) {
		slices.Sort(roots)
		parents := make(map[string]string, len(roots))
		queue := make([]string, 0, len(roots))
		for _, root := range roots {
			if _, seen := parents[root]; !seen {
				parents[root] = ""
				queue = append(queue, root)
			}
		}
		for i := 0; i < len(queue); i++ {
			name := queue[i]
			pkg := graph[name]
			if _, found := paths[pkg.module]; !found && pkg.module != "" && !pkg.main {
				var chain []string
				for at := name; at != ""; at = parents[at] {
					chain = append(chain, at)
				}
				slices.Reverse(chain)
				paths[pkg.module] = ImportPath{Packages: chain, Tool: tool}
			}
			slices.Sort(pkg.imports)
			for _, dep := range pkg.imports {
				if !allowTest && strings.HasSuffix(dep, " [test]") {
					continue
				}
				if _, ok := graph[dep]; !ok {
					continue
				}
				if _, seen := parents[dep]; !seen {
					parents[dep] = name
					queue = append(queue, dep)
				}
			}
		}
	}
	var mainRoots, toolRoots []string
	for name, pkg := range graph {
		if pkg.main && !pkg.tool {
			mainRoots = append(mainRoots, name)
		}
		if pkg.tool {
			toolRoots = append(toolRoots, name)
		}
	}
	// Prefer production paths over test-only paths, and both over declared tools,
	// so alphabetical tie-breaking cannot hide a production dependency.
	bfs(mainRoots, false, false)
	bfs(mainRoots, true, false)
	bfs(toolRoots, false, true)
	bfs(toolRoots, true, true)
	return paths
}
