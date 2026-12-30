package review

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func TestParseAndValidateTarget(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{"linux/amd64", "darwin/arm64", "windows/386", "wasip1/wasm"} {
		got, err := ParseTarget(spec)
		if err != nil || got.String() != spec {
			t.Errorf("ParseTarget(%q) = (%+v, %v), want %q", spec, got, err, spec)
		}
	}
	for _, spec := range []string{"", "linux", "linux/", "/amd64", "Linux/amd64", "linux/amd64/extra", "linux/amd 64", "../amd64"} {
		if _, err := ParseTarget(spec); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("ParseTarget(%q) err = %v, want ErrInvalidTarget", spec, err)
		}
	}

	dir := testrepo.New(t)
	pathEnv := os.Getenv("PATH")
	got, supported, err := validateTarget(t.Context(), dir, pathEnv, "linux/amd64")
	if err != nil || got != (Target{GOOS: "linux", GOARCH: "amd64"}) || !slices.Contains(supported, HostTarget()) {
		t.Fatalf("validateTarget(linux/amd64) = (%+v, len=%d, %v)", got, len(supported), err)
	}
	if _, _, err := validateTarget(t.Context(), dir, pathEnv, "linux/x86_64"); !errors.Is(err, ErrInvalidTarget) {
		t.Fatalf("validateTarget(linux/x86_64) err = %v, want ErrInvalidTarget", err)
	}
}

func TestStageWorkingForTarget(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n\ngo 1.23\n\nrequire (\n\texample.org/linuxdep v1.0.0\n\texample.org/darwindep v1.0.0\n)\n")
	testrepo.Write(t, dir, "app_linux.go", "package app\nimport _ \"example.org/linuxdep\"\n")
	testrepo.Write(t, dir, "app_darwin.go", "package app\nimport _ \"example.org/darwindep\"\n")
	testrepo.Write(t, dir, "vendor/modules.txt", "# example.org/linuxdep v1.0.0\n## explicit; go 1.23\nexample.org/linuxdep\n# example.org/darwindep v1.0.0\n## explicit; go 1.23\nexample.org/darwindep\n")
	testrepo.Write(t, dir, "vendor/example.org/linuxdep/linuxdep.go", "//go:build linux\n\npackage linuxdep\n")
	testrepo.Write(t, dir, "vendor/example.org/darwindep/darwindep.go", "//go:build darwin\n\npackage darwindep\n")

	r, err := Open(t.Context(), dir, Options{IncludeUnchanged: true, Env: testEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, tc := range []struct {
		target      Target
		wantPresent string
		wantAbsent  string
	}{
		{Target{GOOS: "linux", GOARCH: "amd64"}, "example.org/linuxdep", "example.org/darwindep"},
		{Target{GOOS: "darwin", GOARCH: "arm64"}, "example.org/darwindep", "example.org/linuxdep"},
	} {
		p, err := r.StageWorking(t.Context(), t.TempDir(), tc.target)
		if err != nil {
			t.Fatalf("%s StageWorking: %v", tc.target, err)
		}
		if p.Target() != tc.target {
			t.Fatalf("p.Target() = %v, want %v", p.Target(), tc.target)
		}
		envOut, err := tool.Output(p.GoCommand(t.Context(), "env", "GOOS", "GOARCH", "CGO_ENABLED"))
		if err != nil {
			t.Fatalf("%s go env: %v", tc.target, err)
		}
		lines := strings.Fields(string(envOut))
		if !slices.Equal(lines, []string{tc.target.GOOS, tc.target.GOARCH, "0"}) {
			t.Fatalf("%s env = %q, want [%s %s 0]", tc.target, lines, tc.target.GOOS, tc.target.GOARCH)
		}
		paths, err := p.ImportPaths(t.Context())
		if err != nil {
			t.Fatalf("%s ImportPaths: %v", tc.target, err)
		}
		if len(paths[tc.wantPresent].Packages) == 0 {
			t.Errorf("%s: missing import path for %s (got %+v)", tc.target, tc.wantPresent, paths)
		}
		if len(paths[tc.wantAbsent].Packages) != 0 {
			t.Errorf("%s: unexpected import path for %s: %+v", tc.target, tc.wantAbsent, paths[tc.wantAbsent])
		}
	}
}
