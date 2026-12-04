//go:build unix && !aix

package tui

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// The subprocess check uses WUNTRACED, which syscall does not expose on AIX.
func TestSuspendProcess(t *testing.T) {
	if flag.Arg(0) == "suspend" {
		// Model the outer signal handler before its cancellation goroutine runs.
		shutdown := make(chan os.Signal, 1)
		signal.Notify(shutdown, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(shutdown)
		if flag.Arg(1) == "" {
			// Cancellation during terminal restoration also prevents a stop.
			ctx, cancel := context.WithCancel(t.Context())
			err := suspendProcess(ctx, nil, func() error { cancel(); return nil })
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("suspending during shutdown: %v", err)
			}
		}
		err := suspendProcess(t.Context(), nil, func() error { return nil })
		if want := flag.Arg(1); want == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || err.Error() != "received "+want {
			t.Fatalf("resume returned %v, want shutdown on %s", err, want)
		}
		return
	}
	for _, sig := range []syscall.Signal{syscall.SIGCONT, syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			want := ""
			if sig != syscall.SIGCONT {
				want = sig.String()
			}
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSuspendProcess$", "--", "suspend", want)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cancel()
					cmd.Wait()
				}
			}()
			var status syscall.WaitStatus
			for {
				_, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WUNTRACED, nil)
				if err == syscall.EINTR {
					continue
				}
				// WUNTRACED reports only a stop or exit. BSD's WaitStatus
				// represents SIGSTOP and a continued child identically.
				if err != nil || status.Exited() || status.Signaled() {
					t.Fatalf("wait for stopped child: %v, %v", status, err)
				}
				break
			}
			if sig != syscall.SIGCONT {
				if err := cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			}
			if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("resumed child: %v\n%s", err, output.Bytes())
			}
		})
	}
}
