package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// Codex reads global AGENTS.md and skills from CODEX_HOME even with
// --ignore-user-config. Give it a new home with links only to its file-backed
// login and its refresh lock. The CLI owns credential reads, refreshes and
// locking, including interoperation with an interactive Codex process.
func runSignedInCodex(ctx context.Context, binary, dir, home, work, model string, env []string, prompt []byte) ([]byte, error) {
	const signIn = `use a file-backed Codex login (codex -c 'cli_auth_credentials_store="file"' login) or set OPENAI_API_KEY`
	profile := os.Getenv("CODEX_HOME")
	if profile == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		profile = filepath.Join(userHome, ".codex")
	}
	profile, err := trustedAIConfig(dir, profile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("Codex: " + signIn)
	}
	if err != nil {
		return nil, fmt.Errorf("Codex login directory: %w", err)
	}
	private := filepath.Join(home, ".codex")
	if err := os.Mkdir(private, 0700); err != nil {
		return nil, err
	}
	for _, name := range []string{"auth.json", "auth.lock"} {
		source := filepath.Join(profile, name)
		// The native refresh lock is created lazily. Link to its usual path
		// even when neither the interactive CLI nor vendorseal has refreshed yet.
		info, err := os.Lstat(source)
		if errors.Is(err, fs.ErrNotExist) && name == "auth.json" {
			return nil, errors.New("Codex: " + signIn)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("Codex login file: %w", err)
		}
		if info != nil {
			resolved, err := trustedAIConfig(dir, source)
			if err != nil {
				return nil, fmt.Errorf("Codex login file: %w", err)
			}
			stat, err := os.Stat(resolved)
			if err != nil || !stat.Mode().IsRegular() {
				return nil, fmt.Errorf("Codex login requires a regular %s file", name)
			}
			source = resolved
		}
		if err := os.Symlink(source, filepath.Join(private, name)); err != nil {
			return nil, fmt.Errorf("Codex CLI sign-in needs symbolic link support, or set OPENAI_API_KEY: %w", err)
		}
	}
	instructions := filepath.Join(home, "review-instructions")
	if err := os.WriteFile(instructions, []byte(aiReviewInstructions), 0600); err != nil {
		return nil, err
	}
	env = append(env, "CODEX_HOME="+private)
	args := []string{
		"--strict-config", "--no-daemon", "-a", "never",
		// Use only the code-mode tool surface, then disable its executor.
		// Unknown --enable/--disable flags fail before the review starts.
		"--enable", "code_mode_only", "--disable", "code_mode", "--disable", "shell_tool", "--disable", "unified_exec",
		"--disable", "apps", "--disable", "plugins", "--disable", "hooks", "--disable", "multi_agent", "--disable", "image_generation",
		"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check",
		"-c", `cli_auth_credentials_store="file"`, "-c", `model_instructions_file=` + strconv.Quote(instructions),
		"-c", `default_permissions="vendorseal"`, "-c", `permissions.vendorseal.filesystem={ ":root" = "none" }`,
		"-c", `permissions.vendorseal.network.enabled=false`, "-c", `web_search="disabled"`,
		"-c", `analytics.enabled=false`, "-c", `project_doc_max_bytes=0`, "-c", `include_environment_context=false`,
	}
	args = append(withAIModel(args, model), "-")
	out, err := aiCommandOutput(ctx, binary, work, env, args, prompt, aiOutputLimit)
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("Codex review failed; check the CLI supports the required isolation settings and %s: %w", signIn, err)
	}
	return out, err
}
