//go:build !unix

package webui

import (
	"os"
	"runtime"
)

const cacheReadFlags = 0

func privateCacheDir(info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0
}
