//go:build !plan9

package webui

import (
	"runtime"
	"syscall"
)

func commandArgLimit() error {
	if runtime.GOOS == "windows" {
		return syscall.Errno(206) // ERROR_FILENAME_EXCED_RANGE from CreateProcess.
	}
	return syscall.E2BIG
}
