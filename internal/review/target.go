package review

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/henvic/vendorseal/internal/tool"
)

// Target identifies the Go build platform (GOOS/GOARCH) used by Go-toolchain
// analyzers. CGO_ENABLED is always forced to 0 for untrusted-checkout safety.
type Target struct {
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
}

// HostTarget returns the Go platform on which Vendorseal itself is running.
func HostTarget() Target {
	return Target{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
}

// IsZero reports whether neither GOOS nor GOARCH is set.
func (t Target) IsZero() bool {
	return t.GOOS == "" && t.GOARCH == ""
}

// Normalize returns t, or HostTarget if t is zero.
func (t Target) Normalize() Target {
	if t.IsZero() {
		return HostTarget()
	}
	return t
}

// String returns the canonical GOOS/GOARCH form.
func (t Target) String() string {
	t = t.Normalize()
	return t.GOOS + "/" + t.GOARCH
}

// ErrInvalidTarget indicates an invalid or unsupported GOOS/GOARCH target.
var ErrInvalidTarget = fmt.Errorf("invalid target")

// ParseTarget validates the syntax of a GOOS/GOARCH specification.
func ParseTarget(spec string) (Target, error) {
	goos, goarch, ok := strings.Cut(spec, "/")
	if !ok || !validTargetPart(goos) || !validTargetPart(goarch) {
		return Target{}, fmt.Errorf("%w %q; expected GOOS/GOARCH (for example linux/amd64)", ErrInvalidTarget, spec)
	}
	return Target{GOOS: goos, GOARCH: goarch}, nil
}

// validTargetPart reports whether part is a non-empty lowercase alphanumeric or
// underscore GOOS or GOARCH token.
func validTargetPart(part string) bool {
	if part == "" {
		return false
	}
	for i := 0; i < len(part); i++ {
		c := part[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// SupportedTargets returns the GOOS/GOARCH pairs reported offline by "go tool dist list"
// using this project's worktree boundary and search path.
func (p *Project) SupportedTargets(ctx context.Context) ([]Target, error) {
	return supportedTargets(ctx, p.repo, p.env.Path)
}

// ValidateTarget checks spec against the local Go toolchain's supported targets
// using this project's worktree boundary and search path.
func (p *Project) ValidateTarget(ctx context.Context, spec string) (Target, []Target, error) {
	return validateTarget(ctx, p.repo, p.env.Path, spec)
}

// supportedTargets returns the GOOS/GOARCH pairs reported offline by "go tool dist list".
func supportedTargets(ctx context.Context, repo, pathEnv string) ([]Target, error) {
	tools := tool.SearchPath(repo, pathEnv).ForGo()
	goBin, err := tools.Lookup("go")
	if err != nil {
		return nil, err
	}
	cmd := tool.Command(ctx, goBin, "tool", "dist", "list")
	cmd.Dir = filepath.Dir(goBin)
	cmd.Env = append(cmd.Environ(), "PATH="+tools.String(), "GOENV=off", "GOTOOLCHAIN=local", "GOFLAGS=")
	out, err := tool.Output(cmd)
	if err != nil {
		return nil, fmt.Errorf("list Go targets: %w", err)
	}
	var targets []Target
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if t, err := ParseTarget(line); err == nil {
			targets = append(targets, t)
		}
	}
	slices.SortFunc(targets, compareTarget)
	return slices.Compact(targets), nil
}

// compareTarget orders Target values by GOOS and then GOARCH.
func compareTarget(a, b Target) int {
	if a.GOOS != b.GOOS {
		return strings.Compare(a.GOOS, b.GOOS)
	}
	return strings.Compare(a.GOARCH, b.GOARCH)
}

// validateTarget checks spec against the local Go toolchain's supported targets.
func validateTarget(ctx context.Context, repo, pathEnv, spec string) (Target, []Target, error) {
	target, err := ParseTarget(spec)
	if err != nil {
		return Target{}, nil, err
	}
	supported, err := supportedTargets(ctx, repo, pathEnv)
	if err != nil {
		return Target{}, nil, err
	}
	if !slices.Contains(supported, target) {
		return Target{}, supported, fmt.Errorf("%w %q: unsupported by Go toolchain (run \"go tool dist list\" for supported GOOS/GOARCH pairs)", ErrInvalidTarget, spec)
	}
	return target, supported, nil
}
