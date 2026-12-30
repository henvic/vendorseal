//go:build unix

package review

import (
	"os"
	"syscall"
)

// noteReadFlags opens note files non-blockingly so the caller can check the
// opened file's identity even if a named pipe replaces the entry.
const noteReadFlags = syscall.O_NONBLOCK

// IsPrivateDir reports whether info is owned by the current user and inaccessible to others.
func IsPrivateDir(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Uid) == uint64(os.Geteuid()) && info.Mode().Perm()&0077 == 0
}
