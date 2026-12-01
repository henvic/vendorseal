//go:build !unix && !windows

package main

import "os/exec"

func configureAIProcess(cmd *exec.Cmd) {}
