package webui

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

func scanVulnerabilities(ctx context.Context, binary string, r *review.Session) (webVulnReport, error) {
	var empty webVulnReport
	tmp, err := os.MkdirTemp("", "vendorseal-govulncheck-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(tmp)
	p, err := r.StageWorking(ctx, tmp)
	if err != nil {
		return empty, err
	}
	if err := p.UseModules(ctx); err != nil {
		return empty, err
	}
	args := []string{"-json"}
	if db := os.Getenv("GOVULNDB"); db != "" {
		args = append(args, "-db", db)
	}
	cmd := p.Command(ctx, binary, append(args, p.Patterns...)...)
	out, err := tool.Output(cmd)
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil {
		return empty, vulnScanError(err.Error())
	}
	return readVulnerabilities(out, p.Project, p.Lines, vendoredLocalModules(p.Manifest))
}

// govulncheck reports local replacements by disk path. Unused replacements
// can name the same directory, so only consider modules that supply a package.
func vendoredLocalModules(manifest []byte) map[string]string {
	versions := review.ModuleVersions(manifest)
	locals := make(map[string]string)
	for module := range vendorPackages(string(manifest)) {
		_, target, ok := strings.Cut(versions[module], " => ")
		if ok && (strings.HasPrefix(target, ".") || filepath.IsAbs(target)) {
			locals[target] = module
		}
	}
	return locals
}

func vulnScanError(msg string) error {
	if strings.Contains(msg, "mismatch between the Go version") || strings.Contains(msg, "requires newer Go version") {
		return errors.New("govulncheck could not load this project with the current Go toolchain. Update the scanner with go install golang.org/x/vuln/cmd/govulncheck@latest")
	}
	msg = strings.ToValidUTF8(msg, "�")
	if len(msg) > 2048 {
		end := 2048
		for !utf8.RuneStart(msg[end]) {
			end--
		}
		msg = msg[:end] + "…"
	}
	return fmt.Errorf("govulncheck: %s", msg)
}
