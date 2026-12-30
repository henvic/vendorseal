package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/review"
	"github.com/henvic/vendorseal/internal/testrepo"
)

func TestRunWeb(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, w := io.Pipe()
	defer out.Close()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	base := testrepo.Tree(t, dir)
	var diagnostics strings.Builder
	done := make(chan error, 1)
	go func() {
		err := Run(ctx, dir, Options{Base: base, NoBrowser: true, SkipCapslock: true, SkipGovulncheck: true, Env: testReviewEnv(), ConfigDir: t.TempDir(), CacheDir: t.TempDir(), Stdout: w, Stderr: &diagnostics})
		w.CloseWithError(err)
		done <- err
	}()

	banner := bufio.NewReader(out)
	line, err := banner.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address := strings.TrimSuffix(line, "\n")
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Port() == "0" || u.Path != "/_open" || u.Fragment == "" {
		t.Fatalf("unexpected review address in %q", line)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	origin := "http://" + u.Host
	open, err := http.NewRequest(http.MethodPost, origin+"/_vendorseal/open", nil)
	if err != nil {
		t.Fatal(err)
	}
	open.Header.Set("Authorization", "Bearer "+u.Fragment)
	open.Header.Set("Origin", origin)
	grant, err := client.Do(open)
	if err != nil {
		t.Fatal(err)
	}
	var access struct{ Token, Project string }
	err = json.NewDecoder(grant.Body).Decode(&access)
	grant.Body.Close()
	if err != nil || grant.StatusCode != 200 || access.Token == "" || access.Token == u.Fragment || access.Project == "" {
		t.Fatal("launch ticket exchange failed", err)
	}
	read, err := http.NewRequest(http.MethodGet, origin+"/_vendorseal/api/review", nil)
	if err != nil {
		t.Fatal(err)
	}
	read.Header.Set("Authorization", "Bearer "+access.Token)
	resp, err := client.Do(read)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var index map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&index); err != nil || resp.StatusCode != http.StatusOK || string(index["base"]) != `"`+base+`"` {
		t.Fatalf("unexpected review response: %s, %s, %v", resp.Status, index["base"], err)
	}
	var providers []json.RawMessage
	if err := json.Unmarshal(index["aiProviders"], &providers); err != nil || providers == nil {
		t.Fatalf("expected aiProviders array in /api/review, got %q", index["aiProviders"])
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("web server did not shut down on cancellation")
	}
	if rest, err := io.ReadAll(banner); err != nil || len(rest) != 0 {
		t.Fatalf("extra stdout %q, error %v", rest, err)
	}
	if got := diagnostics.String(); got != "Press Ctrl+C to stop the review server.\n" {
		t.Fatalf("unexpected diagnostics: %q", got)
	}
	if resp, err := client.Get(address); err == nil {
		resp.Body.Close()
		t.Fatal("web server still accepts requests after shutdown")
	}
}

func TestWebShutdownDrainsHandlers(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finish, release := context.WithCancel(t.Context())
	defer release()
	entered, readDone := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		_, _ = io.Copy(io.Discard, r.Body)
		close(readDone)
		<-finish.Done() // Model a handler still using its snapshot after client I/O.
	})
	const grace = 30 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- serveWeb(ctx, l, handler, grace) }()
	body, writer := io.Pipe()
	defer writer.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	go func() {
		resp, err := client.Post("http://"+l.Addr().String(), "application/octet-stream", body)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach the handler")
	}
	cancel()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown left the handler blocked on the client")
	}
	select {
	case err := <-done:
		t.Fatalf("server returned with a handler still using the review: %v", err)
	case <-time.After(grace):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not stop after the handler exited")
	}
}

func testWebHandler(api *webAPI, host string, access *webAccess) http.Handler {
	routes := http.NewServeMux()
	api.routes(routes)
	return webHandler(routes, host, access)
}

func TestProjectRootRedirect(t *testing.T) {
	t.Parallel()
	const host = "127.0.0.1:43210"
	for _, name := range []string{"github.com/henvic/pgxtutorial", "my project", "_open", "favicon.ico"} {
		access := newWebAccess(name)
		handler := webHandler(http.NewServeMux(), host, access)
		for _, path := range []string{access.project, access.project + "/"} {
			for _, method := range []string{"GET", "HEAD"} {
				req := httptest.NewRequest(method, "http://"+host+path, nil)
				if method == "GET" {
					req.Header.Set("Sec-Fetch-Site", "cross-site")
					req.Header.Set("Sec-Fetch-Mode", "navigate")
					req.Header.Set("Sec-Fetch-Dest", "document")
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				if w.Code != http.StatusFound || w.Header().Get("Location") != access.project+"/modules" {
					t.Errorf("%s %s: got %d redirect to %q", method, path, w.Code, w.Header().Get("Location"))
				}
			}
		}
		for _, path := range []string{"/_open", "/favicon.ico"} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+path, nil))
			if w.Code != http.StatusOK {
				t.Errorf("project %q shadows %s", name, path)
			}
		}
	}
}

func TestWebSession(t *testing.T) {
	t.Parallel()
	const host, prefix = "127.0.0.1:43210", "/_vendorseal"
	access := newWebAccess("github.com/henvic/example")
	api := openWebAPI(t.Context(), &review.Session{Project: review.Project{Dir: t.TempDir()}}, apiConfig{
		skipCapslock:    true,
		skipGovulncheck: true,
		target:          review.HostTarget(),
		configDir:       t.TempDir(),
		cacheDir:        t.TempDir(),
	})
	handler := testWebHandler(api, host, access)
	icon, err := webAssets.ReadFile("static/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, host, path, origin string
		status                     int
	}{
		{"GET", host, "/github.com/henvic/example/modules", "", 200},
		{"GET", host, "/github.com/henvic/example/vendor/dir/index.html", "", 200},
		{"GET", host, "/github.com/henvic/example/vendor", "", 200},
		{"GET", host, "/github.com/henvic/example/files/dir/index.html", "", 200},
		{"GET", host, "/github.com/henvic/example/unlisted", "", 404},
		{"GET", host, "/other/modules", "", 404},
		{"GET", host, "/_open", "", 200},
		{"GET", host, prefix + "/routes.js", "", 200},
		{"GET", host, prefix + "/app.js", "", 200},
		{"GET", host, prefix + "/models.js", "", 200},
		{"GET", host, prefix + "/style.css", "", 200},
		{"GET", host, prefix + "/favicon.svg", "", 200},

		{"GET", host, "/favicon.ico", "", 200},
		{"HEAD", host, "/favicon.ico", "", 200},
		{"POST", host, "/favicon.ico", "", 403},
		{"POST", host, "/favicon.ico", "http://" + host, 405},
		{"GET", "other.example", "/favicon.ico", "", 404},
		{"GET", host, prefix + "/api/review", "", 200},
		{"GET", host, "/api/review", "", 404},
		{"GET", host, prefix + "x/api/review", "", 404},
		{"GET", host, "/", "", 404},
		{"GET", host, prefix + "/go.mod", "", 404},
		{"GET", "other.example", prefix + "/api/review", "", 404},
		{"POST", host, prefix + "/api/notes", "", 403},
		{"POST", host, prefix + "/api/notes", "https://other.example", 403},
		{"POST", host, prefix + "/api/notes", "http://" + host, 400}, // invalid file ID reaches the API
		{"GET", host, prefix + "/api/ai-review", "", 405},
		{"POST", host, prefix + "/api/ai-review", "https://other.example", 403},
		{"POST", host, prefix + "/api/ai-review", "http://" + host, 400},
		{"POST", host, prefix + "/api/vulnerabilities", "", 403},
		{"POST", host, prefix + "/api/capabilities", "", 403},
	} {
		req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+access.token)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s %s from %q returned %d, want %d", tc.method, req.URL, tc.origin, w.Code, tc.status)
		}
		if w.Code == http.StatusOK && tc.method == "GET" && w.Body.Len() == 0 {
			t.Errorf("empty response from %s", tc.path)
		}
		if w.Code == http.StatusOK && strings.HasSuffix(tc.path, "/favicon.ico") {
			if !strings.HasPrefix(w.Header().Get("Content-Type"), "image/") {
				t.Errorf("unexpected icon content type %q", w.Header().Get("Content-Type"))
			}
			if tc.method == "GET" && !bytes.Equal(w.Body.Bytes(), icon) || tc.method == "HEAD" && w.Body.Len() != 0 {
				t.Errorf("incorrect icon body for %s %s", tc.method, tc.path)
			}
		}
	}
	for _, tc := range []struct {
		site string
		want int
	}{
		{"same-origin", http.StatusOK},
		{"none", http.StatusOK},
		{"same-site", http.StatusForbidden},
		{"cross-site", http.StatusForbidden},
	} {
		for _, path := range []string{prefix + "/api/review", "/favicon.ico"} {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			req.Header.Set("Authorization", "Bearer "+access.token)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("%s Sec-Fetch-Site %q returned %d, want %d", path, tc.site, w.Code, tc.want)
			}
		}
	}
}

func TestLaunchTicket(t *testing.T) {
	t.Parallel()
	const host = "127.0.0.1:43210"
	access := newWebAccess("example.org/my project")
	handler := testWebHandler(&webAPI{}, host, access)
	request := func(method, path, secret string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+path, nil)
		req.Header.Set("Origin", "http://"+host)
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	ticket := strings.TrimPrefix(access.launchLink(), "/_open#")
	for _, method := range []string{"GET", "HEAD", "POST"} {
		for _, secret := range []string{"", ticket, "stale"} {
			if got := request(method, "/_vendorseal/api/review", secret).Code; got != 401 {
				t.Errorf("%s protected API = %d", method, got)
			}
		}
	}
	const open = "/_vendorseal/open"
	for _, from := range []struct {
		host, origin, site string
		status             int
	}{
		{host, "", "", 403}, {host, "https://example.org", "", 403},
		{host, "http://" + host, "same-site", 403}, {"other.example", "http://" + host, "", 404},
	} {
		req := httptest.NewRequest("POST", "http://"+from.host+open, nil)
		req.Header.Set("Authorization", "Bearer "+ticket)
		req.Header.Set("Origin", from.origin)
		req.Header.Set("Sec-Fetch-Site", from.site)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != from.status {
			t.Errorf("launch from %+v: %d", from, w.Code)
		}
	}
	// Multiple tabs can open the same launch link concurrently.
	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- request("POST", open, ticket).Code }()
	}
	first, second := <-codes, <-codes
	if first != 200 || second != 200 {
		t.Fatalf("concurrent exchange returned %d and %d", first, second)
	}
	if access.project != "/example.org/my%20project" {
		t.Fatal(access.project)
	}
	if got := request("POST", "/_vendorseal/api/launch-link", ""); got.Code != 401 {
		t.Fatal(got.Code)
	}
	var link struct{ Path string }
	resp := request("POST", "/_vendorseal/api/launch-link", access.token)
	if err := json.Unmarshal(resp.Body.Bytes(), &link); err != nil || link.Path != "/_open#"+ticket {
		t.Fatalf("unexpected launch link: HTTP %d", resp.Code)
	}
	if request("POST", open, ticket).Code != 200 {
		t.Fatal("could not reopen the original launch link")
	}
	if request("GET", "/example.org/my%20project/vendor/pkg/index.html", "").Code != 200 {
		t.Fatal("deep link failed")
	}
	next := newWebAccess("example.org/my project")
	handler = testWebHandler(&webAPI{}, host, next)
	if request("POST", open, ticket).Code != 401 {
		t.Fatal("new listener accepted a previous review's launch link")
	}
	if request("POST", "/_vendorseal/api/notes", access.token).Code != 401 {
		t.Fatal("new listener accepted a previous review's token")
	}
}

func TestLaunchGuidance(t *testing.T) {
	t.Parallel()
	const missing = "go mod vendor: missing go.sum entry for module"
	comp := review.Comparison{Base: "main", Target: "feature", Range: "main...feature", MergeBase: true}
	for _, tc := range []struct {
		stage         review.Stage
		comp          review.Comparison
		details, want string
	}{
		{review.PreparingBase, review.Comparison{Base: "HEAD"}, missing, "Base HEAD"},
		{review.PreparingBase, comp, missing, "Merge base of main...feature"},
		{review.PreparingWorking, comp, missing, "Target feature"},
		{review.PreparingWorking, review.Comparison{}, "go work vendor: missing go.sum entry", "workspace member"},
		{review.PreparingWorking, review.Comparison{}, missing + "\nchecksum mismatch", "checksum mismatch"},
		{review.PreparingWorking, review.Comparison{}, "go.mod requires go >= 1.28", "newer Go toolchain"},
		{review.PreparingWorking, review.Comparison{}, "unknown revision v1.2.3", "Unknown dependency revision"},
		{review.PreparingWorking, review.Comparison{}, "dial tcp: no such host", "network connection"},
		{review.ComparingFiles, review.Comparison{}, "unexpected\n\tproblem", "unexpected\n  \tproblem"},
	} {
		issue := describeFailure(tc.stage, tc.comp, errors.New(tc.details)).issue
		if issue.Command != "" || issue.Details != tc.details || !strings.Contains(issue.message(), tc.want) {
			t.Errorf("%s: unexpected guidance %+v", tc.details, issue)
		}
	}
}

func TestLaunchProgress(t *testing.T) {
	t.Parallel()
	const host = "127.0.0.1:8080"
	access := newWebAccess("example.org/app")
	handler := webHandler(http.NewServeMux(), host, access)
	open := func(ticket string, want int) map[string]string {
		t.Helper()
		req := httptest.NewRequest("POST", "http://"+host+"/_vendorseal/open", nil)
		req.Header.Set("Origin", "http://"+host)
		req.Header.Set("Authorization", "Bearer "+ticket)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var data map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || w.Code != want {
			t.Fatalf("open: HTTP %d, %v", w.Code, err)
		}
		return data
	}
	access.progress(review.PreparingBase)
	if data := open("invalid", 401); data["project"] != "" || data["stage"] != "" {
		t.Fatal("invalid ticket revealed progress")
	}
	for _, stage := range []review.Stage{review.PreparingBase, review.PreparingWorking, review.ComparingFiles} {
		access.progress(stage)
		data := open(access.ticket, 200)
		if data["stage"] != string(stage) || data["project"] != access.project || data["token"] != "" {
			t.Fatalf("unexpected grant during %q", stage)
		}
	}
	access.loading.Store(nil)
	if data := open(access.ticket, 200); data["token"] != access.token || data["stage"] != "" {
		t.Fatal("ready review did not issue a grant")
	}
}

func TestServerLifecycleShutdown(t *testing.T) {
	t.Parallel()
	dir := testrepo.New(t)
	testrepo.EnsureModule(t, dir)
	testrepo.Write(t, dir, "vendor/dep.go", "package dep\n")
	base := testrepo.Tree(t, dir)
	userDir := t.TempDir()

	// Calling Shutdown before Run closes the bound listener and makes Run a no-op.
	srv, err := NewServer(t.Context(), dir, Options{
		Base: base, NoBrowser: true, SkipCapslock: true, SkipGovulncheck: true,
		Env: testReviewEnv(), ConfigDir: userDir, CacheDir: t.TempDir(), Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if srv.Addr() == "" || !strings.HasPrefix(srv.URL(), "http://"+srv.Addr()+"/_open#") {
		t.Fatalf("unexpected server addr=%q url=%q", srv.Addr(), srv.URL())
	}
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown before Run: %v", err)
	}
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := srv.Run(t.Context()); err != nil {
		t.Fatalf("Run after Shutdown: %v", err)
	}

	// Running and then calling Shutdown drains cleanly without dialing loopback.
	out, w := io.Pipe()
	defer out.Close()
	var stderr, debugLogs bytes.Buffer
	running, err := NewServer(t.Context(), dir, Options{
		Base: base, NoBrowser: true, SkipCapslock: true, SkipGovulncheck: true,
		Env: testReviewEnv(), ConfigDir: userDir, CacheDir: t.TempDir(),
		Logger: slog.New(slog.NewTextHandler(&debugLogs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Stdout: w, Stderr: &stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	runErr := make(chan error, 1)
	go func() {
		err := running.Run(t.Context())
		w.CloseWithError(err)
		runErr <- err
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("read launch URL: %v", err)
	}
	if strings.TrimSpace(line) != running.URL() {
		t.Fatalf("printed URL %q != running.URL() %q", strings.TrimSpace(line), running.URL())
	}
	if err := running.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned error after Shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit after Shutdown")
	}
	logged := debugLogs.String()
	if !strings.Contains(logged, "review server listening") || !strings.Contains(logged, "review server stopped") {
		t.Fatalf("expected server lifecycle debug logs, got %q", logged)
	}
	if strings.Contains(logged, running.access.ticket) || strings.Contains(logged, running.access.token) {
		t.Fatalf("debug logs leaked launch ticket or bearer token: %q", logged)
	}

	// Shutdown during NoBrowser initial preparation must also let Run exit cleanly.
	if runtime.GOOS != "windows" {
		bin := t.TempDir()
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		shim := filepath.Join(bin, "git")
		if err := os.WriteFile(shim+".path", []byte(gitPath+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		const script = `#!/bin/sh
if [ -e "$0.hold" ]; then
	: > "$0.ready"
	exec sleep 30
fi
IFS= read -r git < "$0.path" || exit 1
exec "$git" "$@"
`
		if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		prepEnv := testReviewEnv()
		prepEnv.Path = bin + string(os.PathListSeparator) + prepEnv.Path
		var prepOut bytes.Buffer
		preparing, err := NewServer(t.Context(), dir, Options{
			Base: base, NoBrowser: true, SkipCapslock: true, SkipGovulncheck: true,
			Env: prepEnv, ConfigDir: userDir, CacheDir: t.TempDir(), Stdout: &prepOut, Stderr: io.Discard,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shim+".hold", nil, 0600); err != nil {
			t.Fatal(err)
		}
		prepErr := make(chan error, 1)
		go func() { prepErr <- preparing.Run(t.Context()) }()
		for {
			if _, err := os.Stat(shim + ".ready"); err == nil {
				break
			}
			select {
			case err := <-prepErr:
				t.Fatalf("Run exited before preparation blocked: %v", err)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if err := preparing.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown during NoBrowser prepare: %v", err)
		}
		select {
		case err := <-prepErr:
			if err != nil {
				t.Fatalf("Run returned error when shut down during NoBrowser prepare: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not exit after Shutdown during NoBrowser prepare")
		}
		if prepOut.Len() != 0 {
			t.Fatalf("unexpected stdout before preparation finished: %q", prepOut.String())
		}
	}
}

func TestWebStaticModulesServed(t *testing.T) {
	t.Parallel()
	const host = "127.0.0.1:43210"
	access := newWebAccess("example.org/app")
	handler := webHandler(http.NewServeMux(), host, access)

	entryPattern := regexp.MustCompile(`<script\s+type="module"\s+src="/_vendorseal/([^"]+\.js)"`)
	matches := entryPattern.FindAllStringSubmatch(webShell, -1)
	if len(matches) != 1 {
		t.Fatalf("expected 1 module script entry in index.html, found %d", len(matches))
	}
	entry := matches[0][1]

	importPattern := regexp.MustCompile(`(?m)^import\s+\{[^}]*\}\s+from\s+"\./([^"]+\.js)";`)
	visited := map[string]bool{}
	visiting := map[string]bool{}
	var walk func(name string)
	walk = func(name string) {
		if visiting[name] {
			t.Fatalf("circular ES module import involving %s", name)
		}
		if visited[name] {
			return
		}
		visiting[name] = true
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+"/_vendorseal/"+name, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET /_vendorseal/%s: got status %d", name, w.Code)
		}
		ct := w.Header().Get("Content-Type")
		if !strings.Contains(ct, "javascript") {
			t.Fatalf("GET /_vendorseal/%s: unexpected Content-Type %q", name, ct)
		}
		for _, m := range importPattern.FindAllSubmatch(w.Body.Bytes(), -1) {
			walk(string(m[1]))
		}
		delete(visiting, name)
		visited[name] = true
	}
	walk(entry)
	entries, err := fs.ReadDir(webAssets, "static")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range entries {
		name := item.Name()
		if !strings.HasSuffix(name, ".js") || name == "open.js" {
			continue
		}
		if !visited[name] {
			t.Errorf("embedded static/%s is not imported by %s module graph", name, entry)
		}
	}
}
