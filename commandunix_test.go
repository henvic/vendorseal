//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestWebSignals(t *testing.T) {
	if flag.Arg(0) == "web" {
		if err := run(flag.Args(), false, os.Stdout, os.Stderr); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")

	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWebSignals$", "--", "web", "-no-browser", dir)
			cmd.Stderr = os.Stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cancel()
					cmd.Wait()
				}
			}()
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(strings.TrimPrefix(strings.TrimSpace(line), "Open "))
			if err != nil {
				t.Fatal(err)
			}
			origin := "http://" + u.Host
			redeem, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/_vendorseal/open", nil)
			if err != nil {
				t.Fatal(err)
			}
			redeem.Header.Set("Authorization", "Bearer "+u.Fragment)
			redeem.Header.Set("Origin", origin)
			response, err := http.DefaultClient.Do(redeem)
			if err != nil {
				t.Fatal(err)
			}
			var grant struct{ Token string }
			err = json.NewDecoder(response.Body).Decode(&grant)
			response.Body.Close()
			if err != nil || grant.Token == "" {
				t.Fatal("could not authorize test review", err)
			}
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "tcp", u.Host)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Wait until the handler is reading the request body before signaling the process.
			_, err = fmt.Fprintf(conn, "POST /_vendorseal/api/notes HTTP/1.1\r\nHost: %s\r\nOrigin: http://%s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", u.Host, u.Host, grant.Token)
			if err != nil {
				t.Fatal(err)
			}
			responses := bufio.NewReader(conn)
			readStatus := func(want int) {
				t.Helper()
				resp, err := http.ReadResponse(responses, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != want {
					t.Fatalf("got %s, want status %d", resp.Status, want)
				}
			}
			readStatus(http.StatusContinue)
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			for {
				probe, err := dialer.DialContext(ctx, "tcp", u.Host)
				if errors.Is(err, syscall.ECONNREFUSED) {
					break
				}
				if err == nil {
					probe.Close()
				} else if !errors.Is(err, syscall.ECONNRESET) {
					t.Fatal(err)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, err := fmt.Fprint(conn, "{}"); err != nil {
				t.Fatal(err)
			}
			readStatus(http.StatusBadRequest)
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSnapshotGoSettings(t *testing.T) {
	repo := testrepo.New(t)
	testrepo.Write(t, repo, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, repo, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	base := testrepo.Tree(t, repo)
	testrepo.Write(t, repo, "dep/dep.go", "package dep\nconst Version = 2\n")

	bin := t.TempDir()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	testrepo.Write(t, bin, "goenv", "GOPRIVATE=private.example.org\n")
	t.Setenv("GOENV", filepath.Join(bin, "goenv"))
	t.Setenv("GOPRIVATE", "")
	t.Setenv("VENDORSEAL_TEST_GO", goBin)
	testrepo.Write(t, bin, "go", `#!/bin/sh
set -eu
case "$2" in
	edit) test "$GOENV,$GOPROXY,$GONOPROXY,$GOSUMDB" = off,off,none,off ;;
	vendor) test "$("$VENDORSEAL_TEST_GO" env GOPRIVATE)" = private.example.org ;;
esac
exec "$VENDORSEAL_TEST_GO" "$@"
`)
	if err := os.Chmod(filepath.Join(bin, "go"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out := snapshotReport(t, repo, base); !strings.Contains(out, "+const Version = 2") {
		t.Fatalf("dependency change missing from review:\n%s", out)
	}
}

func TestSnapshotProcessCleanup(t *testing.T) {
	if flag.Arg(0) == "-print" {
		os.Args = append(os.Args[:1], flag.Args()...)
		main()
		return
	}
	dir := testrepo.New(t)
	testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
	testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
	testrepo.Write(t, dir, ".gitignore", "local.txt\n")
	testrepo.Write(t, dir, "local.txt", "ignored fixture\n")
	testrepo.Write(t, dir, "dep/dep.go", "package dep\n"+strings.Repeat("// enough output to fill a pipe\n", 32000))
	for _, name := range []string{"broken pipe", "interrupt", "terminate"} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			ready := filepath.Join(t.TempDir(), "ready")
			if name != "broken pipe" {
				// Pause the Go subprocess after the working copy is complete.
				// Keep its pipes open in a child too, as a real Go build can.
				bin := t.TempDir()
				testrepo.Write(t, bin, "go", "#!/bin/sh\nset -eu\ntest -f local.txt\ntouch \"$VENDORSEAL_TEST_READY\"\nsleep 60 &\nwait\n")
				if err := os.Chmod(filepath.Join(bin, "go"), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("VENDORSEAL_TEST_READY", ready)
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSnapshotProcessCleanup$", "--", "-print", dir)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var diagnostic strings.Builder
			cmd.Stderr = &diagnostic
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cancel()
					cmd.Wait()
				}
			}()
			wantExit := 1
			if name == "broken pipe" {
				line, err := bufio.NewReader(stdout).ReadString('\n')
				if err != nil || !strings.HasPrefix(line, "Base:") {
					t.Fatalf("first output line %q, %v", line, err)
				}
				if err := stdout.Close(); err != nil {
					t.Fatal(err)
				}
				wantExit = 128 + int(syscall.SIGPIPE)
			} else {
				for {
					if _, err := os.Stat(ready); err == nil {
						break
					} else if !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if ctx.Err() != nil {
						t.Fatal("timed out waiting for snapshot generation")
					}
					time.Sleep(5 * time.Millisecond)
				}
				sig := syscall.SIGINT
				if name == "terminate" {
					sig = syscall.SIGTERM
				}
				if err := cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			}
			err = cmd.Wait()
			if ctx.Err() != nil || cmd.ProcessState.ExitCode() != wantExit {
				t.Fatalf("exit %v, want %d: %s", err, wantExit, diagnostic.String())
			}
			if entries, err := filepath.Glob(filepath.Join(tmp, "vendorseal-*")); err != nil || len(entries) != 0 {
				t.Fatalf("temporary files after %s: %v, %v", name, entries, err)
			}
		})
	}
}
