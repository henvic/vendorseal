package analysis

import "syscall"

// commandArgLimit returns the Plan 9 error reported when exec fails because a
// command's argument list exceeds the platform limit.
func commandArgLimit() error {
	return syscall.NewError("argument list too long")
}
