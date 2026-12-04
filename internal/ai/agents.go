package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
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
` + reviewInstructions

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
		// Cursor uses the macOS login keychain by default. Its security
		// helper resolves that database relative to the process's HOME.
		var source, dest string
		switch runtime.GOOS {
		case "darwin":
			if store != "file" {
				const db = "Library/Keychains/login.keychain-db"
				err := linkAgentLogin(dir, filepath.Join(userHome, db), filepath.Join(home, db))
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("Cursor CLI login keychain: %w", err)
				}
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
		switch runtime.GOOS {
		case "darwin":
			const db = "Library/Keychains/login.keychain-db"
			err := linkAgentLogin(dir, filepath.Join(userHome, db), filepath.Join(home, db))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("Antigravity CLI login keychain: %w", err)
			}
		case "linux":
			if bus := sessionBusAddress(dir); bus != "" {
				env = append(env, "DBUS_SESSION_BUS_ADDRESS="+bus)
			}
		}
		return env, nil
	default:
		return nil, errors.New("unknown AI review provider")
	}
}

// Secret Service needs only the local bus socket from the desktop session.
// Keep the rest of XDG_RUNTIME_DIR, and alternative transports, out of the child.
func sessionBusAddress(dir string) string {
	addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	var network, socket, guid string
	if addr == "" {
		runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
		if !filepath.IsAbs(runtimeDir) {
			return ""
		}
		network, socket = "path", runtimeDir+"/bus" // preserve symlinks and .. for trustedConfig
	} else {
		options, ok := strings.CutPrefix(addr, "unix:")
		if !ok || strings.Contains(addr, ";") {
			return ""
		}
		for option := range strings.SplitSeq(options, ",") {
			key, value, _ := strings.Cut(option, "=")
			switch key {
			case "guid":
				if len(value) != 32 || guid != "" {
					return ""
				}
				if _, err := hex.DecodeString(value); err != nil {
					return ""
				}
				guid = ",guid=" + value
			case "path", "abstract":
				if value == "" || network != "" {
					return ""
				}
				name, err := url.PathUnescape(value)
				if err != nil || strings.ContainsRune(name, 0) {
					return ""
				}
				network, socket = key, name
			default:
				return ""
			}
		}
	}
	switch network {
	case "path":
		path, err := trustedConfig(dir, socket)
		if err != nil {
			return ""
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			return ""
		}
		socket = path
	case "abstract":
		// Linux abstract sockets have no filesystem path to resolve.
	default:
		return ""
	}
	return "unix:" + network + "=" + escapeBusValue(socket) + guid
}

func escapeBusValue(value string) string {
	// D-Bus uses percent escapes for spaces and tildes. Leave slashes readable.
	return strings.NewReplacer("+", "%20", "~", "%7E", "%2F", "/").Replace(url.QueryEscape(value))
}

func linkAgentLogin(dir, source, dest string) error {
	path, err := trustedConfig(dir, source)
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

func agentReviewArgs(ctx context.Context, id, home, work string, cli providerCLI, env []string) ([]string, error) {
	if id == "agent" {
		// Cursor finds project settings by walking to the nearest .git entry,
		// even when --workspace names the directory explicitly.
		if err := os.Mkdir(filepath.Join(work, ".git"), 0700); err != nil {
			return nil, err
		}
	}
	raw, err := commandOutput(ctx, cli, work, env, []string{"--version"}, nil, 1024)
	if err != nil {
		return nil, err
	}
	// agy uses its signed-in Antigravity backend by default. Only select the
	// Gemini API backend when the caller supplied that credential to the child.
	geminiKey := slices.ContainsFunc(env, func(v string) bool { return strings.HasPrefix(v, "GEMINI_API_KEY=") })
	return configureReviewAgent(id, home, work, strings.TrimSpace(string(raw)), geminiKey)
}

func configureReviewAgent(id, home, work, v string, geminiKey bool) ([]string, error) {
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
		return []string{"--print", "--output-format", "text", "--mode", "ask", "--sandbox", "enabled", "--workspace", work, "--trust", "--allowed-tools", "read_todos_tool_call", "--disable-indexing", "--disable-codebase-ref", "--exclude-workspace-context"}, nil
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

var errAgyOutputLimit = errors.New("Antigravity exceeded its output limit")
var errAgyAuth = errors.New("Antigravity authentication failed")
var errAgyTool = errors.New("Antigravity reported an unexpected tool during review")

// agy emits init before reading the first prompt. Check the actual session
// agent before disclosing the diff. init.tools describes agy's global catalog;
// its Gemini request applies the profile's allowlist and adds manage_task for
// bookkeeping inside the isolated session.
func runAgyReview(ctx context.Context, cli providerCLI, work string, env, args []string, prompt []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	cmd := cli.command(ctx, args...)
	cmd.Dir, cmd.Env = work, env
	var errSample sampleBuffer
	stderr := &limitedWriter{w: &errSample, left: outputLimit, cancel: cancel}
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
	response, err := readAgyReview(ctx, stdout, stdin, prompt)
	stop()
	ctxErr := ctx.Err()
	if err != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if stderr.exceeded {
		return nil, errAgyOutputLimit
	}
	if ctxErr != nil {
		return nil, ctxErr
	}
	if err == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if waitErr != nil {
			err = fmt.Errorf("Antigravity CLI failed: %w", waitErr)
		}
	}
	if err != nil {
		switch reason := classifyStderr(errSample.buf.Bytes()); reason {
		case authDiagnostic:
			return nil, fmt.Errorf("%w: %w", err, errAgyAuth)
		case "":
			return nil, err
		default:
			return nil, fmt.Errorf("%w: %s", err, reason)
		}
	}
	return response, nil
}

func readAgyReview(ctx context.Context, stdout io.ReadCloser, stdin io.WriteCloser, prompt []byte) ([]byte, error) {
	limited := &io.LimitedReader{R: stdout, N: (2 << 20) + 1}
	stream := bufio.NewReader(limited)
	line, err := stream.ReadBytes('\n')
	if limited.N == 0 {
		return nil, errAgyOutputLimit
	}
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
	reportActivity(ctx, "Antigravity initialized the review session.")
	// Either pipe can fill first. After validating init, send the prompt
	// while draining events. Keep stdout open if stdin fails so any error
	// result already written by agy can still be read.
	sent := make(chan error, 1)
	go func() {
		_, err := stdin.Write(agyReviewInput(prompt))
		sent <- errors.Join(err, stdin.Close())
	}()
	report, _ := ctx.Value(conversationKey{}).(func(string, []byte))
	response, err := agyStreamOutput(stream, report)
	if limited.N == 0 {
		err = errAgyOutputLimit
	}
	if err != nil {
		stdin.Close()
	}
	if writeErr := <-sent; writeErr != nil && err == nil {
		return nil, writeErr
	}
	return response, err
}

func agyReviewOutput(data []byte) ([]byte, error) {
	return agyStreamOutput(bufio.NewReader(bytes.NewReader(data)), nil)
}

func agyStreamOutput(stream *bufio.Reader, report func(string, []byte)) ([]byte, error) {
	var response []byte
	var draftBytes int
	for {
		line, err := stream.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			if err == io.EOF {
				break
			}
			continue
		}
		if !utf8.Valid(line) {
			return nil, errors.New("Antigravity returned invalid UTF-8")
		}
		var event struct {
			Event string
			Step  struct {
				Type     string                 `json:"step_type"`
				Delta    string                 `json:"text_delta"`
				Tool     string                 `json:"tool_name"`
				ToolInfo *struct{ Name string } `json:"tool_info"`
			} `json:"step_update"`
			Result struct{ Status, Response string }
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return nil, errors.New("Antigravity returned invalid stream output")
		}
		switch event.Event {
		case "init":
			return nil, errors.New("Antigravity started another session during review")
		case "step_update":
			// agy identifies dispatched tools on step updates, including
			// failed calls. The final result can still report SUCCESS.
			step := event.Step
			if step.Type != "tool" && step.Tool == "" && step.ToolInfo == nil {
				if step.Type == "agent_response" && step.Delta != "" && response == nil && report != nil {
					draftBytes += len(step.Delta)
					if draftBytes <= outputLimit {
						report("delta", []byte(step.Delta))
					}
				}
				continue
			}
			name := step.Tool
			if info := step.ToolInfo; info != nil && info.Name != "" {
				if name != "" && name != info.Name {
					return nil, errAgyTool
				}
				name = info.Name
			}
			if name != "manage_task" && name != "send_message" {
				return nil, errAgyTool
			}
		case "tool_call", "tool_use", "tool_result":
			// A standalone tool event is outside the verified stream format.
			return nil, errAgyTool
		case "result":
			if response != nil {
				return nil, errors.New("Antigravity returned multiple review results")
			}
			// Report known protocol statuses without exposing arbitrary provider output.
			switch event.Result.Status {
			case "SUCCESS":
				if strings.TrimSpace(event.Result.Response) == "" {
					return nil, errors.New("Antigravity returned SUCCESS with an empty review")
				}
			case "ERROR", "FAILURE", "FAILED", "CANCELLED", "CANCELED", "RESOURCE_EXHAUSTED", "UNAVAILABLE", "DEADLINE_EXCEEDED":
				return nil, fmt.Errorf("Antigravity reported review status %s", event.Result.Status)
			case "UNAUTHENTICATED":
				return nil, errAgyAuth
			case "":
				return nil, errors.New("Antigravity returned a review result without a status")
			default:
				return nil, errors.New("Antigravity returned an unrecognized review status")
			}
			response = []byte(event.Result.Response)
		}
	}
	if response == nil {
		return nil, errors.New("Antigravity returned no review result")
	}
	return response, nil
}
