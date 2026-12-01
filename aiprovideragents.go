package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Antigravity's custom main agent inherits no local tools or customizations.
// send_message is the always-present way for an agent to return its reply.
// https://antigravity.google/docs/build-plugins/
const agyProfile = `---
name: vendorseal-review
description: Review a supplied dependency diff for security regressions.
mainAgent: true
subagent: false
tools: [send_message]
inheritMcp: false
inheritCustomizations: false
commandExecutionPolicy: "off"
---
# System Prompt
` + aiReviewInstructions

const agyPermissions = `"permissions":{"deny":["command(*)","unsandboxed(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}`

// Exit code 2 blocks the call. failClosed also blocks if the shell cannot
// run the hook. An omitted matcher applies to every tool, including MCP.
// https://cursor.com/docs/agent/hooks
const cursorHooks = `{"version":1,"hooks":{"preToolUse":[{"command":"exit 2","failClosed":true}]}}`

// Keep the generated home (settings, hooks, plugins and history) private.
// The CLI owns its native credential store and any token refresh. Cursor's
// FileCredentialManager and agy's cliFileTokenStorage update their dedicated
// token files in place. Linking just that file preserves those updates without
// exposing the rest of the user's profile or copying a rotating refresh token.
func agentLoginEnv(dir, home, id string, env []string) ([]string, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	switch id {
	case "agent":
		store := os.Getenv("AGENT_CLI_CREDENTIAL_STORE")
		if store == "memory" {
			return nil, errors.New("Cursor's in-memory login cannot be shared with a new CLI process; use a persistent agent login or set CURSOR_API_KEY")
		}
		// On macOS the default store is the user's Keychain, independent of
		// HOME. An explicitly selected file store uses ~/.cursor/auth.json.
		var source, dest string
		switch runtime.GOOS {
		case "darwin":
			if store != "file" {
				return env, nil
			}
			source = filepath.Join(userHome, ".cursor", "auth.json")
			dest = filepath.Join(home, ".cursor", "auth.json")
		default:
			config, err := os.UserConfigDir()
			if err != nil {
				return nil, err
			}
			if runtime.GOOS == "windows" {
				source = filepath.Join(config, "Cursor", "auth.json")
				dest = filepath.Join(home, "AppData", "Roaming", "Cursor", "auth.json")
			} else {
				source = filepath.Join(config, "cursor", "auth.json")
				dest = filepath.Join(home, ".config", "cursor", "auth.json")
			}
		}
		if err := linkAgentLogin(dir, source, dest); err != nil {
			return nil, fmt.Errorf("Cursor CLI sign-in: run agent login or set CURSOR_API_KEY: %w", err)
		}
		return append(env, "AGENT_CLI_CREDENTIAL_STORE=file"), nil
	case "agy":
		// agy uses the platform keyring, with a separate token file when
		// the keyring is unavailable. Neither requires user settings.json.
		const rel = ".gemini/antigravity-cli/antigravity-oauth-token"
		src := filepath.Join(userHome, filepath.FromSlash(rel))
		dst := filepath.Join(home, filepath.FromSlash(rel))
		err := linkAgentLogin(dir, src, dst)
		forced := strings.TrimSpace(os.Getenv("AGY_CLI_FORCE_FILE_TOKEN_STORAGE"))
		forceFile := forced == "1" || strings.EqualFold(forced, "true")
		if err != nil && (forceFile || !errors.Is(err, os.ErrNotExist)) {
			return nil, fmt.Errorf("Antigravity CLI sign-in: sign in with agy or set GEMINI_API_KEY: %w", err)
		}
		if forceFile {
			return append(env, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true"), nil
		}
		if runtime.GOOS == "linux" {
			// Secret Service uses the desktop session bus. Forward a local
			// socket outside the project. Ignore extra transport options and
			// alternative bus addresses (including remote and autolaunch).
			addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
			if encoded, ok := strings.CutPrefix(addr, "unix:path="); ok {
				encoded, _, _ = strings.Cut(encoded, ",")
				if path, err := url.PathUnescape(encoded); err == nil && !strings.Contains(encoded, ";") {
					if _, err := trustedAIConfig(dir, path); err == nil {
						env = append(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+encoded)
					}
				}
			} else if strings.HasPrefix(addr, "unix:abstract=") && !strings.ContainsAny(addr, ",;") {
				env = append(env, "DBUS_SESSION_BUS_ADDRESS="+addr)
			}
		}
		return env, nil
	default:
		return nil, errors.New("unknown AI review provider")
	}
}

func linkAgentLogin(dir, source, dest string) error {
	path, err := trustedAIConfig(dir, source)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("CLI login path must be a regular file")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	if err := os.Symlink(path, dest); err != nil {
		if runtime.GOOS == "windows" {
			// File hard links work without the symlink privilege on NTFS.
			return os.Link(path, dest)
		}
		return err
	}
	return nil
}

func agentReviewArgs(ctx context.Context, id, home, work, binary string, env []string) ([]string, error) {
	raw, err := aiCommandOutput(ctx, binary, work, env, []string{"--version"}, nil, 1024)
	if err != nil {
		return nil, err
	}
	// agy uses its signed-in Antigravity backend by default. Only select the
	// Gemini API backend when the caller supplied that credential to the child.
	geminiKey := slices.ContainsFunc(env, func(v string) bool { return strings.HasPrefix(v, "GEMINI_API_KEY=") })
	return configureReviewAgent(id, home, strings.TrimSpace(string(raw)), geminiKey)
}

func configureReviewAgent(id, home, v string, geminiKey bool) ([]string, error) {
	switch id {
	case "agent":
		date, build, ok := strings.Cut(v, "-")
		if _, err := time.Parse("2006.01.02", date); err != nil || !ok || build == "" || date < "2026.11.13" {
			return nil, errors.New("Cursor Agent 2026.11.13 or later is required for tool restrictions")
		}
		if err := writeReviewConfig(home, ".cursor/hooks.json", cursorHooks); err != nil {
			return nil, err
		}
		// The CLI maps this explicit oneof allowlist to its request's tool
		// filter. The sole allowed operation reads an empty, fresh session's
		// task list. The local preToolUse hook independently denies the call.
		return []string{"--print", "--output-format", "text", "--mode", "ask", "--sandbox", "enabled", "--trust", "--allowed-tools", "read_todos_tool_call", "--disable-indexing", "--disable-codebase-ref", "--exclude-workspace-context"}, nil
	case "agy":
		var parts [3]int
		_, err := fmt.Sscanf(v, "%d.%d.%d", &parts[0], &parts[1], &parts[2])
		if err != nil || v != fmt.Sprintf("%d.%d.%d", parts[0], parts[1], parts[2]) || slices.Compare(parts[:], []int{1, 5, 20}) < 0 {
			return nil, errors.New("Antigravity CLI 1.5.20 or later is required for tool restrictions")
		}
		if err := writeReviewConfig(home, ".gemini/config/agents/vendorseal-review.md", agyProfile); err != nil {
			return nil, err
		}
		settings := "{" + agyPermissions + "}"
		if geminiKey {
			settings = `{"modelProvider":"gemini",` + agyPermissions + "}"
		}
		if err := writeReviewConfig(home, ".gemini/antigravity-cli/settings.json", settings); err != nil {
			return nil, err
		}
		return []string{"--agent", "vendorseal-review", "--disable-slash-commands", "--sandbox", "--input-format", "stream-json", "--output-format", "stream-json"}, nil
	default:
		return nil, errors.New("unknown AI review provider")
	}
}

func writeReviewConfig(home, rel, content string) error {
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0600)
}

// One NDJSON user message, including any embedded line breaks, followed by
// EOF ends a single headless turn. https://antigravity.google/docs/cli/headless/
func agyReviewInput(prompt []byte) []byte {
	input, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": string(prompt)}})
	return append(input, '\n')
}

// agy emits init before reading the first prompt. Check the actual session
// agent before disclosing the diff. init.tools describes agy's global catalog;
// its Gemini request applies the profile's allowlist and adds manage_task for
// bookkeeping inside the isolated session.
func runAgyReview(ctx context.Context, binary, work string, env, args []string, prompt []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, aiReviewTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	configureAIProcess(cmd)
	cmd.Dir, cmd.Env, cmd.WaitDelay = work, env, time.Second
	stderr := &aiLimitedWriter{w: io.Discard, left: aiOutputLimit, cancel: cancel}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Close both pipes on cancellation even if a descendant retained one.
	stop := context.AfterFunc(ctx, func() {
		stdin.Close()
		stdout.Close()
	})
	defer stop()
	limited := &io.LimitedReader{R: stdout, N: (2 << 20) + 1}
	stream := bufio.NewReader(limited)
	response, err := readAgyReview(stream, stdin, prompt)
	ctxErr := ctx.Err()
	if limited.N == 0 {
		err = errors.New("Antigravity exceeded its output limit")
	}
	if err != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if stderr.exceeded {
		return nil, errors.New("Antigravity exceeded its output limit")
	}
	if ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if waitErr != nil {
		return nil, errors.New("Antigravity review failed; check the CLI version, authentication and connectivity")
	}
	return response, nil
}

func readAgyReview(stream *bufio.Reader, stdin io.WriteCloser, prompt []byte) ([]byte, error) {
	line, err := stream.ReadBytes('\n')
	if err != nil {
		return nil, errors.New("Antigravity did not initialize a restricted review session")
	}
	var init struct {
		Event string
		Init  struct{ Agent string }
	}
	if json.Unmarshal(line, &init) != nil || init.Event != "init" || init.Init.Agent != "vendorseal-review" {
		return nil, errors.New("Antigravity did not select the restricted review agent")
	}
	if _, err := stdin.Write(agyReviewInput(prompt)); err != nil {
		return nil, err
	}
	if err := stdin.Close(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(stream)
	if err != nil {
		return nil, err
	}
	return agyReviewOutput(data)
}

func agyReviewOutput(data []byte) ([]byte, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("Antigravity returned invalid UTF-8")
	}
	var response []byte
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var event struct {
			Event  string
			Result struct{ Status, Response string }
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return nil, errors.New("Antigravity returned invalid stream output")
		}
		if event.Event == "init" {
			return nil, errors.New("Antigravity started another session during review")
		}
		if event.Event == "result" {
			if response != nil || event.Result.Status != "SUCCESS" || event.Result.Response == "" {
				return nil, errors.New("Antigravity did not return one successful review")
			}
			response = []byte(event.Result.Response)
		}
	}
	if response == nil {
		return nil, errors.New("Antigravity returned no review result")
	}
	return response, nil
}
