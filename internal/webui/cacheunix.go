//go:build unix

package webui

import (
	"os"
	"syscall"
)

const cacheReadFlags = syscall.O_NONBLOCK

func privateCacheDir(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Uid) == uint64(os.Geteuid()) && info.Mode().Perm()&0077 == 0
}
