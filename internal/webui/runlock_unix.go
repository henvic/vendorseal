//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package webui

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// runLockKernelManaged reports that Unix run locks are kernel-managed via
// flock and automatically released when the owning process exits.
const runLockKernelManaged = true

// flockFile invokes syscall.Flock on f's file descriptor with flags how,
// retrying automatically on EINTR.
func flockFile(f *os.File, how int) error {
	sc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var lockErr error
	if err := sc.Control(func(fd uintptr) {
		for {
			lockErr = syscall.Flock(int(fd), how)
			if !errors.Is(lockErr, syscall.EINTR) {
				return
			}
		}
	}); err != nil {
		return err
	}
	return lockErr
}

// lockRunFile takes a non-blocking OS-managed exclusive flock on name inside
// root. Keeping the lock file on disk avoids unlink-vs-recreate inode races,
// and the kernel releases the lock automatically if the owning process dies.
func lockRunFile(root *os.Root, name string) (func(), error) {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fs.ErrInvalid
	}
	if err := flockFile(f, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fs.ErrExist
		}
		return nil, err
	}
	return func() {
		_ = flockFile(f, syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// isRunFileLocked reports whether another open file description currently holds
// an exclusive lock on name. Using a non-blocking shared probe allows concurrent
// readers to inspect liveness without interfering with each other.
func isRunFileLocked(root *os.Root, name string) bool {
	f, err := root.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if err := flockFile(f, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = flockFile(f, syscall.LOCK_UN)
	return false
}
