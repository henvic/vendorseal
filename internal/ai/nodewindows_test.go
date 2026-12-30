//go:build windows

package ai

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/testrepo"
	"github.com/henvic/vendorseal/internal/tool"
)

type windowsInvocation struct {
	Args                           []string
	Argv0, Stdin, Path, SystemRoot string
}

func TestMain(m *testing.M) {
	// The fixture is a copy of this executable. Record what actually survived
	// CreateProcess command-line quoting, without needing Node or a login.
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "windows-fixture" && slices.Contains(os.Args[1:], "--safe-mode") {
		stdin, err := io.ReadAll(os.Stdin)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(windowsInvocation{os.Args[1:], os.Args[0], string(stdin), os.Getenv("PATH"), os.Getenv("SystemRoot")})
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(testrepo.Main(m))
}

func TestWindowsNpmReview(t *testing.T) {
	root := t.TempDir()
	project, npm, runtimeDir := filepath.Join(root, "reviewed project"), filepath.Join(root, "npm tools"), filepath.Join(root, "node tools")
	for _, dir := range []string{project, npm, runtimeDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	put := func(t *testing.T, path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATHEXT", ".EXE;.CMD")
	pathEnv := strings.Join([]string{project, npm, runtimeDir}, ";")
	system, err := tool.SystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SystemRoot", project) // The child must use GetSystemDirectoryW.
	put(t, filepath.Join(project, "node.exe"), []byte("not the interpreter"))
	put(t, filepath.Join(runtimeDir, "node.exe"), fixture)
	script := filepath.Join(npm, "provider cli.js")
	put(t, script, []byte("#!/usr/bin/env node\n"))
	shim := filepath.Join(npm, "claude.cmd")
	put(t, shim, []byte(npmNodeShim(filepath.Base(script))))
	const input = "selected diff\nwith quotes and % signs"
	check := func(t *testing.T, searchPath, wantScript, invocationSuffix string) {
		t.Helper()
		env := Env{Path: searchPath, ClaudeOAuthToken: "windows-fixture", TempDir: root}
		out, err := runProvider(t.Context(), project, "claude", env, []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		var got windowsInvocation
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if got.Stdin != input || !strings.EqualFold(got.Path, system) || !strings.EqualFold(got.SystemRoot, filepath.Dir(system)) {
			t.Fatalf("unexpected child environment or input: %+v", got)
		}
		if !strings.HasSuffix(strings.ToLower(got.Argv0), `\`+invocationSuffix) {
			t.Fatalf("executable received argv[0]=%q, want suffix %q", got.Argv0, invocationSuffix)
		}
		args := got.Args
		if wantScript != "" {
			wantScript, err = filepath.EvalSymlinks(wantScript)
			if err != nil {
				t.Fatal(err)
			}
			if len(args) == 0 || !strings.EqualFold(args[0], wantScript) {
				t.Fatalf("expected Node script %q, got %q", wantScript, args)
			}
			args = args[1:]
		}
		if len(args) == 0 || args[0] != "--safe-mode" {
			t.Fatalf("Claude args = %q", args)
		}
		for flag, want := range map[string]string{"--system-prompt": reviewInstructions, "--tools": "", "--mcp-config": `{"mcpServers":{}}`} {
			i := slices.Index(args, flag)
			if i == -1 || i+1 == len(args) || args[i+1] != want {
				t.Fatalf("Claude flag %s did not survive the launch: %q", flag, args)
			}
		}
	}
	check(t, pathEnv, script, "node.exe")
	// npm prefers the interpreter beside the shim before searching PATH.
	put(t, filepath.Join(npm, "node.exe"), fixture)
	put(t, filepath.Join(runtimeDir, "node.exe"), []byte("not the adjacent interpreter"))
	check(t, pathEnv, script, "node.exe")
	put(t, filepath.Join(npm, "fixture-cli.exe"), fixture)
	if err := os.Mkdir(filepath.Join(npm, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, shim, []byte(npmHeader+`"%dp0%\bin\..\fixture-cli.exe"   %*`))
	check(t, pathEnv, "", `bin\..\fixture-cli.exe`)

	t.Run("executable aliases", func(t *testing.T) {
		bin := t.TempDir()
		put(t, filepath.Join(bin, "multicall.exe"), fixture)
		for _, alias := range []string{"node.exe", "fixture-cli.exe"} {
			if err := os.Symlink(filepath.Join(bin, "multicall.exe"), filepath.Join(bin, alias)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}
		entry := filepath.Join(bin, "cli.js")
		put(t, entry, []byte("fixture"))
		launcher := filepath.Join(bin, "claude.cmd")
		put(t, launcher, []byte(npmNodeShim("cli.js")))
		check(t, bin, entry, "node.exe")
		put(t, launcher, []byte(npmHeader+`"%dp0%\fixture-cli.exe" %*`))
		check(t, bin, "", "fixture-cli.exe")
	})
	put(t, filepath.Join(project, "cli.js"), []byte("fixture"))
	put(t, shim, []byte(npmNodeShim(`..\reviewed project\cli.js`)))
	if _, err := lookupProvider(tool.SearchPath(project, pathEnv), "claude"); err == nil {
		t.Fatal("accepted npm script in the reviewed project")
	}
	put(t, shim, []byte("@echo off\r\nnode something.js %*"))
	if _, err := lookupProvider(tool.SearchPath(project, pathEnv), "claude"); err == nil {
		t.Fatal("accepted custom command script")
	}
}
