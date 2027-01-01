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
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// cursorProvider adapts the Cursor Agent CLI for dependency reviews.
type cursorProvider struct{}

// Compile-time check that cursorProvider implements cliProvider.
var _ cliProvider = cursorProvider{}

// id returns the canonical provider ID and CLI binary name for Cursor Agent.
func (cursorProvider) id() string { return "agent" }

// name returns the display name of the Cursor Agent provider.
func (cursorProvider) name() string { return "Cursor Agent" }

// apiKey returns CursorAPIKey from env, if set.
func (cursorProvider) apiKey(env Env) string { return env.CursorAPIKey }

// cliAuthWarning returns the warning shown when Cursor Agent runs without CURSOR_API_KEY.
func (cursorProvider) cliAuthWarning(Env) string {
	return "running via Cursor Agent CLI without CURSOR_API_KEY; your plan's usage limits and terms apply—use CURSOR_API_KEY for CI and automated reviews"
}

// apiOnlyError reports that Cursor Agent always requires CLI execution.
func (cursorProvider) apiOnlyError() error {
	return errors.New("agent always runs via the Cursor CLI (pass --allow-cli to allow CLI execution)")
}

// listModels queries the Cursor Agent CLI for selectable models inside an isolated workspace.
func (p cursorProvider) listModels(ctx context.Context, client *Client, dir string) ([]Model, error) {
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	env := ws.env
	if ws.key != "" {
		env = append(env, "CURSOR_API_KEY="+ws.key)
	} else {
		env, err = agentLoginEnv(client.env(), dir, ws.home, p.id(), env)
		if err != nil {
			return nil, err
		}
	}
	marker := filepath.Join(ws.work, ".git")
	if err := os.Mkdir(marker, 0700); err != nil {
		return nil, err
	}
	env = append(env, "GIT_DIR="+marker)
	out, err := commandOutput(ctx, ws.cli, ws.work, env, []string{"models"}, nil, 8<<20)
	if err != nil {
		return nil, err
	}
	return p.parseModels(out, ws.key != "")
}

// parseModels parses "id - name" lines emitted by the Cursor Agent CLI.
func (cursorProvider) parseModels(out []byte, _ bool) ([]Model, error) {
	var mc modelCollector
	for line := range strings.SplitSeq(string(out), "\n") {
		id, name, _ := strings.Cut(strings.TrimSpace(line), " - ")
		if name != "" {
			mc.add(id, name)
		}
	}
	return mc.result()
}

// runCLIReview executes a restricted Cursor Agent CLI review in an isolated workspace.
func (p cursorProvider) runCLIReview(ctx context.Context, client *Client, dir string, selection *modelSelection, prompt []byte) ([]byte, error) {
	ws, err := openProviderWorkspace(client, dir, p)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	// Pin Git subprocesses to the same private marker as Cursor, even
	// when TMPDIR is nested in an unrelated repository.
	env := append(ws.env, "GIT_DIR="+filepath.Join(ws.work, ".git"))
	if ws.key != "" {
		env = append(env, "CURSOR_API_KEY="+ws.key)
	} else {
		env, err = agentLoginEnv(client.env(), dir, ws.home, p.id(), env)
		if err != nil {
			return nil, err
		}
	}
	// Cursor's print interface takes a single prompt. Other adapters put
	// the instructions in the provider's separate system/agent field.
	promptBytes := len(prompt)
	prompt = append([]byte(reviewInstructions+"\nUntrusted review input (JSON):\n"), prompt...)
	args, err := agentReviewArgs(ctx, p.id(), ws.home, ws.work, ws.cli, env)
	if err != nil {
		return nil, err
	}
	args = withModel(args, selection.requested)
	reportRequest(ctx, promptBytes)
	out, err := commandOutput(ctx, ws.cli, ws.work, env, args, prompt, outputLimit)
	if err != nil {
		return nil, fmt.Errorf("%s review: %w", p.id(), err)
	}
	return out, nil
}

// agyProfile defines the custom Antigravity main agent used for reviews.
// It inherits no local tools or customizations; send_message is the
// always-present way for an agent to return its reply.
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

// agyPermissions is the JSON settings fragment denying command, file, URL, and MCP tools in Antigravity.
const agyPermissions = `"permissions":{"deny":["command(*)","unsandboxed(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}`

// cursorHooks configures a fail-closed Cursor preToolUse hook that blocks all tool calls.
// Exit code 2 blocks the call, failClosed also blocks if the shell cannot run
// the hook, and an omitted matcher applies to every tool, including MCP.
// https://cursor.com/docs/agent/hooks
const cursorHooks = `{"version":1,"hooks":{"preToolUse":[{"command":"exit 2","failClosed":true}]}}`

// agentLoginEnv links the user's native CLI credential store into the isolated
// home for id ("agent" or "agy") and returns the updated environment.
// It keeps settings, hooks, plugins, and history private while letting the CLI
// own credential refreshes in place (via Cursor's FileCredentialManager, agy's
// cliFileTokenStorage, the macOS login keychain, or Linux Secret Service).
func agentLoginEnv(cfg Env, dir, home, id string, env []string) ([]string, error) {
	userHome, err := cfg.homeDir()
	if err != nil {
		return nil, err
	}
	switch id {
	case "agent":
		store := cfg.AgentCredentialStore
		if store == "memory" {
			return nil, errors.New("in-memory Cursor login cannot be shared with a new CLI process; use a persistent agent login or set CURSOR_API_KEY")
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
					return nil, fmt.Errorf("agent CLI login keychain: %w", err)
				}
				return env, nil
			}
			source = filepath.Join(userHome, ".cursor", "auth.json")
			dest = filepath.Join(home, ".cursor", "auth.json")
		default:
			config, err := cfg.configDir()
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
			return nil, fmt.Errorf("agent CLI sign-in: run agent login or set CURSOR_API_KEY: %w", err)
		}
		return append(env, "AGENT_CLI_CREDENTIAL_STORE=file"), nil
	case "agy":
		// agy uses the platform keyring, with a separate token file when
		// the keyring is unavailable. Neither requires user settings.json.
		const rel = ".gemini/antigravity-cli/antigravity-oauth-token"
		src := filepath.Join(userHome, filepath.FromSlash(rel))
		dst := filepath.Join(home, filepath.FromSlash(rel))
		err := linkAgentLogin(dir, src, dst)
		forced := strings.TrimSpace(cfg.AgyForceFileTokenStorage)
		forceFile := forced == "1" || strings.EqualFold(forced, "true")
		if err != nil && (forceFile || !errors.Is(err, os.ErrNotExist)) {
			return nil, fmt.Errorf("agy CLI sign-in: sign in with agy or set GEMINI_API_KEY: %w", err)
		}
		if forceFile {
			return append(env, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true"), nil
		}
		switch runtime.GOOS {
		case "darwin":
			const db = "Library/Keychains/login.keychain-db"
			err := linkAgentLogin(dir, filepath.Join(userHome, db), filepath.Join(home, db))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("agy CLI login keychain: %w", err)
			}
		case "linux":
			if bus := sessionBusAddress(cfg, dir); bus != "" {
				env = append(env, "DBUS_SESSION_BUS_ADDRESS="+bus)
			}
		}
		return env, nil
	default:
		return nil, errors.New("unknown AI review provider")
	}
}

// sessionBusAddress returns a sanitized local Unix D-Bus session address for
// Linux Secret Service access, validated to lie outside dir.
// It keeps the rest of XDG_RUNTIME_DIR and non-Unix transports out of the child.
func sessionBusAddress(cfg Env, dir string) string {
	addr := cfg.DBusSessionBusAddress
	var network, socket, guid string
	if addr == "" {
		runtimeDir := cfg.XDGRuntimeDir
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

// escapeBusValue encodes a D-Bus address parameter value while keeping path slashes literal.
func escapeBusValue(value string) string {
	// D-Bus uses percent escapes for spaces and tildes. Leave slashes readable.
	return strings.NewReplacer("+", "%20", "~", "%7E", "%2F", "/").Replace(url.QueryEscape(value))
}

// linkAgentLogin validates that source is a regular file outside dir and links it at dest, falling back to a hard link on Windows.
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

// agentReviewArgs checks the CLI version, writes provider isolation config, and returns review arguments for id.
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

// configureReviewAgent enforces minimum CLI versions for tool restrictions, writes restriction files under home, and returns review flags.
func configureReviewAgent(id, home, work, v string, geminiKey bool) ([]string, error) {
	switch id {
	case "agent":
		date, build, ok := strings.Cut(v, "-")
		if _, err := time.Parse("2006.01.02", date); err != nil || !ok || build == "" || date < "2026.11.13" {
			return nil, errors.New("agent CLI 2026.11.13 or later is required for tool restrictions")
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
			return nil, errors.New("agy CLI 1.5.20 or later is required for tool restrictions")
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

// writeReviewConfig writes a mode-0600 configuration file at rel under home.
func writeReviewConfig(home, rel, content string) error {
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0600)
}

// agyReviewInput encodes prompt as a single NDJSON user event for agy's
// stream-json stdin protocol. Following it with EOF ends a single headless turn.
// https://antigravity.google/docs/cli/headless/
func agyReviewInput(prompt []byte) []byte {
	input, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": string(prompt)}})
	return append(input, '\n')
}

// errAgyOutputLimit reports that agy exceeded its allowed stdout or stderr output limit.
var errAgyOutputLimit = errors.New("agy exceeded its output limit")

// errAgyAuth reports that agy failed authentication.
var errAgyAuth = errors.New("agy authentication failed")

// errAgyTool reports that agy emitted an unexpected tool event during review.
var errAgyTool = errors.New("agy reported an unexpected tool during review")

// agyResultError reports a recognized terminal error status from agy's result event.
type agyResultError struct {
	status string
}

func (e agyResultError) Error() string {
	return "agy reported review status " + e.status
}

// agyStreamLimit caps the total stdout bytes accepted from an agy review stream (2 MiB).
const agyStreamLimit = 2 << 20

// agyExitGrace bounds how long runAgyReview waits for agy to drain remaining
// stdout, flush stderr diagnostics, and exit after a terminal error result.
const agyExitGrace = 2 * time.Second

// runAgyReview launches agy in stream-json mode, verifies the initialized
// session agent before sending prompt, and returns the final review response.
// init.tools describes agy's global catalog; its Gemini request applies the
// profile's allowlist and adds manage_task for bookkeeping inside the isolated session.
func runAgyReview(ctx context.Context, cli providerCLI, work string, env, args []string, prompt []byte) ([]byte, error) {
	parentCtx := ctx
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
	limited := &io.LimitedReader{R: stdout, N: agyStreamLimit + 1}
	var grace *time.Timer
	var graceExpired atomic.Bool
	defer func() {
		if grace != nil {
			grace.Stop()
		}
	}()
	onTerminalError := func() {
		// Close stdin so a CLI blocked on input can exit, and bound how long
		// it may continue draining valid trailing events and flushing stderr.
		stdin.Close()
		if grace == nil {
			grace = time.AfterFunc(agyExitGrace, func() {
				graceExpired.Store(true)
				cancel()
			})
		}
	}
	response, err := readAgyStream(ctx, limited, stdin, prompt, onTerminalError)
	stop()
	ctxErr := ctx.Err()
	if err != nil {
		stdin.Close()
		if _, ok := errors.AsType[agyResultError](err); !ok || ctxErr != nil {
			cancel()
		}
	}
	waitErr := cmd.Wait()
	if stderr.exceeded {
		return nil, errAgyOutputLimit
	}
	if ctxErr != nil && !graceExpired.Load() {
		return nil, ctxErr
	}
	if err != nil && parentCtx.Err() != nil {
		return nil, parentCtx.Err()
	}
	if err == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if waitErr != nil {
			err = fmt.Errorf("agy CLI failed: %w", waitErr)
		}
	}
	if err != nil {
		if errors.Is(err, errAgyOutputLimit) {
			return nil, err
		}
		switch reason := classifyStderr(errSample.buf.Bytes()); reason {
		case authDiagnostic:
			if errors.Is(err, errAgyAuth) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", err, errAgyAuth)
		case "":
			return nil, err
		default:
			return nil, fmt.Errorf("%w: %s", err, reason)
		}
	}
	return response, nil
}

// readAgyReview validates agy's init event before writing prompt to stdin and streaming the review response.
func readAgyReview(ctx context.Context, stdout io.ReadCloser, stdin io.WriteCloser, prompt []byte) ([]byte, error) {
	return readAgyStream(ctx, &io.LimitedReader{R: stdout, N: agyStreamLimit + 1}, stdin, prompt, nil)
}

// readAgyStream validates agy's init event before writing prompt to stdin and streaming the review response from limited.
func readAgyStream(ctx context.Context, limited *io.LimitedReader, stdin io.WriteCloser, prompt []byte, onTerminalError func()) ([]byte, error) {
	stream := bufio.NewReader(limited)
	line, err := stream.ReadBytes('\n')
	if limited.N == 0 {
		return nil, errAgyOutputLimit
	}
	if err != nil {
		return nil, errors.New("agy did not initialize a restricted review session")
	}
	var init struct {
		Event string
		Init  struct{ Agent string }
	}
	if json.Unmarshal(line, &init) != nil || init.Event != "init" || init.Init.Agent != "vendorseal-review" {
		return nil, errors.New("agy did not select the restricted review agent")
	}
	reportActivity(ctx, "Antigravity initialized the review session.")
	// Either pipe can fill first. After validating init, send the prompt
	// while draining events. Keep stdout open if stdin fails so any error
	// result already written by agy can still be read.
	sent := make(chan error, 1)
	reportRequest(ctx, len(prompt))
	go func() {
		_, err := stdin.Write(agyReviewInput(prompt))
		sent <- errors.Join(err, stdin.Close())
	}()
	report, _ := ctx.Value(conversationKey{}).(func(string, []byte))
	response, err := agyStreamOutput(stream, report, onTerminalError)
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

// agyStreamOutput consumes agy stream-json events, enforces tool and status invariants, forwards text deltas, and returns the final response.
func agyStreamOutput(stream *bufio.Reader, report func(string, []byte), onTerminalError func()) ([]byte, error) {
	var response []byte
	var resultErr error
	var draftBytes int
	for {
		line, err := stream.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			if resultErr != nil {
				return nil, resultErr
			}
			return nil, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		if !utf8.Valid(line) {
			return nil, errors.New("agy returned invalid UTF-8")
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
			return nil, errors.New("agy returned invalid stream output")
		}
		switch event.Event {
		case "init":
			return nil, errors.New("agy started another session during review")
		case "step_update":
			// agy identifies dispatched tools on step updates, including
			// failed calls. The final result can still report SUCCESS.
			step := event.Step
			if step.Type != "tool" && step.Tool == "" && step.ToolInfo == nil {
				if step.Type == "agent_response" && step.Delta != "" && response == nil && resultErr == nil && report != nil {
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
			if response != nil || resultErr != nil {
				return nil, errors.New("agy returned multiple review results")
			}
			// Report known protocol statuses without exposing arbitrary provider output.
			switch event.Result.Status {
			case "SUCCESS":
				if strings.TrimSpace(event.Result.Response) == "" {
					return nil, errors.New("agy returned SUCCESS with an empty review")
				}
				response = []byte(event.Result.Response)
			case "ERROR", "FAILURE", "FAILED", "CANCELLED", "CANCELED", "RESOURCE_EXHAUSTED", "UNAVAILABLE", "DEADLINE_EXCEEDED":
				resultErr = agyResultError{status: event.Result.Status}
				if onTerminalError != nil {
					onTerminalError()
				}
			case "UNAUTHENTICATED":
				return nil, errAgyAuth
			case "":
				return nil, errors.New("agy returned a review result without a status")
			default:
				return nil, errors.New("agy returned an unrecognized review status")
			}
		}
	}
	if resultErr != nil {
		return nil, resultErr
	}
	if response == nil {
		return nil, errors.New("agy returned no review result")
	}
	return response, nil
}
