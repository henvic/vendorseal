package analysis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// VulnOptions configures a govulncheck vulnerability scan.
type VulnOptions struct {
	Binary string        // path to the trusted govulncheck executable
	Target review.Target // Go analysis target platform (default: host)
	DB     string        // optional GOVULNDB vulnerability database URL or path
}

// ScanVulnerabilities runs govulncheck against the staged working copy for opts.Target.
func ScanVulnerabilities(ctx context.Context, r *review.Session, opts VulnOptions) (VulnReport, error) {
	var empty VulnReport
	tmp, err := os.MkdirTemp("", "vendorseal-govulncheck-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(tmp)
	p, err := r.StageWorking(ctx, tmp, opts.Target)
	if err != nil {
		return empty, err
	}
	if err := p.UseModules(ctx); err != nil {
		return empty, err
	}
	args := []string{"-json"}
	if opts.DB != "" {
		args = append(args, "-db", opts.DB)
	}
	cmd := p.Command(ctx, opts.Binary, append(args, p.Patterns...)...)
	out, err := tool.Output(cmd)
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil {
		return empty, vulnScanError(err.Error())
	}
	return readVulnerabilities(out, p.Project, p.Lines, vendoredLocalModules(p.Manifest), p.Target().String())
}

// vendoredLocalModules maps local replacement directory paths in manifest to
// their vendored module paths, considering only modules that supply a package
// so unused replacements targeting the same directory are ignored.
func vendoredLocalModules(manifest []byte) map[string]string {
	versions := review.ModuleVersions(manifest)
	locals := make(map[string]string)
	for module := range VendorPackages(string(manifest)) {
		_, target, ok := strings.Cut(versions[module], " => ")
		if ok && (strings.HasPrefix(target, ".") || filepath.IsAbs(target)) {
			locals[target] = module
		}
	}
	return locals
}

// vulnScanError formats a govulncheck failure message, replacing Go version
// mismatch errors with upgrade guidance and truncating long output to valid UTF-8.
func vulnScanError(msg string) error {
	if strings.Contains(msg, "mismatch between the Go version") || strings.Contains(msg, "requires newer Go version") {
		return errors.New("govulncheck could not load this project with the current Go toolchain. Update the scanner with go install golang.org/x/vuln/cmd/govulncheck@latest")
	}
	msg = strings.ToValidUTF8(msg, "\ufffd")
	if len(msg) > 2048 {
		end := 2048
		for !utf8.RuneStart(msg[end]) {
			end--
		}
		msg = msg[:end] + "…"
	}
	return fmt.Errorf("govulncheck: %s", msg)
}
