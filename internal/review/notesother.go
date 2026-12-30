//go:build !unix

package review

import (
	"os"
	"runtime"
)

// noteReadFlags holds extra os.OpenFile flags used when reading note files;
// none are needed on non-Unix platforms.
const noteReadFlags = 0

// IsPrivateDir reports whether info is inaccessible to other users on non-Windows platforms.
func IsPrivateDir(info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0
}
