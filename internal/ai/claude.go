package ai

import (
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

const claudeSignIn = "sign in with claude auth login or set ANTHROPIC_API_KEY"

// Claude's --bare mode skips its OAuth store. In native mode let the CLI
// own its Keychain/file credentials (including refresh and locking), while
// --safe-mode and --restricted disable user and project customizations. A
// fresh working directory and --no-session-persistence keep the review out
// of the user's conversations. Administrative policies still apply.
func runSignedInClaude(ctx context.Context, cli providerCLI, dir, work string, selection *modelSelection, env []string, prompt []byte) ([]byte, error) {
	env, err := claudeLoginEnv(dir, env)
	if err != nil {
		return nil, err
	}
	out, err := runClaude(ctx, cli, work, selection, env, prompt, "--safe-mode", "--restricted")
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("Claude Code review failed; %s and use a CLI supporting --safe-mode and --restricted: %w", claudeSignIn, err)
	}
	return out, err
}

func claudeLoginEnv(dir string, env []string) ([]string, error) {
	env = append(env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1")
	if token := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"); token != "" {
		// setup-token can provision an unattended login without a profile.
		env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+token)
	} else {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("Claude Code: %s: %w", claudeSignIn, err)
		}
		if _, err := trustedConfig(dir, userHome); err != nil {
			return nil, fmt.Errorf("Claude Code login home: %w", err)
		}
		config := os.Getenv("CLAUDE_CONFIG_DIR")
		if config == "" {
			config = filepath.Join(userHome, ".claude")
		} else {
			// Its spelling is part of the Keychain service identity on macOS.
			env = append(env, "CLAUDE_CONFIG_DIR="+config)
		}
		if _, err := trustedConfig(dir, config); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, errors.New("Claude Code: " + claudeSignIn)
			}
			return nil, fmt.Errorf("Claude Code login directory: %w", err)
		}
		for _, path := range []string{
			filepath.Join(userHome, ".claude.json"), filepath.Join(config, ".claude.json"),
			filepath.Join(config, ".credentials.json"), filepath.Join(config, ".device-keys.json"),
		} {
			if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if _, err := trustedConfig(dir, path); err != nil {
				return nil, fmt.Errorf("Claude Code login file: %w", err)
			}
		}
		env = append(env, "HOME="+userHome)
		if runtime.GOOS == "windows" {
			env = append(env, "USERPROFILE="+userHome)
		}
	}
	return env, nil
}

func runClaude(ctx context.Context, cli providerCLI, work string, selection *modelSelection, env []string, prompt []byte, mode ...string) ([]byte, error) {
	format := "text"
	if selection.trackUsage {
		format = "json"
	}
	args := append(mode, "--print", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--setting-sources", "", "--disable-slash-commands", "--no-session-persistence",
		"--permission-mode", "dontAsk", "--output-format", format, "--system-prompt", reviewInstructions)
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
		return nil, errors.New("Claude Code returned an invalid review result")
	}
	if len(envelope.ModelUsage) == 1 {
		for name, usage := range envelope.ModelUsage {
			if usage.CanonicalModel != "" {
				name = usage.CanonicalModel
			}
			if review.ValidModel(name) {
				selection.reported.Store(&name)
			}
		}
	}
	return []byte(envelope.Result), nil
}
