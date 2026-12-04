//go:build unix

package review

import "syscall"

// Check the opened file's identity even if a named pipe replaces the entry.
const noteReadFlags = syscall.O_NONBLOCK
