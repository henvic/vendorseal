//go:build !unix && !windows

package tool

import "os/exec"

func configureProcess(cmd *exec.Cmd) {}
