//go:build !unix && !windows

package tool

import "os/exec"

// configureProcess leaves cmd with default process cleanup behavior on non-Unix, non-Windows platforms.
func configureProcess(cmd *exec.Cmd) {}
