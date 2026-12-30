//go:build !unix

package main

// handleBrokenPipe is a no-op on non-Unix platforms without SIGPIPE handling.
func handleBrokenPipe() func(error) { return func(error) {} }
