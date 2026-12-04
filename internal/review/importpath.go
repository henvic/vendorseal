package review

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/henvic/vendorseal/internal/tool"
)

// ImportPath is a shortest chain of packages from a project package or declared tool.
type ImportPath struct {
	Packages []string
	Tool     bool
}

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

func shortestImports(graph map[string]importPackage) map[string]ImportPath {
	parents := make(map[string]string)
	var queue []string
	for name, pkg := range graph {
		if pkg.main || pkg.tool {
			queue = append(queue, name)
			parents[name] = ""
		}
	}
	// Tie-break equally short paths by package name, independently of map order.
	slices.Sort(queue)
	paths := make(map[string]ImportPath)
	for i := 0; i < len(queue); i++ {
		name := queue[i]
		pkg := graph[name]
		if _, found := paths[pkg.module]; !found && pkg.module != "" && !pkg.main {
			var chain []string
			for at := name; at != ""; at = parents[at] {
				chain = append(chain, at)
			}
			slices.Reverse(chain)
			paths[pkg.module] = ImportPath{Packages: chain, Tool: graph[chain[0]].tool}
		}
		slices.Sort(pkg.imports)
		for _, dep := range pkg.imports {
			if _, ok := graph[dep]; !ok {
				continue
			}
			if _, seen := parents[dep]; !seen {
				parents[dep] = name
				queue = append(queue, dep)
			}
		}
	}
	return paths
}
