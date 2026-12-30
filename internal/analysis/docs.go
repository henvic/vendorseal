package analysis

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
	"regexp"
	"strings"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// publishedVersion matches canonical Go module semantic versions (including
// prerelease and +incompatible suffixes) suitable for pkg.go.dev URLs.
var publishedVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+incompatible)?$`)

// ModuleRelease resolves a vendor/modules.txt version, including a versioned
// replacement. Local replacements have no published version to compare.
func ModuleRelease(module, spec string) (string, string) {
	fields := strings.Fields(spec)
	if len(fields) == 4 && fields[1] == "=>" {
		module = fields[2]
		fields = fields[3:]
	}
	host, _, _ := strings.Cut(module, "/")
	if len(fields) != 1 || !publishedVersion.MatchString(fields[0]) || !fs.ValidPath(module) ||
		host == "." || !strings.Contains(host, ".") {
		return "", ""
	}
	return module, fields[0]
}

// capabilityDocs resolves Go package and standard-library symbol names to
// versioned pkg.go.dev documentation URLs for a scan project.
type capabilityDocs struct {
	packages map[string]string // import path to its versioned documentation path
	goroot   string
	tool     string
}

// newCapabilityDocs builds a capabilityDocs resolver from p's vendor manifest
// and the local go toolchain's GOROOT and GOVERSION.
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

// packageDocPath returns the versioned pkg.go.dev path (module@version/subpkg)
// for pkg within module if spec names a published release, or "" otherwise.
func packageDocPath(pkg, module, spec string) string {
	published, v := ModuleRelease(module, spec)
	if v == "" || !fs.ValidPath(pkg) || (pkg != module && !strings.HasPrefix(pkg, module+"/")) {
		return ""
	}
	return published + "@" + v + strings.TrimPrefix(pkg, module)
}

// FileDocURL returns the pkg.go.dev URL for the package or module containing c, if published.
func FileDocURL(c review.Change) string {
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

// symbolURL returns the pkg.go.dev anchor URL for the SSA symbol name in pkg
// when it names an exported declaration in a published vendored or standard
// library package, or "" otherwise.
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

// exportedDecl strips optional generic type arguments from an SSA declaration
// name and returns the base identifier if it is a valid exported Go identifier.
func exportedDecl(name string) string {
	ident, _, generic := strings.Cut(name, "[")
	if generic && !strings.HasSuffix(name, "]") || !token.IsExported(ident) || !token.IsIdentifier(ident) {
		return ""
	}
	return ident
}
