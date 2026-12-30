package ai

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/henvic/vendorseal/internal/tool"
)

const npmHeader = "@ECHO off\nGOTO start\n:find_dp0\nSET dp0=%~dp0\nEXIT /b\n:start\nSETLOCAL\nCALL :find_dp0\n"

func npmNodeShim(target string) string {
	return strings.ReplaceAll(npmHeader+`
IF EXIST "%dp0%\node.exe" (
  SET "_prog=%dp0%\node.exe"
) ELSE (
  SET "_prog=node"
  SET PATHEXT=%PATHEXT:;.JS;=;%
)

endLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & "%_prog%"  "%dp0%\`+target+`" %*`+"\n", "\n", "\r\n")
}

func TestNpmTarget(t *testing.T) {
	t.Parallel()
	const target = `..\@vendor\provider tools\cli.js`
	for _, tc := range []struct {
		name, body, want string
		node             bool
	}{
		{"node", npmNodeShim(target), target, true},
		{"native", npmHeader + `"%dp0%\bin\cli.exe"   %*`, `bin\cli.exe`, false},
		{"custom", "@ECHO off\nnode cli.js %*", "", false},
		{"interpreter args", strings.Replace(npmNodeShim(target), `"%_prog%"  `, `"%_prog%" --no-warnings `, 1), "", false},
		{"target on separate line", strings.Replace(npmNodeShim(target), `"%_prog%"  `, "\"%_prog%\" \r\n", 1), "", false},
		{"arguments on separate line", npmHeader + "\"%dp0%\\bin\\cli.exe\"\n%*", "", false},
		{"custom environment", strings.Replace(npmNodeShim(target), "IF EXIST", "SET extra=1\r\nIF EXIST", 1), "", false},
		{"absolute path", npmNodeShim(`C:\cli.js`), "", false},
		{"rooted path", npmNodeShim(`\cli.js`), "", false},
		{"expanded path", npmNodeShim(`%name%.js`), "", false},
		{"extra command", npmNodeShim(target) + "exit", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, node, ok := npmTarget(tc.body)
			if got != tc.want || node != tc.node || ok != (tc.want != "") {
				t.Errorf("npmTarget = %q, %t, %t", got, node, ok)
			}
		})
	}
}

// cmd-shim generates its .cmd on all hosts. Exercise the installed npm copy
// offline when present, without installing a package or contacting a registry.
func TestInstalledNpmShim(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is not installed")
	}
	npmName := "npm"
	if runtime.GOOS == "windows" {
		npmName = "npm.cmd"
	}
	npm, err := exec.LookPath(npmName)
	if err != nil {
		t.Skip("npm is not installed")
	}
	npm, err = tool.PhysicalDir(npm)
	if err != nil {
		t.Fatal(err)
	}
	npmRoot := filepath.Dir(filepath.Dir(npm)) // npm/bin/npm-cli.js on Unix
	if runtime.GOOS == "windows" {
		npmRoot = filepath.Join(filepath.Dir(npm), "node_modules", "npm")
	}
	module := filepath.Join(npmRoot, "node_modules", "cmd-shim")
	if _, err := os.Stat(filepath.Join(module, "package.json")); os.IsNotExist(err) {
		t.Skip("npm's bundled cmd-shim is not installed here")
	}
	dir := t.TempDir()
	for _, tc := range []struct {
		name, contents string
		node           bool
	}{
		{"cli.js", `#!/usr/bin/env node
const input = require("node:fs").readFileSync(0, "utf8")
const argv = process.argv.slice(2)
process.stdout.write(JSON.stringify([input, argv[argv.indexOf("--system-prompt") + 1]]))
`, true},
		{"cli.exe", "fixture", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, shim := filepath.Join(dir, tc.name), filepath.Join(dir, "claude")
			if err := os.WriteFile(target, []byte(tc.contents), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), node, "-e", "require(process.argv[1])(process.argv[2], process.argv[3]).catch(e => { console.error(e); process.exitCode = 1 })", module, target, shim)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + filepath.Dir(node)}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("cmd-shim: %v: %s", err, out)
			}
			body, err := os.ReadFile(shim + ".cmd")
			if err != nil {
				t.Fatal(err)
			}
			got, usesNode, ok := npmTarget(string(body))
			if got != tc.name || usesNode != tc.node || !ok {
				t.Fatalf("npmTarget of installed shim = %q, %t, %t", got, usesNode, ok)
			}
			if runtime.GOOS == "windows" && tc.node {
				t.Setenv("PATHEXT", ".EXE;.CMD")
				env := Env{Path: dir + ";" + filepath.Dir(node), ClaudeOAuthToken: "npm-fixture", TempDir: t.TempDir()}
				out, err := runProvider(t.Context(), t.TempDir(), "claude", env, []byte("fixture"))
				if err != nil {
					t.Fatal(err)
				}
				var args []string
				if err := json.Unmarshal(out, &args); err != nil || len(args) != 2 || args[0] != "fixture" || args[1] != reviewInstructions {
					t.Fatalf("Node received wrong stdin or arguments: %q, %v", out, err)
				}
			}
		})
	}
}
