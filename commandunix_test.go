//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestScanInterrupt(t *testing.T) {
	if flag.Arg(0) == "scan" {
		os.Args = append(os.Args[:1], flag.Args()...)
		main()
		return
	}
	t.Parallel()
	dir, base := scanFixture(t)
	for _, format := range []string{"text", "jsonl"} {
		t.Run(format, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if strings.Contains(string(body), "a.example/lib/a.go") {
					io.WriteString(w, firstReview)
					return
				}
				close(started)
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			defer server.Close()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestScanInterrupt$", "--", "scan", "--base", base,
				"--provider", "local", "--model", "test", "--format", format, "--fail-on-red-flags", dir)
			cmd.Env = append(cmd.Environ(), "VENDORSEAL_LOCAL_URL="+server.URL, "VENDORSEAL_LOCAL_API_KEY=")
			var out, diag strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &diag
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Error(err)
					cancel()
				}
			case <-ctx.Done():
				t.Error("second review did not start")
			}
			err := cmd.Wait()
			wantDiag := ""
			if format == "jsonl" {
				wantDiag = "\nScan interrupted.\n"
			}
			if ctx.Err() != nil || cmd.ProcessState.ExitCode() != 130 || strings.Count(out.String(), "First finding.") != 1 ||
				diag.String() != wantDiag {
				t.Fatalf("interrupted scan: %v, stdout=%s, stderr=%s", err, &out, &diag)
			}
			if format == "text" {
				if !strings.HasSuffix(out.String(), "\nScan interrupted.\nFiles: 2 changed, 1 reviewed, 0 excluded\nFindings: 1 · Red flags: 1\n") {
					t.Fatalf("interrupted text summary: %s", &out)
				}
				return
			}
			lines := strings.Split(out.String(), "\n")
			var summary struct {
				Type         string
				FindingCount int
				scanSummary
			}
			if len(lines) != 3 || !json.Valid([]byte(lines[0])) || json.Unmarshal([]byte(lines[1]), &summary) != nil ||
				summary.Type != "summary" || summary.Reviewed != 1 || summary.FindingCount != 1 ||
				summary.RedFlags != 1 || summary.Error != "scan interrupted" {
				t.Fatalf("interrupted JSONL: %s", &out)
			}
		})
	}
}

func TestWebSignals(t *testing.T) {
	if flag.Arg(0) == "serve" {
		os.Args = append(os.Args[:1], flag.Args()[1:]...)
		main()
		return
	}
	t.Parallel()
	dir := t.TempDir()
	testrepo.Git(t, dir, "init", "-q")
	testrepo.Write(t, dir, "go.mod", "module example.org/app\n")
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")

	bin := t.TempDir()
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pathEnv := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	for _, tc := range []struct {
		sig       os.Signal
		noBrowser bool
	}{{os.Interrupt, false}, {syscall.SIGTERM, true}} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWebSignals$", "--", "serve", "-skip=capslock,govulncheck")
			if tc.noBrowser {
				cmd.Args = append(cmd.Args, "-no-browser")
			}
			cmd.Dir = dir
			cmd.Env = append(cmd.Environ(), "PATH="+pathEnv, "TERM=dumb")
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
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
			u, err := url.Parse(strings.TrimSuffix(line, "\n"))
			if err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(stderr)
			expectStatus := func(want string) {
				t.Helper()
				if !scanner.Scan() || !strings.Contains(scanner.Text(), want) || strings.Contains(scanner.Text(), u.Fragment) {
					t.Fatalf("expected %q on stderr, got %q (%v)", want, scanner.Text(), scanner.Err())
				}
			}
			if !tc.noBrowser {
				expectStatus("Opening browser")
			}
			expectStatus("Ctrl+C")
			if !tc.noBrowser {
				// A failed browser launch must leave the printed URL usable.
				expectStatus("Open the launch URL manually")
			}
			origin := "http://" + u.Host
			redeem, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/_vendorseal/open", nil)
			if err != nil {
				t.Fatal(err)
			}
			redeem.Header.Set("Authorization", "Bearer "+u.Fragment)
			redeem.Header.Set("Origin", origin)
			var grant struct{ Token, Stage, Error string }
			for grant.Token == "" {
				response, err := http.DefaultClient.Do(redeem)
				if err != nil {
					t.Fatal(err)
				}
				err = json.NewDecoder(response.Body).Decode(&grant)
				response.Body.Close()
				if err != nil || grant.Error != "" || grant.Token == "" && (tc.noBrowser || grant.Stage == "") {
					t.Fatal("could not authorize test review", err, grant.Error)
				}
				if grant.Token == "" {
					time.Sleep(10 * time.Millisecond)
				}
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
			if err := cmd.Process.Signal(tc.sig); err != nil {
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
	if flag.Arg(0) == "scan" {
		os.Args = append(os.Args[:1], flag.Args()...)
		main()
		return
	}
	t.Parallel()
	for _, name := range []string{"broken pipe", "interrupt", "terminate"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := testrepo.New(t)
			testrepo.Write(t, dir, "go.mod", testrepo.GoMod("v1.0.0", "./dep"))
			testrepo.Write(t, dir, "app.go", "package app\nimport _ \""+testrepo.Module+"\"\n")
			testrepo.Write(t, dir, ".gitignore", "local.txt\n")
			testrepo.Write(t, dir, "local.txt", "ignored fixture\n")
			tmp := t.TempDir()
			ready := filepath.Join(t.TempDir(), "ready")
			var extraEnv []string
			extraEnv = append(extraEnv, "TMPDIR="+tmp)
			if name == "broken pipe" {
				testrepo.Write(t, dir, "dep/dep.go", "package dep\nimport \"embed\"\n//go:embed assets\nvar assets embed.FS\n")
				seg := strings.Repeat("a", 150)
				prefix := "dep/assets/" + seg + "/" + seg + "/" + seg + "/" + seg
				for i := range 150 {
					testrepo.Write(t, dir, fmt.Sprintf("%s-%03d.bin", prefix, i), "\x00")
				}
			} else {
				// Pause the Go subprocess after the working copy is complete.
				// Keep its pipes open in a child too, as a real Go build can.
				bin := t.TempDir()
				testrepo.Write(t, bin, "go", "#!/bin/sh\nset -eu\ntest -f local.txt\ntouch \"$VENDORSEAL_TEST_READY\"\nsleep 60 &\nwait\n")
				if err := os.Chmod(filepath.Join(bin, "go"), 0700); err != nil {
					t.Fatal(err)
				}
				extraEnv = append(extraEnv,
					"VENDORSEAL_TEST_READY="+ready,
					"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSnapshotProcessCleanup$", "--", "scan", "--dry-run", "--provider", "codex", "--model", "default", dir)
			cmd.Env = append(cmd.Environ(), extraEnv...)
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
				if err != nil || !strings.HasPrefix(line, "Dry run") {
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
				wantExit = 128 + int(sig)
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
