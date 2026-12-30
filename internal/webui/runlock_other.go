//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || windows)

package webui

import "os"

// runLockKernelManaged reports whether run locks are managed by the OS kernel
// and automatically released on process exit. Fallback platforms use lock files
// combined with in-process and PID liveness tracking instead.
const runLockKernelManaged = false

// lockRunFile creates an exclusive lock file name inside root and returns a
// callback that removes it.
func lockRunFile(root *os.Root, name string) (func(), error) {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(name)
		return nil, err
	}
	return func() { _ = root.Remove(name) }, nil
}

// isRunFileLocked always returns false on fallback platforms where run liveness
// is checked via activeRuns and processAlive instead of OS file locks.
func isRunFileLocked(*os.Root, string) bool { return false }
