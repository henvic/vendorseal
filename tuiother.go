//go:build !unix

package main

import "errors"

func writeClipboard(_ string) error { return errors.New("clipboard requires a Unix terminal") }

func interactiveTerminal() bool { return false }

func runTUI(_ *review, _ *notebook) error {
	return errors.New("interactive mode requires a Unix terminal")
}
