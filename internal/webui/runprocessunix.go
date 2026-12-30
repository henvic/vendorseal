//go:build unix

package webui

import (
	"errors"
	"syscall"
)

// processAlive reports whether a process with the given PID exists on Unix by
// sending signal 0 and checking that syscall.Kill does not return ESRCH.
func processAlive(pid int) bool {
	return pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
