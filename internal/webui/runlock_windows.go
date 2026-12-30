//go:build windows

package webui

import (
	"io/fs"
	"os"
	"syscall"
	"unsafe"
)

// Windows kernel32.dll procedures used for non-blocking byte-range file locks.
var (
	kernel32Lock   = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx = kernel32Lock.NewProc("LockFileEx")
	procUnlockEx   = kernel32Lock.NewProc("UnlockFileEx")
)

// Windows run-lock constants: LockFileEx locks are kernel-managed and released
// automatically on process exit.
const (
	runLockKernelManaged    = true
	lockfileFailImmediately = 0x00000001        // Win32 LOCKFILE_FAIL_IMMEDIATELY
	lockfileExclusiveLock   = 0x00000002        // Win32 LOCKFILE_EXCLUSIVE_LOCK
	errLockViolation        = syscall.Errno(33) // Win32 ERROR_LOCK_VIOLATION
)

// lockRunFile takes a non-blocking OS-managed exclusive lock on name inside
// root so process crashes release the lock automatically.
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
	var ol syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		_ = f.Close()
		if callErr == errLockViolation {
			return nil, fs.ErrExist
		}
		return nil, callErr
	}
	return func() {
		var uol syscall.Overlapped
		_, _, _ = procUnlockEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&uol)))
		_ = f.Close()
	}, nil
}

// isRunFileLocked reports whether another handle currently holds an exclusive
// lock on name using a non-blocking shared lock probe.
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
	var ol syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return callErr == errLockViolation
	}
	var uol syscall.Overlapped
	_, _, _ = procUnlockEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&uol)))
	return false
}
