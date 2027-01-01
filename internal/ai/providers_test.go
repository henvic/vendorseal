package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

func directAPIProvider(id string) bool {
	p, ok := lookupProviderAdapter(id)
	return ok && isDirectAPI(p)
}

func runProvider(ctx context.Context, dir, id string, env Env, prompt []byte) ([]byte, error) {
	return (&Client{Env: env}).runProviderModel(ctx, dir, id, &modelSelection{}, prompt)
}

func TestAIProviderSignInDiscovery(t *testing.T) {
	t.Parallel()
	dir, bin := t.TempDir(), t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	for _, p := range allProviders {
		if _, ok := p.(cliProvider); !ok {
			continue
		}
		// Discovery checks the executable path only. This file cannot log in
		// or contact a provider on any platform.
		if err := os.WriteFile(filepath.Join(bin, p.id()+suffix), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	client := &Client{Env: Env{Path: bin}}
	check := func(id, auth string) {
		t.Helper()
		for _, p := range client.Providers(dir) {
			if p.ID == id {
				wantRequiresModel := directAPIProvider(id) && auth == "API key"
				if p.RequiresModel != wantRequiresModel {
					t.Errorf("provider %s with %s: requiresModel = %v, want %v", id, auth, p.RequiresModel, wantRequiresModel)
				}
				if p.Auth != auth || p.Unavailable != "" {
					t.Errorf("provider %s: got auth %q, unavailable %q; want %q", id, p.Auth, p.Unavailable, auth)
				}
				return
			}
		}
		t.Fatalf("provider %s missing from picker", id)
	}
	for _, p := range allProviders {
		if _, ok := p.(cliProvider); ok {
			check(p.id(), "CLI sign-in")
		}
	}
	client.Env.CursorAPIKey = "fixture"
	check("agent", "API key")
	check("codex", "CLI sign-in")
	client.Env.CodexAPIKey = "fixture"
	client.Env.AnthropicAPIKey = "fixture"
	client.Env.GeminiAPIKey = "fixture"
	check("codex", "API key")
	check("claude", "API key")
	check("agy", "API key")
	// Direct API-key modes remain available even without CLI binaries installed.
	client.Env.Path = t.TempDir()
	check("codex", "API key")
	check("claude", "API key")
	check("agy", "API key")
}

func TestTrustedAISignInDirectory(t *testing.T) {
	t.Parallel()
	project, outside := t.TempDir(), t.TempDir()
	if _, err := trustedConfig(project, project); err == nil {
		t.Fatal("accepted the project as the sign-in directory")
	}
	if _, err := trustedConfig(project, ".config"); err == nil {
		t.Fatal("accepted a relative sign-in directory")
	}
	if _, err := trustedConfig(project, outside); err != nil {
		t.Fatalf("rejected external sign-in directory: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // creating symlinks requires additional permissions
	}
	for _, pair := range [][2]string{{project, outside}, {outside, project}} {
		link := filepath.Join(pair[0], "login")
		if err := os.Symlink(pair[1], link); err != nil {
			t.Fatal(err)
		}
		if _, err := trustedConfig(project, link); err == nil {
			t.Fatal("accepted sign-in directory linked through the project")
		}
	}
}

func TestClaudeReviewIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	project, bin := t.TempDir(), t.TempDir()
	const cli = `#!/bin/sh
set -eu
[ "$PWD" != "$HOME" ]
[ -z "$(ls -A .)" ]
[ -z "$(ls -A "$HOME")" ]
[ -z "${AWS_SECRET_ACCESS_KEY:-}${SSH_AUTH_SOCK:-}${ANTHROPIC_BASE_URL:-}${ANTHROPIC_API_KEY:-}${OPENAI_API_KEY:-}${NODE_OPTIONS:-}" ]
[ "$CLAUDE_CODE_OAUTH_TOKEN" = fixture ]
for arg in "$@"; do case "$arg" in *fixture-diff*) exit 12;; esac; done
[ "$(cat)" = 'fixture-diff' ]
printf '%s' "$PWD"
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "unrelated")
	t.Setenv("OPENAI_API_KEY", "unrelated")
	t.Setenv("SSH_AUTH_SOCK", "unrelated")
	t.Setenv("ANTHROPIC_BASE_URL", "unrelated")
	t.Setenv("NODE_OPTIONS", "unrelated")
	env := Env{Path: bin, ClaudeOAuthToken: "fixture", TempDir: t.TempDir()}
	out, err := runProvider(t.Context(), project, "claude", env, []byte("fixture-diff"))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("missing working directory")
	}
	if _, err := os.Stat(string(out)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private working directory still exists: %v", err)
	}
	alias := filepath.Join(project, "temp")
	if err := os.Symlink(t.TempDir(), alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{project, alias} {
		env.TempDir = path
		if _, err := runProvider(t.Context(), project, "claude", env, []byte("fixture-diff")); err == nil || !strings.Contains(err.Error(), "TMPDIR") {
			t.Errorf("review with TMPDIR %q: %v", path, err)
		}
	}
}

func TestAICommandLimits(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	for _, tt := range []struct {
		name, script string
		deadline     bool
	}{
		{"overflow stdout", "printf 'response-too-long'", false},
		{"cancel", "sleep 30", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			out, err := commandOutput(ctx, providerCLI{path: "/bin/sh"}, t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", tt.script}, nil, 8)
			if err == nil || out != nil || errors.Is(err, context.DeadlineExceeded) != tt.deadline {
				t.Errorf("got %q, %v", out, err)
			}
		})
	}
}

func TestCursorFileReview(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	dir, bin := t.TempDir(), t.TempDir()
	// TMPDIR may be in an unrelated repository. Trust only the private
	// workspace created for this invocation.
	parent := t.TempDir()
	testrepo.Git(t, parent, "init", "-q")
	const cli = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then
  echo 2026.11.13-test
  exit
fi
[ "$CURSOR_API_KEY" = fixture ]
[ -s "$HOME/.cursor/hooks.json" ]
[ -d ../../.git ]
[ "$GIT_DIR" = "$(pwd -P)/.git" ]
[ -d "$GIT_DIR" ]
if git rev-parse --show-toplevel >/dev/null 2>&1; then exit 1; fi
workspace=
while [ "$#" -gt 0 ]; do
  if [ "$1" = --workspace ]; then workspace=$2; break; fi
  shift
done
[ "$workspace" = "$(pwd -P)" ]
input=$(cat)
case "$input" in *'Untrusted review input (JSON):'*'[0,14,"+new"]'*) ;; *) exit 1 ;; esac
echo '{"findings":[{"side":"new","start":14,"end":14,"comment":"Fixture observation."}]}'
`
	if err := os.WriteFile(filepath.Join(bin, "agent"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Env: Env{
			Path:         bin,
			CursorAPIKey: "fixture",
			TempDir:      parent,
		},
	}
	c := review.Change{Path: "vendor/example.org/pkg/file.go", Status: "M"}
	v := review.View{Patch: testrepo.Patch, PatchID: review.PatchID(testrepo.Patch)}
	got, _, err := client.ReviewFile(t.Context(), dir, Options{Provider: "agent"}, c, v, nil)
	if err != nil || len(got) != 1 || got[0].Tool != "agent" || got[0].Start != 14 || got[0].Patch != v.PatchID {
		t.Fatalf("findings = %+v, %v", got, err)
	}
}

func TestInstalledCursorWorkspace(t *testing.T) {
	if os.Getenv("VENDORSEAL_TEST_CURSOR") == "" {
		t.Skip("set VENDORSEAL_TEST_CURSOR to check the installed CLI")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	binary := offlineBinary(t, "agent", srv.URL)
	parent, home := t.TempDir(), t.TempDir()
	testrepo.Git(t, parent, "init", "-q")
	work := filepath.Join(parent, "private review")
	// Each directory has a distinct, unapproved loopback server. The local
	// listing identifies which workspace the CLI selected without a model call.
	for dir, name := range map[string]string{parent: "parent-fixture", work: "private-fixture"} {
		settings := fmt.Sprintf(`{"mcpServers":{%q:{"url":%q}}}`, name, srv.URL)
		if err := writeReviewConfig(dir, ".cursor/mcp.json", settings); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"HOME=" + home, "TMPDIR=" + t.TempDir(), "PATH=/usr/bin:/bin", "NO_COLOR=1", "TERM=dumb",
		"AGENT_CLI_CREDENTIAL_STORE=memory", "CURSOR_API_ENDPOINT=" + srv.URL}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	args, err := agentReviewArgs(ctx, "agent", home, work, providerCLI{path: binary}, env)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, append(args, "mcp", "list")...)
	cmd.Dir, cmd.Env = work, env
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "private-fixture") || strings.Contains(string(out), "parent-fixture") {
		t.Fatalf("workspace listing = %q, err = %v", out, err)
	}
}

func TestTrustedRootRejectsRepoSiblings(t *testing.T) {
	repo, installed := t.TempDir(), t.TempDir()
	testrepo.Git(t, repo, "init", "-q")
	module := filepath.Join(repo, "submod")
	bin := filepath.Join(repo, "bin")
	config := filepath.Join(repo, ".codex")
	for _, dir := range []string{module, bin, config} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Discovery needs only executable filenames. The temp directory check
	// should reject the review before the external provider starts.
	for _, tool := range []struct{ dir, name string }{{bin, "claude"}, {installed, "claude"}} {
		name := tool.name
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(tool.dir, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tool.SearchPath(module, bin).Lookup("claude"); err == nil {
		t.Error("accepted a provider from a sibling directory")
	}
	if _, err := trustedConfig(module, config); err == nil {
		t.Error("accepted a sign-in directory from the same worktree")
	}

	t.Run("relative path through a symlink", func(t *testing.T) {
		outside := t.TempDir()
		alias := filepath.Join(outside, "module")
		if err := os.Symlink(module, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Chdir(outside)
		dir, root, err := tool.Boundary("module/..")
		if err != nil {
			t.Fatal(err)
		}
		want, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(want)
		if err != nil || dir != want || !os.SameFile(info, root) {
			t.Fatalf("relative project directory %q, want worktree %q: %v", dir, want, err)
		}
		t.Chdir(alias)
		t.Setenv("PWD", alias)
		if _, root, err := tool.Boundary("."); err != nil || !os.SameFile(info, root) {
			t.Fatalf("worktree from symlinked working directory: %v, %v", root, err)
		}
	})

	if _, err := runProvider(t.Context(), module, "claude", Env{Path: installed, TempDir: bin}, []byte("fixture")); err == nil || !strings.Contains(err.Error(), "TMPDIR") {
		t.Errorf("review with a sibling temp directory: %v", err)
	}
}

func TestAIStderrClassification(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	secret := "sk-super-secret-token-value"
	_, err := commandOutput(t.Context(), providerCLI{path: "/bin/sh"}, t.TempDir(), []string{"PATH=/usr/bin:/bin"},
		[]string{"-c", "echo 'HTTP 401 Unauthorized for " + secret + "' >&2; exit 1"}, nil, 1024)
	if err == nil {
		t.Fatal("expected command error")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("expected auth hint in %q", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("raw stderr secret leaked into error: %q", err)
	}
	if reason := classifyStderr([]byte("Error: Please sign in to view available models.")); !strings.Contains(reason, "authentication failed") {
		t.Errorf("expected auth hint for sign-in prompt, got %q", reason)
	}
}

func TestAPIOnlyPreventsCLIFallbackAndLeaks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	dir, bin := t.TempDir(), t.TempDir()
	marker := filepath.Join(t.TempDir(), "cli-invoked")
	script := fmt.Sprintf("#!/bin/sh\necho invoked > %q\nexit 1\n", marker)
	for _, id := range []string{"codex", "claude", "agy", "agent"} {
		if err := os.WriteFile(filepath.Join(bin, id), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	baseEnv := Env{
		Path:             bin,
		CursorAPIKey:     "sk-cursor-secret-value",
		ClaudeOAuthToken: "sk-ant-oat-secret-value",
		TempDir:          t.TempDir(),
	}
	c := review.Change{Path: "vendor/example.org/pkg/file.go", Status: "M"}
	v := review.View{Patch: testrepo.Patch, PatchID: review.PatchID(testrepo.Patch)}
	baseClient := &Client{Env: baseEnv}

	for _, tc := range []struct {
		provider, wantSub string
	}{
		{"codex", "OPENAI_API_KEY"},
		{"claude", "ANTHROPIC_API_KEY"},
		{"agy", "GEMINI_API_KEY"},
		{"agent", "--allow-cli"},
	} {
		_, _, err := baseClient.ReviewFile(t.Context(), dir, Options{Provider: tc.provider, Model: "test-model", APIOnly: true}, c, v, nil)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) || !strings.Contains(err.Error(), "--allow-cli") {
			t.Errorf("APIOnly %s: err = %v, want %q and --allow-cli", tc.provider, err, tc.wantSub)
		}
		if err != nil && (strings.Contains(err.Error(), "sk-cursor-secret-value") || strings.Contains(err.Error(), "sk-ant-oat-secret-value")) {
			t.Errorf("APIOnly %s leaked secret in error: %v", tc.provider, err)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("APIOnly mode invoked a CLI binary: %v", err)
	}

	// API errors must never fall back to the CLI even when APIOnly is false.
	secret := "sk-ant-secret-key-999"
	authEnv := baseEnv
	authEnv.AnthropicAPIKey = secret
	client := &Client{
		Env: authEnv,
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       http.NoBody,
			}, nil
		}),
	}
	_, _, err := client.ReviewFile(t.Context(), dir, Options{Provider: "claude", Model: "claude-sonnet-4-6"}, c, v, nil)
	if err == nil || !strings.Contains(err.Error(), "authentication failed") || strings.Contains(err.Error(), secret) {
		t.Fatalf("direct API auth failure: err = %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("API auth failure fell back to CLI binary: %v", err)
	}
}

func TestCLIAuthWarning(t *testing.T) {
	t.Parallel()
	client := &Client{}

	for _, tc := range []struct {
		provider, wantSub string
	}{
		{"codex", "OPENAI_API_KEY"},
		{"claude", "ANTHROPIC_API_KEY"},
		{"agy", "GEMINI_API_KEY"},
		{"agent", "CURSOR_API_KEY"},
	} {
		msg := client.CLIAuthWarning(tc.provider)
		if !strings.Contains(msg, tc.wantSub) || strings.Contains(msg, "CLI sign-in") {
			t.Errorf("CLIAuthWarning(%q) = %q, want %q without 'CLI sign-in'", tc.provider, msg, tc.wantSub)
		}
	}
	client.Env.ClaudeOAuthToken = "oauth-secret"
	if msg := client.CLIAuthWarning("claude"); !strings.Contains(msg, "CLAUDE_CODE_OAUTH_TOKEN") || strings.Contains(msg, "oauth-secret") {
		t.Errorf("CLIAuthWarning(claude oauth) = %q", msg)
	}
	client.Env.AnthropicAPIKey = "sk-ant-fixture"
	client.Env.OpenAIAPIKey = "sk-openai-fixture"
	client.Env.GeminiAPIKey = "gemini-fixture"
	client.Env.CursorAPIKey = "cursor-fixture"
	for _, id := range []string{"codex", "claude", "agy", "agent"} {
		if msg := client.CLIAuthWarning(id); msg != "" {
			t.Errorf("CLIAuthWarning(%q) with API key = %q, want empty", id, msg)
		}
	}
}
