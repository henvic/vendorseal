//go:build windows

package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

var getSystemDirectory = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemDirectoryW")

func configureAIProcess(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		// Resolve the system tool independently of PATH and the environment
		// of the reviewed project. Go loads kernel32.dll from the system.
		var path [syscall.MAX_PATH + 1]uint16
		n, _, _ := getSystemDirectory.Call(uintptr(unsafe.Pointer(&path[0])), uintptr(len(path)))
		if n == 0 || n >= uintptr(len(path)) {
			return cmd.Process.Kill()
		}
		dir := syscall.UTF16ToString(path[:n])
		if !filepath.IsAbs(dir) {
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
