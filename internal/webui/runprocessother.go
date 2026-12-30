//go:build !unix

package webui

import "os"

// processAlive reports whether a process with the given PID appears to exist
// on non-Unix platforms by probing os.FindProcess.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	p.Release()
	return true
}
