package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func scanVulnerabilities(ctx context.Context, binary string, r *review) (webVulnReport, error) {
	var empty webVulnReport
	tmp, err := os.MkdirTemp("", "vendorseal-govulncheck-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(tmp)
	p, err := stageScanProject(ctx, r, tmp)
	if err != nil {
		return empty, err
	}
	if err := p.useModules(ctx); err != nil {
		return empty, err
	}
	// govulncheck identifies unversioned local replacements by their disk path.
	locals := make(map[string]string)
	for name, version := range moduleVersions(p.manifest) {
		_, target, ok := strings.Cut(version, " => ")
		if ok && (strings.HasPrefix(target, ".") || filepath.IsAbs(target)) {
			locals[target] = name
		}
	}

	args := []string{"-json"}
	if db := os.Getenv("GOVULNDB"); db != "" {
		args = append(args, "-db", db)
	}
	cmd := p.command(ctx, binary, append(args, p.patterns...)...)
	out, err := commandOutput(cmd)
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "mismatch between the Go version") || strings.Contains(msg, "requires newer Go version") {
			return empty, errors.New("govulncheck could not load this project with the current Go toolchain. Update the scanner with go install golang.org/x/vuln/cmd/govulncheck@latest")
		}
		if len(msg) > 2048 {
			msg = msg[:2048] + "…"
		}
		return empty, fmt.Errorf("govulncheck: %s", msg)
	}
	return readVulnerabilities(out, p.project, p.lines, locals)
}
