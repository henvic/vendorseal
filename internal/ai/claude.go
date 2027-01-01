package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/henvic/vendorseal/internal/review"
)

// claudeProvider adapts Claude Code CLI and direct Anthropic API-key reviews.
type claudeProvider struct{}

// Compile-time checks that claudeProvider implements cliProvider and directReviewer.
var (
	_ cliProvider    = claudeProvider{}
	_ directReviewer = claudeProvider{}
)

// id returns the canonical provider ID and CLI binary name for Claude Code.
func (claudeProvider) id() string { return "claude" }

// name returns the display name of the Claude Code provider.
func (claudeProvider) name() string { return "Claude Code" }

// apiKey returns AnthropicAPIKey from env, if set.
func (claudeProvider) apiKey(env Env) string { return env.AnthropicAPIKey }

// cliAuthWarning returns the warning shown when Claude Code runs via CLI login or CLAUDE_CODE_OAUTH_TOKEN.
func (claudeProvider) cliAuthWarning(env Env) string {
	if env.ClaudeOAuthToken != "" {
		return "running via Claude Code CLI with CLAUDE_CODE_OAUTH_TOKEN; your plan's usage limits and terms apply—use ANTHROPIC_API_KEY for CI and automated reviews"
	}
	return "running via Claude Code CLI; your plan's usage limits and terms apply—use ANTHROPIC_API_KEY for CI and automated reviews"
}

// apiOnlyError reports that API-only mode requires ANTHROPIC_API_KEY.
func (claudeProvider) apiOnlyError() error {
	return errors.New("claude requires ANTHROPIC_API_KEY in API-only mode (pass --allow-cli to run via CLI)")
}

// listModels returns selectable models from the Anthropic API when ANTHROPIC_API_KEY is set, or via a Claude Code CLI initialize handshake.
func (p claudeProvider) listModels(ctx context.Context, client *Client, dir string) ([]Model, error) {
	if key := p.apiKey(client.env()); key != "" {
		return directAnthropicModels(ctx, client.httpClient(), key)
	}
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	env, err := claudeLoginEnv(client.env(), dir, ws.env)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--safe-mode", "--restricted",
		"--print", "--verbose", "--no-session-persistence", "--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "",
		"--input-format", "stream-json", "--output-format", "stream-json",
	}
	input := []byte(`{"type":"control_request","request_id":"models","request":{"subtype":"initialize"}}` + "\n")
	out, err := commandOutput(ctx, ws.cli, ws.work, env, args, input, 8<<20)
	if err != nil {
		return nil, err
	}
	return p.parseModels(out, false)
}

// parseModels extracts selectable models from a Claude Code CLI stream-json initialize response.
func (claudeProvider) parseModels(out []byte, _ bool) ([]Model, error) {
	var mc modelCollector
	for line := range bytes.SplitSeq(out, []byte("\n")) {
		var msg struct {
			Type     string
			Response struct {
				ID       string `json:"request_id"`
				Subtype  string
				Response struct {
					Models []struct{ Value, DisplayName string }
				}
			}
		}
		if json.Unmarshal(line, &msg) == nil && msg.Type == "control_response" && msg.Response.ID == "models" && msg.Response.Subtype == "success" {
			for _, m := range msg.Response.Response.Models {
				mc.add(m.Value, m.DisplayName)
			}
		}
	}
	return mc.result()
}

// runDirectReview sends an API-key review directly to the Anthropic Messages API.
func (claudeProvider) runDirectReview(ctx context.Context, client *Client, key string, selection *modelSelection, prompt []byte) ([]byte, error) {
	return runDirectAnthropic(ctx, key, selection, prompt, client.transport())
}

// runCLIReview executes a signed-in Claude Code CLI review in an isolated workspace.
func (p claudeProvider) runCLIReview(ctx context.Context, client *Client, dir string, selection *modelSelection, prompt []byte) ([]byte, error) {
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	return runSignedInClaude(ctx, client.env(), ws.cli, dir, ws.work, selection, ws.env, prompt)
}

// claudeSignIn is the remediation hint included in Claude authentication errors.
const claudeSignIn = "sign in with claude auth login or set ANTHROPIC_API_KEY"

// runSignedInClaude runs a Claude Code CLI review using the user's signed-in
// credentials with --safe-mode and --restricted isolation enabled.
// Claude's --bare mode skips its OAuth store; in native mode the CLI owns its
// Keychain/file credentials (including refresh and locking), while a fresh
// working directory and --no-session-persistence keep reviews out of user
// conversations. Administrative policies still apply.
func runSignedInClaude(ctx context.Context, cfg Env, cli providerCLI, dir, work string, selection *modelSelection, env []string, prompt []byte) ([]byte, error) {
	env, err := claudeLoginEnv(cfg, dir, env)
	if err != nil {
		return nil, err
	}
	out, err := runClaude(ctx, cli, work, selection, env, prompt, "--safe-mode", "--restricted")
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("claude review failed; %s and use a CLI supporting --safe-mode and --restricted: %w", claudeSignIn, err)
	}
	return out, err
}

// claudeLoginEnv prepares env for signed-in Claude Code CLI access after validating that credential paths lie outside dir.
func claudeLoginEnv(cfg Env, dir string, env []string) ([]string, error) {
	env = append(env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1")
	if token := cfg.ClaudeOAuthToken; token != "" {
		// setup-token can provision an unattended login without a profile.
		env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+token)
	} else {
		userHome, err := cfg.homeDir()
		if err != nil {
			return nil, fmt.Errorf("claude: %s: %w", claudeSignIn, err)
		}
		if _, err := trustedConfig(dir, userHome); err != nil {
			return nil, fmt.Errorf("claude login home: %w", err)
		}
		config := cfg.ClaudeConfigDir
		if config == "" {
			config = filepath.Join(userHome, ".claude")
		} else {
			// Its spelling is part of the Keychain service identity on macOS.
			env = append(env, "CLAUDE_CONFIG_DIR="+config)
		}
		if _, err := trustedConfig(dir, config); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, errors.New("claude: " + claudeSignIn)
			}
			return nil, fmt.Errorf("claude login directory: %w", err)
		}
		for _, path := range []string{
			filepath.Join(userHome, ".claude.json"), filepath.Join(config, ".claude.json"),
			filepath.Join(config, ".credentials.json"), filepath.Join(config, ".device-keys.json"),
		} {
			if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if _, err := trustedConfig(dir, path); err != nil {
				return nil, fmt.Errorf("claude login file: %w", err)
			}
		}
		env = append(env, "HOME="+userHome)
		if runtime.GOOS == "windows" {
			env = append(env, "USERPROFILE="+userHome)
		}
	}
	return env, nil
}

// runClaude runs a restricted non-interactive Claude Code CLI review and optionally extracts model usage from its JSON result envelope.
func runClaude(ctx context.Context, cli providerCLI, work string, selection *modelSelection, env []string, prompt []byte, mode ...string) ([]byte, error) {
	format := "text"
	if selection.trackUsage {
		format = "json"
	}
	args := append(mode, "--print", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--setting-sources", "", "--disable-slash-commands", "--no-session-persistence",
		"--permission-mode", "dontAsk", "--output-format", format, "--system-prompt", reviewInstructions)
	reportRequest(ctx, len(prompt))
	out, err := commandOutput(ctx, cli, work, env, withModel(args, selection.requested), prompt, outputLimit)
	if err != nil || !selection.trackUsage {
		return out, err
	}
	// result contains the model's untrusted text. modelUsage is transport
	// metadata from the CLI. Multiple models cannot be attributed per finding.
	var envelope struct {
		Type, Subtype, Result string
		IsError               bool                                       `json:"is_error"`
		ModelUsage            map[string]struct{ CanonicalModel string } `json:"modelUsage"`
	}
	if json.Unmarshal(out, &envelope) != nil || envelope.Type != "result" || envelope.Subtype != "success" || envelope.IsError {
		return nil, errors.New("claude returned an invalid review result")
	}
	if len(envelope.ModelUsage) == 1 {
		for name, usage := range envelope.ModelUsage {
			if usage.CanonicalModel != "" {
				name = usage.CanonicalModel
			}
			if review.ValidModel(name) {
				selection.reported = name
			}
		}
	}
	return []byte(envelope.Result), nil
}
