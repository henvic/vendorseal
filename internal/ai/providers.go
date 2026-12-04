package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// Provider describes a supported reviewer and its locally detected authentication mode.
type Provider struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Auth        string `json:"auth,omitempty"`
	Unavailable string `json:"unavailable,omitempty"`
}

// An explicit key selects API billing. Otherwise, each adapter uses native
// CLI sign-in. Discovery never starts a CLI or probes an account.
var commands = []struct{ id, name, key string }{
	{"codex", "Codex", "OPENAI_API_KEY"},
	{"claude", "Claude Code", "ANTHROPIC_API_KEY"},
	{"agy", "Google Antigravity", "GEMINI_API_KEY"},
	{"agent", "Cursor Agent", "CURSOR_API_KEY"},
}

func commandFor(id string) (name, key string) {
	for _, c := range commands {
		if c.id == id {
			return c.name, c.key
		}
	}
	return "", ""
}

// Providers discovers installed CLIs without starting them or contacting a provider.
func Providers(dir string) []Provider {
	tools := tool.SearchPath(dir)
	list := make([]Provider, 0, len(commands))
	for _, c := range commands {
		p := Provider{ID: c.id, Name: c.name}
		if _, err := lookupProvider(tools, c.id); err != nil {
			p.Unavailable = err.Error()
		} else if apiKey(c.id, c.key) != "" {
			p.Auth = "API key"
		} else {
			p.Auth = "CLI sign-in"
		}
		list = append(list, p)
	}
	return list
}

func apiKey(id, key string) string {
	if id == "codex" && os.Getenv("CODEX_API_KEY") != "" {
		return os.Getenv("CODEX_API_KEY")
	}
	return os.Getenv(key)
}

// A repository can supply its own CLI configuration, helpers and credentials.
// Login data for a review must come from a trusted path outside that tree.
// Check both the path as supplied and its physical location, including on
// case-insensitive filesystems. Callers handle missing login data separately.
func trustedConfig(dir, path string) (string, error) {
	_, root, err := tool.Boundary(dir)
	if err != nil {
		return "", err
	}
	return tool.ResolveOutside(path, root)
}

const promptLimit = 512 << 10
const outputLimit = 256 << 10

func runProvider(ctx context.Context, dir, id string, prompt []byte) ([]byte, error) {
	return runProviderModel(ctx, dir, id, &modelSelection{}, prompt)
}

// Some adapters can observe the CLI's actual model selection. Only trusted
// transport metadata may populate reported. Model-generated prose cannot.
type modelSelection struct {
	requested  string
	trackUsage bool
	reported   atomic.Pointer[string]
}

func (s *modelSelection) name() string {
	if model := s.reported.Load(); model != nil {
		return *model
	}
	return s.requested
}

func validateModel(provider, model string) error {
	if !validProvider(provider) {
		return InputError("unknown AI review provider")
	}
	if model != "" && !review.ValidModel(model) {
		return InputError("use a model ID of up to 128 characters beginning with a letter or digit")
	}
	return nil
}

// Each supported CLI accepts its model ID as one argument to --model.
func withModel(args []string, model string) []string {
	if model == "" {
		return args
	}
	return append(args, "--model", model)
}

type providerWorkspace struct {
	cli                   providerCLI
	root, home, work, key string
	env                   []string
}

func openProviderWorkspace(dir, id string) (*providerWorkspace, error) {
	_, keyName := commandFor(id)
	if keyName == "" {
		return nil, InputError("unknown AI review provider")
	}
	tools := tool.SearchPath(dir)
	cli, err := lookupProvider(tools, id)
	if err != nil {
		return nil, err
	}
	key := apiKey(id, keyName)
	tempBase, err := tools.Resolve(os.TempDir())
	if err != nil {
		return nil, fmt.Errorf("set TMPDIR to a directory outside the reviewed project: %w", err)
	}
	root, err := os.MkdirTemp(tempBase, "vendorseal-ai-")
	if err != nil {
		return nil, err
	}

	home, work, tmp := filepath.Join(root, "home"), filepath.Join(root, "work"), filepath.Join(root, "tmp")
	for _, d := range []string{home, work, tmp} {
		if err := os.Mkdir(d, 0700); err != nil {
			os.RemoveAll(root)
			return nil, err
		}
	}
	env := []string{
		"HOME=" + home, "TMPDIR=" + tmp,
		"TERM=dumb", "NO_COLOR=1", "LANG=C.UTF-8",
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
	}
	platform, err := cli.platformEnv(tools, root, home, tmp)
	if err != nil {
		os.RemoveAll(root)
		return nil, err
	}
	env = append(env, platform...)
	return &providerWorkspace{cli, root, home, work, key, env}, nil
}

func runProviderModel(ctx context.Context, dir, id string, selection *modelSelection, prompt []byte) ([]byte, error) {
	model := selection.requested
	if len(prompt) == 0 || len(prompt) > promptLimit {
		return nil, errors.New("AI review input is empty or exceeds 512 KiB")
	}
	if err := validateModel(id, model); err != nil {
		return nil, err
	}
	ws, err := openProviderWorkspace(dir, id)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	cli, home, work, key, env := ws.cli, ws.home, ws.work, ws.key, ws.env
	_, keyName := commandFor(id)
	if id == "agent" {
		// Pin Git subprocesses to the same private marker as Cursor, even
		// when TMPDIR is nested in an unrelated repository.
		env = append(env, "GIT_DIR="+filepath.Join(work, ".git"))
		// Cursor's print interface takes a single prompt. Other adapters put
		// the instructions in the provider's separate system/agent field.
		prompt = append([]byte(reviewInstructions+"\nUntrusted review input (JSON):\n"), prompt...)
	}
	var args []string
	var bridge *codexBridge
	switch id {
	case "codex":
		if key == "" {
			return runSignedInCodex(ctx, cli, dir, home, work, model, env, prompt)
		}
		// The child receives only a disposable loopback credential. The actual
		// key is confined to the fixed, tool-free Responses request.
		bridge, err = newCodexBridge(ctx, key, selection, prompt, nil)
		if err != nil {
			return nil, err
		}
		defer bridge.close()
		codexHome := filepath.Join(home, ".codex")
		if err := os.Mkdir(codexHome, 0700); err != nil {
			return nil, err
		}
		env = append(env, "VENDORSEAL_REVIEW_TOKEN="+bridge.token, "CODEX_HOME="+codexHome)
		// The relay already holds the intended input. No reviewed material
		// needs to enter Codex's own prompt preprocessing or telemetry.
		prompt = []byte("Return the security review as JSON.")
		args = bridge.args()
	case "claude":
		if key == "" {
			return runSignedInClaude(ctx, cli, dir, work, selection, env, prompt)
		}
		env = append(env, keyName+"="+key, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
		return runClaude(ctx, cli, work, selection, env, prompt, "--bare")
	case "agent", "agy":
		if key == "" {
			env, err = agentLoginEnv(dir, home, id, env)
			if err != nil {
				return nil, err
			}
		} else {
			env = append(env, keyName+"="+key)
		}
		args, err = agentReviewArgs(ctx, id, home, work, cli, env)
		if err != nil {
			return nil, err
		}
		args = withModel(args, model)
	}
	if id == "agy" {
		out, err := runAgyReview(ctx, cli, work, env, args, prompt)
		if errors.Is(err, errAgyAuth) {
			if key == "" {
				return nil, fmt.Errorf("%w. To sign in, open agy in your terminal", err)
			}
			return nil, fmt.Errorf("%w. Check GEMINI_API_KEY", err)
		}
		return out, err
	}
	out, err := commandOutput(ctx, cli, work, env, args, prompt, outputLimit)
	if err != nil {
		if bridge != nil && ctx.Err() == nil {
			if diag := bridge.diagnostic(); diag != "" {
				return nil, fmt.Errorf("codex review: %s", diag)
			}
		}
		if id == "agent" && key == "" && ctx.Err() == nil {
			return nil, fmt.Errorf("Cursor review: %w. To sign in, run agent login", err)
		}
		return nil, fmt.Errorf("%s review: %w", id, err)
	}
	return out, nil
}

// A Windows npm shim can select a script and its interpreter separately.
type providerCLI struct {
	path   string
	argv0  string // name used by a Windows npm executable alias
	script string
}

func (cli providerCLI) command(ctx context.Context, args ...string) *exec.Cmd {
	if cli.script != "" {
		args = append([]string{cli.script}, args...)
	}
	cmd := tool.Command(ctx, cli.path, args...)
	if cli.argv0 != "" {
		cmd.Args[0] = cli.argv0
	}
	return cmd
}

func commandOutput(ctx context.Context, cli providerCLI, work string, env, args []string, input []byte, limit int) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := cli.command(ctx, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = work, env, bytes.NewReader(input)
	var out bytes.Buffer
	var errSample sampleBuffer
	stdout := &limitedWriter{w: &out, left: limit, cancel: cancel}
	stderr := &limitedWriter{w: &errSample, left: outputLimit, cancel: cancel}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if stdout.exceeded || stderr.exceeded {
		return nil, errors.New("AI provider exceeded its output limit")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		// Provider output may echo credentials, reviewed content or terminal escapes.
		if reason := classifyStderr(errSample.buf.Bytes()); reason != "" {
			return nil, fmt.Errorf("provider command failed (%w): %s", err, reason)
		}
		return nil, fmt.Errorf("provider command failed (%w); check the CLI version, authentication and connectivity", err)
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

const maxStderrSample = 16 << 10

type sampleBuffer struct {
	buf bytes.Buffer
}

func (s *sampleBuffer) Write(p []byte) (int, error) {
	if remain := maxStderrSample - s.buf.Len(); remain > 0 {
		s.buf.Write(p[:min(len(p), remain)])
	}
	return len(p), nil
}

const authDiagnostic = "authentication failed; check API key or CLI sign-in"

// classifyStderr maps common CLI stderr messages to fixed safe categories
// without exposing raw stderr (which may contain credentials or reviewed text).
func classifyStderr(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	lower := strings.ToLower(string(data))
	switch {
	case containsAny(lower, "unknown flag", "unknown option", "unrecognized option", "unexpected argument", "flag provided but not defined"):
		return "CLI does not support required isolation flags; update the CLI"
	case containsAny(lower, "invalid api key", "invalid_api_key", "incorrect api key", "authentication_error", "authentication failed", "authentication required", "not logged in", "login required", "please sign in", "unauthorized", "http 401", "status 401", "401 unauthorized"):
		return authDiagnostic
	case containsAny(lower, "rate_limit", "rate limit", "too many requests", "quota exceeded", "insufficient_quota", "http 429", "status 429"):
		return "rate limited or quota exceeded"
	case containsAny(lower, "model_not_found", "model not found", "unknown model", "invalid model", "does not have access to model"):
		return "requested model is unavailable"
	case containsAny(lower, "connection refused", "no such host", "network is unreachable", "could not resolve host", "econnrefused", "enotfound", "dial tcp"):
		return "network connection failed"
	}
	return ""
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

type limitedWriter struct {
	w        io.Writer
	left     int
	exceeded bool
	cancel   context.CancelFunc
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		w.exceeded = true
		w.cancel()
		return 0, errors.New("AI provider output limit reached")
	}
	w.left -= len(p)
	return w.w.Write(p)
}
