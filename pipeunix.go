//go:build unix

package main

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
)

// handleBrokenPipe catches SIGPIPE so writes to a closed stdout return EPIPE,
// allowing run to clean up snapshots before exiting with status 128+SIGPIPE.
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

// stdoutBrokenPipe reports whether err represents exclusively EPIPE errors on os.Stdout.
func stdoutBrokenPipe(err error) bool {
	// A pipe error joined with a snapshot cleanup failure must still be reported.
	if joined, ok := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); ok {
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
