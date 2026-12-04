//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"
)

func TestStdoutBrokenPipe(t *testing.T) {
	pipe := &os.PathError{Op: "write", Path: os.Stdout.Name(), Err: syscall.EPIPE}
	cleanup := errors.New("failed to remove snapshot")
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{pipe, true},
		{fmt.Errorf("print review: %w", pipe), true},
		{errors.Join(pipe, cleanup), false},
		{fmt.Errorf("close review: %w", errors.Join(cleanup, pipe)), false},
		{&os.PathError{Op: "write", Path: os.Stderr.Name(), Err: syscall.EPIPE}, false},
	} {
		if got := stdoutBrokenPipe(tc.err); got != tc.want {
			t.Errorf("stdoutBrokenPipe(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}
