package analysis

import (
	"cmp"
	"iter"
	"path"
	"strings"
)

// Location identifies a line and symbol within a file in a scan report.
type Location struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Function string `json:"function"`
}

// CompareLocations orders locations by path, line number, and symbol name.
func CompareLocations(a, b Location) int {
	return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Function, b.Function))
}

// VendorPackages yields the declaring module and the literal text of each
// package entry in vendor/modules.txt, including malformed entries that need
// a coverage diagnostic.
func VendorPackages(manifest string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		module := "vendor"
		for line := range strings.SplitSeq(manifest, "\n") {
			line = strings.TrimSpace(line)
			if header, ok := strings.CutPrefix(line, "# "); ok {
				module = "vendor"
				if fields := strings.Fields(header); len(fields) >= 2 {
					module = fields[0]
				}
			} else if line != "" && line[0] != '#' && !yield(module, line) {
				return
			}
		}
	}
}

// CapabilitySourcePackage returns the vendored import path for a buildable
// non-test Go source file path (vendor-relative), or "" if not applicable.
func CapabilitySourcePackage(file string) string {
	dir, name := path.Split(file)
	if dir == "" || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name[0] == '.' || name[0] == '_' {
		return ""
	}
	return strings.TrimSuffix(dir, "/")
}
