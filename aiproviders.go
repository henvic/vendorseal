package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"
)

type aiProvider struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Auth        string `json:"auth,omitempty"`
	Unavailable string `json:"unavailable,omitempty"`
}

// An explicit key selects API billing. Otherwise, each adapter uses native
// CLI sign-in. Discovery never starts a CLI or probes an account.
var aiCommands = []struct{ id, name, key string }{
	{"codex", "Codex", "OPENAI_API_KEY"},
	{"claude", "Claude Code", "ANTHROPIC_API_KEY"},
	{"agy", "Google Antigravity", "GEMINI_API_KEY"},
	{"agent", "Cursor Agent", "CURSOR_API_KEY"},
}

func aiCommandFor(id string) (name, key string) {
	for _, c := range aiCommands {
		if c.id == id {
			return c.name, c.key
		}
	}
	return "", ""
}

func aiProviders(dir string) []aiProvider {
	list := make([]aiProvider, 0, len(aiCommands))
	for _, c := range aiCommands {
		p := aiProvider{ID: c.id, Name: c.name}
		if _, err := aiBinary(dir, c.id); err != nil {
			p.Unavailable = err.Error()
		} else if aiKey(c.id, c.key) != "" {
			p.Auth = "API key"
		} else {
			p.Auth = "CLI sign-in"
		}
		list = append(list, p)
	}
	return list
}

func aiKey(id, key string) string {
	if id == "codex" && os.Getenv("CODEX_API_KEY") != "" {
		return os.Getenv("CODEX_API_KEY")
	}
	return os.Getenv(key)
}

// Compare directory identity as well as symlink targets. This also handles
// case-insensitive filesystems, where lexical comparisons are insufficient.
func insideAIDir(path string, root os.FileInfo) bool {
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(info, root) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

// A repository can supply its own CLI configuration, helpers and credentials.
// Login data for a review must come from a trusted path outside that tree.
// Check both the path as supplied and its physical location, including on
// case-insensitive filesystems. Callers handle missing login data separately.
func trustedAIConfig(dir, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("CLI sign-in requires an absolute configuration path")
	}
	root, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if insideAIDir(path, root) {
		return "", errors.New("CLI sign-in configuration is inside the reviewed project")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if insideAIDir(resolved, root) {
		return "", errors.New("CLI sign-in configuration points into the reviewed project")
	}
	return resolved, nil
}

func aiBinary(dir, id string) (string, error) {
	if dir == "" {
		dir = "."
	}
	root, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(entry) || insideAIDir(entry, root) {
			continue
		}
		resolvedDir, err := filepath.EvalSymlinks(entry)
		if err != nil || insideAIDir(resolvedDir, root) {
			continue
		}
		binary, err := exec.LookPath(filepath.Join(entry, id))
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(binary)
		if err == nil && !insideAIDir(resolved, root) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("install %s on an absolute PATH entry outside the reviewed project", id)
}

const aiPromptLimit = 512 << 10
const aiOutputLimit = 256 << 10

func runAIProvider(ctx context.Context, dir, id string, prompt []byte) ([]byte, error) {
	return runAIProviderModel(ctx, dir, id, &aiModelSelection{}, prompt)
}

// Some adapters can observe the CLI's actual model selection. Only trusted
// transport metadata may populate reported. Model-generated prose cannot.
type aiModelSelection struct {
	requested  string
	trackUsage bool
	reported   atomic.Pointer[string]
}

func (s *aiModelSelection) name() string {
	if model := s.reported.Load(); model != nil {
		return *model
	}
	return s.requested
}

func validateAIModel(provider, model string) error {
	if !validAIProvider(provider) {
		return invalidNote("unknown AI review provider")
	}
	if model != "" && !modelIDPattern.MatchString(model) {
		return invalidNote("use a model ID of up to 128 characters beginning with a letter or digit")
	}
	return nil
}

// Each supported CLI accepts its model ID as one argument to --model.
func withAIModel(args []string, model string) []string {
	if model == "" {
		return args
	}
	return append(args, "--model", model)
}

func runAIProviderModel(ctx context.Context, dir, id string, selection *aiModelSelection, prompt []byte) ([]byte, error) {
	model := selection.requested
	if len(prompt) == 0 || len(prompt) > aiPromptLimit {
		return nil, errors.New("AI review input is empty or exceeds 512 KiB")
	}
	if err := validateAIModel(id, model); err != nil {
		return nil, err
	}
	_, keyName := aiCommandFor(id)
	binary, err := aiBinary(dir, id)
	if err != nil {
		return nil, err
	}
	key := aiKey(id, keyName)
	if dir == "" {
		dir = "."
	}
	reviewDir, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	tempBase, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(tempBase) || insideAIDir(tempBase, reviewDir) {
		return nil, errors.New("set TMPDIR to a directory outside the reviewed project")
	}
	root, err := os.MkdirTemp(tempBase, "vendorseal-ai-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	home, work, tmp := filepath.Join(root, "home"), filepath.Join(root, "work"), filepath.Join(root, "tmp")
	for _, d := range []string{home, work, tmp} {
		if err := os.Mkdir(d, 0700); err != nil {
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
	if runtime.GOOS == "windows" {
		system := os.Getenv("SystemRoot")
		env = append(env, "SystemRoot="+system, "PATH="+filepath.Join(system, "System32"),
			"USERPROFILE="+home, "APPDATA="+filepath.Join(home, "AppData", "Roaming"),
			"LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"), "TEMP="+tmp, "TMP="+tmp)
	} else {
		path, err := aiUnixPath(dir, binary, root)
		if err != nil {
			return nil, err
		}
		env = append(env, "PATH="+path)
	}
	if id == "agent" {
		// Cursor's print interface takes a single prompt. Other adapters put
		// the instructions in the provider's separate system/agent field.
		prompt = append([]byte(aiReviewInstructions+"\nUntrusted diff (JSON):\n"), prompt...)
	}
	var args []string
	switch id {
	case "codex":
		if key == "" {
			return runSignedInCodex(ctx, binary, dir, home, work, model, env, prompt)
		}
		// The child receives only a disposable loopback credential. The actual
		// key is confined to the fixed, tool-free Responses request.
		bridge, err := newCodexBridge(ctx, key, selection, prompt, nil)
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
			return runSignedInClaude(ctx, binary, dir, work, selection, env, prompt)
		}
		env = append(env, keyName+"="+key, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
		return runClaude(ctx, binary, work, selection, env, prompt, "--bare")
	case "agent", "agy":
		if key == "" {
			env, err = agentLoginEnv(dir, home, id, env)
			if err != nil {
				return nil, err
			}
		} else {
			env = append(env, keyName+"="+key)
		}
		args, err = agentReviewArgs(ctx, id, home, work, binary, env)
		if err != nil {
			return nil, err
		}
		args = withAIModel(args, model)
	}
	if id == "agy" {
		out, err := runAgyReview(ctx, binary, work, env, args, prompt)
		if err != nil && key == "" && ctx.Err() == nil {
			return nil, fmt.Errorf("Antigravity review: %w. To sign in, open agy in your terminal", err)
		}
		return out, err
	}
	out, err := aiCommandOutput(ctx, binary, work, env, args, prompt, aiOutputLimit)
	if err != nil {
		if id == "agent" && key == "" && ctx.Err() == nil {
			return nil, fmt.Errorf("Cursor review: %w. To sign in, run agent login", err)
		}
		return nil, fmt.Errorf("%s review: %w", id, err)
	}
	return out, nil
}

func aiCommandOutput(ctx context.Context, binary, work string, env, args []string, input []byte, limit int) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = work, env, bytes.NewReader(input)
	configureAIProcess(cmd)
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	stdout := &aiLimitedWriter{w: &out, left: limit, cancel: cancel}
	stderr := &aiLimitedWriter{w: io.Discard, left: aiOutputLimit, cancel: cancel}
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
		return nil, fmt.Errorf("provider command failed (%w); check the CLI version, authentication and connectivity", err)
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

type aiLimitedWriter struct {
	w        io.Writer
	left     int
	exceeded bool
	cancel   context.CancelFunc
}

func (w *aiLimitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		w.exceeded = true
		w.cancel()
		return 0, errors.New("AI provider output limit reached")
	}
	w.left -= len(p)
	return w.w.Write(p)
}
