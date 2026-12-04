//go:build !unix

package main

func handleBrokenPipe() func(error) { return func(error) {} }
