package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/review"
)

func TestRunWeb(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, w := io.Pipe()
	defer out.Close()
	r := &review.Session{Dir: t.TempDir()}
	done := make(chan error, 1)
	go func() {
		err := Run(ctx, r, Options{Base: "main", NoBrowser: true, Stdout: w, Stderr: io.Discard})
		w.CloseWithError(err)
		done <- err
	}()

	banner := bufio.NewReader(out)
	line, err := banner.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address, ok := strings.CutPrefix(strings.TrimSpace(line), "Open ")
	u, err := url.Parse(address)
	if err != nil || !ok || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Port() == "0" || u.Path != "/_open" || u.Fragment == "" {
		t.Fatalf("unexpected review address in %q", line)
	}
	if _, err := banner.ReadString('\n'); err != nil {
		t.Fatal(err)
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
	if err := json.NewDecoder(resp.Body).Decode(&index); err != nil || resp.StatusCode != http.StatusOK || string(index["base"]) != `"main"` {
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
	if resp, err := client.Get(address); err == nil {
		resp.Body.Close()
		t.Fatal("web server still accepts requests after shutdown")
	}
}

func TestWebShutdownDrainsHandlers(t *testing.T) {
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

func TestWebSession(t *testing.T) {
	const host, prefix = "127.0.0.1:43210", "/_vendorseal"
	access := newWebAccess("github.com/henvic/example")
	api := newWebAPI(t.Context(), &review.Session{Dir: t.TempDir()}, "", "")
	handler := webHandler(api, host, access)
	icon, err := webAssets.ReadFile("static/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, host, path, origin string
		status                     int
	}{
		{"GET", host, "/github.com/henvic/example/modules", "", 200},
		{"GET", host, "/github.com/henvic/example/files/dir/index.html", "", 200},
		{"GET", host, "/github.com/henvic/example/unlisted", "", 404},
		{"GET", host, "/other/modules", "", 404},
		{"GET", host, "/_open", "", 200},
		{"GET", host, prefix + "/routes.js", "", 200},
		{"GET", host, prefix + "/app.js", "", 200},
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
	const host = "127.0.0.1:43210"
	access := newWebAccess("example.org/my project")
	handler := webHandler(&webAPI{}, host, access)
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
	if request("GET", "/example.org/my%20project/files/pkg/index.html", "").Code != 200 {
		t.Fatal("deep link failed")
	}
	next := newWebAccess("example.org/my project")
	handler = webHandler(&webAPI{}, host, next)
	if request("POST", open, ticket).Code != 401 {
		t.Fatal("new listener accepted a previous review's launch link")
	}
	if request("POST", "/_vendorseal/api/notes", access.token).Code != 401 {
		t.Fatal("new listener accepted a previous review's token")
	}
}
