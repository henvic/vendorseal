package webui

import (
	"context"
	"encoding/json"
	"go/token"
	"go/version"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

type capabilityDocs struct {
	packages map[string]string // import path to its versioned documentation path
	goroot   string
	tool     string
}

func newCapabilityDocs(ctx context.Context, p *review.ScanProject) *capabilityDocs {
	d := &capabilityDocs{packages: make(map[string]string)}
	versions := review.ModuleVersions(p.Manifest)
	for file := range p.Lines {
		pkg := path.Dir(file)
		if _, ok := d.packages[pkg]; ok {
			continue
		}
		// Record even unpublished packages, so a local replacement cannot
		// fall through to lookup in the standard library.
		module := review.ModuleForPath(file, versions)
		d.packages[pkg] = packageDocPath(pkg, module, versions[module])
	}
	// Capslock uses the local go command on PATH, which can differ from
	// the toolchain that built Vendorseal.
	var env struct{ GOROOT, GOVERSION string }
	data, err := tool.Output(p.GoCommand(ctx, "env", "-json", "GOROOT", "GOVERSION"))
	if err == nil && json.Unmarshal(data, &env) == nil && version.IsValid(env.GOVERSION) && !strings.Contains(env.GOVERSION, "-") {
		d.goroot, d.tool = env.GOROOT, env.GOVERSION
	}
	return d
}

func packageDocPath(pkg, module, spec string) string {
	published, v := moduleRelease(module, spec)
	if v == "" || !fs.ValidPath(pkg) || (pkg != module && !strings.HasPrefix(pkg, module+"/")) {
		return ""
	}
	return published + "@" + v + strings.TrimPrefix(pkg, module)
}

func fileDocURL(c review.Change) string {
	pkg := c.Module // Module documentation for files such as CHANGES.md.
	if file := review.VendorRelative(c.Path); strings.HasSuffix(file, ".go") {
		pkg = path.Dir(file)
	}
	spec := c.NewVersion
	if c.Status == "D" {
		spec = c.OldVersion
	}
	if doc := packageDocPath(pkg, c.Module, spec); doc != "" {
		return (&url.URL{Scheme: "https", Host: "pkg.go.dev", Path: "/" + doc}).String()
	}
	return ""
}

func (d *capabilityDocs) symbolURL(pkg, name string) string {
	if pkg == "" || strings.ContainsAny(name, "$#") {
		return "" // A closure, wrapper or init function has no documented declaration.
	}
	var receiver string
	if recv, method, ok := strings.Cut(name, ")."); ok && strings.HasPrefix(recv, "(") {
		recv = strings.TrimPrefix(strings.TrimPrefix(recv, "("), "*")
		typ, ok := strings.CutPrefix(recv, pkg+".")
		receiver = exportedDecl(typ)
		if !ok || receiver == "" {
			return ""
		}
		name = method
	} else {
		var ok bool
		if name, ok = strings.CutPrefix(name, pkg+"."); !ok {
			return ""
		}
	}
	symbol := exportedDecl(name)
	if symbol == "" {
		return ""
	}
	doc, known := d.packages[pkg]
	if !known && d.goroot != "" {
		first, _, _ := strings.Cut(pkg, "/")
		local, err := filepath.Localize(pkg)
		if err == nil && pkg != "." && !strings.Contains(first, ".") && first != "vendor" && first != "cmd" {
			if dir, err := os.Stat(filepath.Join(d.goroot, "src", local)); err == nil && dir.IsDir() {
				doc = pkg + "@" + d.tool
			}
		}
		d.packages[pkg] = doc
	}
	if doc == "" {
		return ""
	}
	if receiver != "" {
		symbol = receiver + "." + symbol
	}
	return (&url.URL{Scheme: "https", Host: "pkg.go.dev", Path: "/" + doc, Fragment: symbol}).String()
}

// SSA includes type arguments for instantiated functions and receiver types.
func exportedDecl(name string) string {
	ident, _, generic := strings.Cut(name, "[")
	if generic && !strings.HasSuffix(name, "]") || !token.IsExported(ident) || !token.IsIdentifier(ident) {
		return ""
	}
	return ident
}
