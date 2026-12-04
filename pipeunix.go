//go:build unix

package main

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
)

// Catch SIGPIPE so a closed stdout returns EPIPE and run can remove snapshots.
func handleBrokenPipe() func(error) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGPIPE)
	return func(err error) {
		signal.Stop(ch)
		if stdoutBrokenPipe(err) {
			os.Exit(128 + int(syscall.SIGPIPE))
		}
	}
}

func stdoutBrokenPipe(err error) bool {
	// A pipe error joined with a snapshot cleanup failure must still be reported.
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !stdoutBrokenPipe(cause) {
				return false
			}
		}
		return len(causes) > 0
	}
	pe, ok := errors.AsType[*os.PathError](err)
	return ok && pe.Path == os.Stdout.Name() && errors.Is(pe.Err, syscall.EPIPE)
}
