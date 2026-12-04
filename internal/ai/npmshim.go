package ai

import "strings"

// npmTarget recognizes npm cmd-shim's direct executable and plain Node
// launchers. Extract only the literal target relative to the shim. Provider
// arguments can contain quotes, newlines and JSON that must never enter cmd.exe.
func npmTarget(body string) (target string, node, ok bool) {
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	line, ok := strings.CutPrefix(body, `@ECHO off
GOTO start
:find_dp0
SET dp0=%~dp0
EXIT /b
:start
SETLOCAL
CALL :find_dp0
`)
	if !ok {
		return "", false, false
	}
	const nodeSetup = `
IF EXIST "%dp0%\node.exe" (
  SET "_prog=%dp0%\node.exe"
) ELSE (
  SET "_prog=node"
  SET PATHEXT=%PATHEXT:;.JS;=;%
)

endLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & "%_prog%" `
	line, node = strings.CutPrefix(line, nodeSetup)
	line = strings.TrimLeft(line, " \t")
	name, ok := strings.CutPrefix(line, `"%dp0%\`)
	if !ok {
		return "", false, false
	}
	name, rest, ok := strings.Cut(name, `"`)
	if !ok || strings.Trim(rest, " \t") != "%*" || name == "" || strings.HasPrefix(name, `\`) ||
		strings.HasPrefix(name, "/") || strings.ContainsAny(name, ":\r\n%\x00") {
		return "", false, false
	}
	return name, node, true
}
