package ai

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/tool"
)

// Provider describes a supported reviewer and its locally detected authentication mode.
type Provider struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Auth          string `json:"auth,omitempty"`
	RequiresModel bool   `json:"requiresModel,omitempty"`
	AutoDiscover  bool   `json:"autoDiscover,omitempty"`
	Unavailable   string `json:"unavailable,omitempty"`
}

// Env holds the process environment values and OS directories used for AI
// provider discovery, API-key authentication, and isolated CLI execution.
type Env struct {
	Path                     string // PATH value used to locate provider CLIs outside the worktree
	LocalURL                 string // VENDORSEAL_LOCAL_URL
	LocalAPIKey              string // VENDORSEAL_LOCAL_API_KEY (optional)
	OpenAIAPIKey             string // OPENAI_API_KEY
	CodexAPIKey              string // CODEX_API_KEY (takes precedence over OpenAIAPIKey)
	CodexHome                string // CODEX_HOME
	AnthropicAPIKey          string // ANTHROPIC_API_KEY
	ClaudeOAuthToken         string // CLAUDE_CODE_OAUTH_TOKEN
	ClaudeConfigDir          string // CLAUDE_CONFIG_DIR
	GeminiAPIKey             string // GEMINI_API_KEY
	CursorAPIKey             string // CURSOR_API_KEY
	AgentCredentialStore     string // AGENT_CLI_CREDENTIAL_STORE
	AgyForceFileTokenStorage string // AGY_CLI_FORCE_FILE_TOKEN_STORAGE
	DBusSessionBusAddress    string // DBUS_SESSION_BUS_ADDRESS
	XDGRuntimeDir            string // XDG_RUNTIME_DIR
	HomeDir                  string // OS user home directory for native CLI sign-in
	ConfigDir                string // OS user config directory for native CLI sign-in
	TempDir                  string // parent directory for isolated CLI workspaces
}

// homeDir returns e.HomeDir, or an error when unset.
func (e Env) homeDir() (string, error) {
	if e.HomeDir == "" {
		return "", errors.New("user home directory is not set")
	}
	return e.HomeDir, nil
}

// configDir returns e.ConfigDir, or an error when unset.
func (e Env) configDir() (string, error) {
	if e.ConfigDir == "" {
		return "", errors.New("user config directory is not set")
	}
	return e.ConfigDir, nil
}

// Client discovers AI models and executes dependency reviews.
type Client struct {
	// Env supplies provider API keys, PATH, and user directories.
	Env Env

	// LocalOnly restricts provider discovery and reviews to loopback servers.
	LocalOnly bool

	// Transport overrides the HTTP transport for direct API requests.
	Transport http.RoundTripper

	// BundledModelsTimeout bounds Codex's local bundled-catalog probe before
	// falling back to the direct OpenAI model catalog. Zero defaults to 3s.
	BundledModelsTimeout time.Duration
}

// env returns c.Env, or a zero Env when c is nil.
func (c *Client) env() Env {
	if c == nil {
		return Env{}
	}
	return c.Env
}

// searchPath filters PATH against dir's worktree using c.Env.Path.
func (c *Client) searchPath(dir string) tool.Path {
	return tool.SearchPath(dir, c.env().Path)
}

// transport returns the configured HTTP RoundTripper, or nil when c is nil or unset.
func (c *Client) transport() http.RoundTripper {
	if c == nil {
		return nil
	}
	return c.Transport
}

// httpClient returns an HTTP client configured with c's transport for direct API requests.
func (c *Client) httpClient() *http.Client {
	return directHTTPClient(c.transport())
}

// bundledModelsTimeout returns the timeout for Codex's local bundled model probe, defaulting to 3s.
func (c *Client) bundledModelsTimeout() time.Duration {
	if c != nil && c.BundledModelsTimeout > 0 {
		return c.BundledModelsTimeout
	}
	return 3 * time.Second
}

// provider describes model discovery for a supported AI reviewer.
type provider interface {
	id() string
	name() string
	apiKey(env Env) string
	listModels(ctx context.Context, client *Client, dir string) ([]Model, error)
	parseModels(out []byte, apiKey bool) ([]Model, error)
}

// cliProvider can run reviews via an installed CLI.
type cliProvider interface {
	provider
	cliAuthWarning(env Env) string
	apiOnlyError() error
	runCLIReview(ctx context.Context, client *Client, dir string, selection *modelSelection, prompt []byte) ([]byte, error)
}

// directReviewer can run reviews via a provider API without invoking a CLI.
type directReviewer interface {
	runDirectReview(ctx context.Context, client *Client, key string, selection *modelSelection, prompt []byte) ([]byte, error)
}

// isDirectAPI reports whether p supports direct API reviews.
func isDirectAPI(p provider) bool {
	_, ok := p.(directReviewer)
	return ok
}

// allProviders lists the supported AI review provider adapters in discovery order.
// Discovery never starts a CLI or probes an account.
var allProviders = [...]provider{
	codexProvider{},
	claudeProvider{},
	agyProvider{},
	cursorProvider{},
	localProvider{providerID: "local", label: "Local"},
	localProvider{providerID: "ollama", label: "Ollama", baseURL: DefaultLocalURL, catalog: "/api/tags", ollama: true},
	localProvider{providerID: "lmstudio", label: "LM Studio", baseURL: "http://127.0.0.1:1234/v1", catalog: "/api/v1/models"},
}

// provider restricts both catalog and review requests in local-only sessions.
func (c *Client) provider(id string) (provider, bool) {
	// The default local endpoint is Ollama. Apply the same catalog checks and
	// context controls when VENDORSEAL_LOCAL_URL is omitted or explicitly
	// points to an equivalent local Ollama endpoint.
	if id == "local" {
		raw := c.env().LocalURL
		if raw == "" {
			id = "ollama"
		} else if isOllamaURL(raw) {
			return localProvider{providerID: "local", label: "Local", catalog: "/api/tags", ollama: true}, true
		}
	}
	p, ok := lookupProviderAdapter(id)
	if _, local := p.(localProvider); c != nil && c.LocalOnly && !local {
		return nil, false
	}
	return p, ok
}

// lookupProviderAdapter canonicalizes id and returns its matching provider adapter.
func lookupProviderAdapter(id string) (provider, bool) {
	id = CanonicalProvider(id)
	for _, p := range allProviders {
		if p.id() == id {
			return p, true
		}
	}
	return nil, false
}

// CanonicalProvider maps provider aliases (openai, anthropic, gemini) to their
// canonical Vendorseal provider IDs (codex, claude, agy).
func CanonicalProvider(id string) string {
	switch id {
	case "openai":
		return "codex"
	case "anthropic":
		return "claude"
	case "gemini":
		return "agy"
	default:
		return id
	}
}

// CLIAuthWarning returns a non-empty warning when provider will run via a local
// CLI without an API key (or with CLAUDE_CODE_OAUTH_TOKEN), using c.Env.
func (c *Client) CLIAuthWarning(id string) string {
	env := c.env()
	p, _ := c.provider(id)
	cli, ok := p.(cliProvider)
	if !ok || cli.apiKey(env) != "" {
		return ""
	}
	return cli.cliAuthWarning(env)
}

// ProviderName returns the display name for a known provider ID, or id itself.
func ProviderName(id string) string {
	if p, ok := lookupProviderAdapter(id); ok {
		return p.name()
	}
	return id
}

// Providers lists configured reviewers and local discovery candidates without
// starting a CLI or contacting a server. The picker probes candidates via Models.
func (c *Client) Providers(dir string) []Provider {
	env := c.env()
	localOnly := c != nil && c.LocalOnly
	var tools tool.Path
	if !localOnly {
		tools = c.searchPath(dir)
	}
	list := make([]Provider, 0, len(allProviders))
	for _, adapter := range allProviders {
		if local, ok := adapter.(localProvider); ok {
			if local.autoDiscover() || env.LocalURL != "" {
				list = append(list, local.info(env))
			}
			continue
		}
		if localOnly {
			continue
		}
		p := Provider{ID: adapter.id(), Name: adapter.name()}
		key := adapter.apiKey(env)
		direct := isDirectAPI(adapter)
		if _, err := lookupProvider(tools, adapter.id()); err != nil {
			if direct && key != "" {
				p.Auth = "API key"
				p.RequiresModel = true
			} else {
				p.Unavailable = err.Error()
			}
		} else if key != "" {
			p.Auth = "API key"
			p.RequiresModel = direct
		} else {
			p.Auth = "CLI sign-in"
		}
		list = append(list, p)
	}
	return list
}

// trustedConfig resolves path and ensures both its lexical and physical
// locations lie outside the reviewed repository containing dir.
// A repository can supply its own CLI configuration, helpers, and credentials,
// so review login data must come from outside that tree, including on
// case-insensitive filesystems. Callers handle missing login data separately.
func trustedConfig(dir, path string) (string, error) {
	_, root, err := tool.Boundary(dir)
	if err != nil {
		return "", err
	}
	return tool.ResolveOutside(path, root)
}

// promptLimit is the maximum review prompt size accepted by a provider invocation (512 KiB).
const promptLimit = 512 << 10

// outputLimit is the maximum review output size accepted from a provider invocation (256 KiB).
const outputLimit = 256 << 10

// modelSelection carries per-request model options and records the provider's
// reported model name. Only trusted transport metadata may populate reported;
// model-generated prose cannot.
type modelSelection struct {
	requested  string
	apiOnly    bool
	trackUsage bool
	batchPaths []string // non-empty for multi-file batches
	anchors    []string // exact line references available in a local excerpt
	reported   string
}

// name returns the provider-reported model ID if available, falling back to the requested model.
func (s *modelSelection) name() string {
	return cmp.Or(s.reported, s.requested)
}

// validateModel checks the provider and requested model before a review.
func validateModel(id, model string) error {
	p, ok := lookupProviderAdapter(id)
	if !ok {
		return InputError("unknown AI review provider")
	}
	if model != "" && !review.ValidModel(model) {
		return InputError("use a model ID of up to 128 characters beginning with a letter or digit")
	}
	if _, local := p.(localProvider); local && !localModel(model) {
		return InputError("choose a locally hosted model ID")
	}
	return nil
}

// withModel appends --model and model to args when model is non-empty.
// Each supported CLI accepts its model ID as one argument to --model.
func withModel(args []string, model string) []string {
	if model == "" {
		return args
	}
	return append(args, "--model", model)
}

// providerWorkspace holds an isolated temporary home, working directory, environment, and resolved CLI for a provider run.
type providerWorkspace struct {
	cli                   providerCLI
	root, home, work, key string
	env                   []string
}

// openProviderWorkspace resolves adapter's CLI and creates an isolated temporary workspace outside the reviewed repository containing dir.
func openProviderWorkspace(client *Client, dir string, adapter cliProvider) (*providerWorkspace, error) {
	cfg := client.env()
	tools := client.searchPath(dir)
	cli, err := lookupProvider(tools, adapter.id())
	if err != nil {
		return nil, err
	}
	key := adapter.apiKey(cfg)
	tempBase, err := tools.Resolve(cfg.TempDir)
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

// runProviderModel validates the prompt and dispatches the review to a direct API or CLI.
func (c *Client) runProviderModel(ctx context.Context, dir, id string, selection *modelSelection, prompt []byte) ([]byte, error) {
	if len(prompt) == 0 || len(prompt) > promptLimit {
		return nil, errors.New("AI review input is empty or exceeds 512 KiB")
	}
	if err := validateModel(id, selection.requested); err != nil {
		return nil, err
	}
	adapter, ok := c.provider(id)
	if !ok {
		return nil, InputError("unknown AI review provider")
	}
	cli, hasCLI := adapter.(cliProvider)
	key := adapter.apiKey(c.env())
	if direct, ok := adapter.(directReviewer); ok && (!hasCLI || key != "") {
		return direct.runDirectReview(ctx, c, key, selection, prompt)
	}
	if !hasCLI {
		return nil, InputError("unsupported AI review provider")
	}
	if selection.apiOnly {
		return nil, cli.apiOnlyError()
	}
	return cli.runCLIReview(ctx, c, dir, selection, prompt)
}

// providerCLI identifies a resolved provider executable and optional Windows npm shim alias and script.
type providerCLI struct {
	path   string
	argv0  string // name used by a Windows npm executable alias
	script string
}

// command constructs an *exec.Cmd for cli, prepending any unwrapped npm script and preserving argv0.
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

// commandOutput executes cli with bounded stdout and stderr buffers, returning trimmed stdout or a sanitized error.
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

// maxStderrSample caps the prefix of CLI stderr retained for error classification (16 KiB).
const maxStderrSample = 16 << 10

// sampleBuffer retains up to maxStderrSample bytes written to it and discards the rest.
type sampleBuffer struct {
	buf bytes.Buffer
}

// Write appends bytes to the sample buffer until maxStderrSample is reached, always reporting len(p) written.
func (s *sampleBuffer) Write(p []byte) (int, error) {
	if remain := maxStderrSample - s.buf.Len(); remain > 0 {
		s.buf.Write(p[:min(len(p), remain)])
	}
	return len(p), nil
}

// authDiagnostic is the sanitized error message returned for provider authentication and authorization failures.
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

// containsAny reports whether s contains any of the substrings in subs.
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// limitedWriter wraps an io.Writer with a byte budget and cancels the command context if exceeded.
type limitedWriter struct {
	w        io.Writer
	left     int
	exceeded bool
	cancel   context.CancelFunc
}

// Write forwards p to the underlying writer if it fits within the remaining budget, or cancels execution and returns an error.
func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		w.exceeded = true
		w.cancel()
		return 0, errors.New("AI provider output limit reached")
	}
	w.left -= len(p)
	return w.w.Write(p)
}
