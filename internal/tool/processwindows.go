//go:build windows

package tool

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// getSystemDirectory resolves the kernel32.dll GetSystemDirectoryW procedure.
var getSystemDirectory = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemDirectoryW")

// SystemDirectory obtains the trusted system directory independently of PATH and
// the environment of the reviewed project.
func SystemDirectory() (string, error) {
	var path [syscall.MAX_PATH + 1]uint16
	n, _, err := getSystemDirectory.Call(uintptr(unsafe.Pointer(&path[0])), uintptr(len(path)))
	if n == 0 {
		return "", err
	}
	if n >= uintptr(len(path)) {
		return "", errors.New("system directory exceeds buffer")
	}
	dir := syscall.UTF16ToString(path[:n])
	if !filepath.IsAbs(dir) {
		return "", errors.New("system directory is not absolute")
	}
	return dir, nil
}

// configureProcess configures Cancel to terminate the process tree with
// taskkill.exe from SystemDirectory while pinning the process handle, falling
// back to cmd.Process.Kill.
func configureProcess(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		dir, err := SystemDirectory()
		if err != nil {
			return cmd.Process.Kill()
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		kill := exec.CommandContext(ctx, filepath.Join(dir, "taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.Dir = dir
		kill.Env = []string{"SystemRoot=" + filepath.Dir(dir), "PATH=" + dir}
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}

		// Pin the process object while taskkill uses its numeric PID.
		var treeKilled bool
		if err := cmd.Process.WithHandle(func(uintptr) { treeKilled = kill.Run() == nil }); err == nil && treeKilled {
			return nil
		}
		return cmd.Process.Kill()
	}
}
