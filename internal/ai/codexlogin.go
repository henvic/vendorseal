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

// Codex reads global AGENTS.md and skills from CODEX_HOME even with
// --ignore-user-config. Give it a new home with links only to its file-backed
// login and its refresh lock. The CLI owns credential reads, refreshes and
// locking, including interoperation with an interactive Codex process.
const codexSignIn = `use a file-backed Codex login (codex -c 'cli_auth_credentials_store="file"' login) or set OPENAI_API_KEY`

func runSignedInCodex(ctx context.Context, cli providerCLI, dir, home, work, model string, env []string, prompt []byte) ([]byte, error) {
	if err := linkCodexLogin(dir, home); err != nil {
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
	out, err := commandOutput(ctx, cli, work, env, args, prompt, outputLimit)
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("Codex review failed; check the CLI supports the required isolation settings and %s: %w", codexSignIn, err)
	}
	return out, err
}

func linkCodexLogin(dir, home string) error {
	profile := os.Getenv("CODEX_HOME")
	if profile == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		profile = filepath.Join(userHome, ".codex")
	}
	profile, err := trustedConfig(dir, profile)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("Codex: " + codexSignIn)
	}
	if err != nil {
		return fmt.Errorf("Codex login directory: %w", err)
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
			return errors.New("Codex: " + codexSignIn)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("Codex login file: %w", err)
		}
		if info != nil {
			resolved, err := trustedConfig(dir, source)
			if err != nil {
				return fmt.Errorf("Codex login file: %w", err)
			}
			stat, err := os.Stat(resolved)
			if err != nil || !stat.Mode().IsRegular() {
				return fmt.Errorf("Codex login requires a regular %s file", name)
			}
			source = resolved
		}
		if err := os.Symlink(source, filepath.Join(private, name)); err != nil {
			return fmt.Errorf("Codex CLI sign-in needs symbolic link support, or set OPENAI_API_KEY: %w", err)
		}
	}
	return nil
}
