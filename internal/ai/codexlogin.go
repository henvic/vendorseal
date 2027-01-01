package ai

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// codexSignIn is the remediation hint included in Codex CLI authentication errors.
const codexSignIn = `use a file-backed Codex login (codex -c 'cli_auth_credentials_store="file"' login) or set OPENAI_API_KEY`

// codexReviewArgs returns hardened Codex CLI flags that disable tools, plugins, hooks, network, filesystem access, and user/project config.
func codexReviewArgs() []string {
	return []string{
		"--strict-config", "--no-daemon", "-a", "never",
		// Code-mode-only hides the individual tools. Disabling its executor
		// also removes the remaining code-mode tool.
		"--enable", "code_mode_only", "--disable", "code_mode", "--disable", "shell_tool", "--disable", "unified_exec",
		"--disable", "apps", "--disable", "plugins", "--disable", "hooks", "--disable", "multi_agent", "--disable", "image_generation",
		"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check",
		"-c", `default_permissions="vendorseal"`, "-c", `permissions.vendorseal.filesystem={ ":root" = "none" }`,
		"-c", `permissions.vendorseal.network.enabled=false`, "-c", `web_search="disabled"`,
		"-c", `analytics.enabled=false`, "-c", `project_doc_max_bytes=0`, "-c", `include_environment_context=false`,
	}
}

// runSignedInCodex executes a non-interactive Codex CLI review in an isolated CODEX_HOME linked to the user's file-backed login.
func runSignedInCodex(ctx context.Context, cfg Env, cli providerCLI, dir, home, work, model string, env []string, prompt []byte) ([]byte, error) {
	if err := linkCodexLogin(cfg, dir, home); err != nil {
		return nil, err
	}
	private := filepath.Join(home, ".codex")
	instructions := filepath.Join(home, "review-instructions")
	if err := os.WriteFile(instructions, []byte(reviewInstructions), 0600); err != nil {
		return nil, err
	}
	env = append(env, "CODEX_HOME="+private)
	args := append(codexReviewArgs(),
		"-c", `cli_auth_credentials_store="file"`, "-c", `model_instructions_file=`+strconv.Quote(instructions),
	)
	args = append(withModel(args, model), "-")
	reportRequest(ctx, len(prompt))
	out, err := commandOutput(ctx, cli, work, env, args, prompt, outputLimit)
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("codex review failed; check the CLI supports the required isolation settings and %s: %w", codexSignIn, err)
	}
	return out, err
}

// linkCodexLogin creates an isolated CODEX_HOME under home with symlinks only
// to the user's file-backed auth.json and auth.lock validated outside dir.
// Codex reads global AGENTS.md and skills from CODEX_HOME even with
// --ignore-user-config, so linking only the credential files isolates reviews
// while letting the CLI own credential reads, refreshes, and locking alongside
// any interactive Codex process.
func linkCodexLogin(cfg Env, dir, home string) error {
	profile := cfg.CodexHome
	if profile == "" {
		userHome, err := cfg.homeDir()
		if err != nil {
			return err
		}
		profile = filepath.Join(userHome, ".codex")
	}
	profile, err := trustedConfig(dir, profile)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("codex: " + codexSignIn)
	}
	if err != nil {
		return fmt.Errorf("codex login directory: %w", err)
	}
	private := filepath.Join(home, ".codex")
	if err := os.Mkdir(private, 0700); err != nil {
		return err
	}
	for _, name := range []string{"auth.json", "auth.lock"} {
		source := filepath.Join(profile, name)
		// The native refresh lock is created lazily. Link to its usual path
		// even when neither the interactive CLI nor vendorseal has refreshed yet.
		info, err := os.Lstat(source)
		if errors.Is(err, fs.ErrNotExist) && name == "auth.json" {
			return errors.New("codex: " + codexSignIn)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("codex login file: %w", err)
		}
		if info != nil {
			resolved, err := trustedConfig(dir, source)
			if err != nil {
				return fmt.Errorf("codex login file: %w", err)
			}
			stat, err := os.Stat(resolved)
			if err != nil || !stat.Mode().IsRegular() {
				return fmt.Errorf("codex login requires a regular %s file", name)
			}
			source = resolved
		}
		if err := os.Symlink(source, filepath.Join(private, name)); err != nil {
			return fmt.Errorf("codex CLI sign-in needs symbolic link support, or set OPENAI_API_KEY: %w", err)
		}
	}
	return nil
}
