package webui

import "syscall"

func commandArgLimit() error {
	return syscall.NewError("argument list too long")
}
