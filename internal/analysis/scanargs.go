//go:build !plan9

package analysis

import (
	"runtime"
	"syscall"
)

// commandArgLimit returns the OS error reported when exec fails because a
// command's argument list exceeds the platform limit.
func commandArgLimit() error {
	if runtime.GOOS == "windows" {
		return syscall.Errno(206) // ERROR_FILENAME_EXCED_RANGE from CreateProcess.
	}
	return syscall.E2BIG
}
