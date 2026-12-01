package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestRunWeb(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, w := io.Pipe()
	defer out.Close()
	r := &review{dir: t.TempDir()}
	done := make(chan error, 1)
	go func() {
		err := runWeb(ctx, r, "main", "", 0, true, w, io.Discard)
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
	if err != nil || !ok || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Port() == "0" || u.Path == "/" {
		t.Fatalf("unexpected review address in %q", line)
	}
	if _, err := banner.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(address + "api/review")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var index webIndex
	if err := json.NewDecoder(resp.Body).Decode(&index); err != nil || resp.StatusCode != http.StatusOK || index.Base != "main" {
		t.Fatalf("unexpected review response: %s, %+v, %v", resp.Status, index, err)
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

func TestWebSession(t *testing.T) {
	const host, prefix = "127.0.0.1:43210", "/test-session"
	api := newWebAPI(t.Context(), &review{dir: t.TempDir()}, "", "")
	handler := webHandler(api, host, prefix)
	icon, err := webAssets.ReadFile("web/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, host, path, origin string
		status                     int
	}{
		{"GET", host, prefix + "/", "", 200},
		{"GET", host, prefix + "/app.js", "", 200},
		{"GET", host, prefix + "/style.css", "", 200},
		{"GET", host, prefix + "/favicon.svg", "", 200},
		{"GET", host, prefix + "/favicon.ico", "", 200},
		{"GET", host, "/favicon.ico", "", 200},
		{"HEAD", host, "/favicon.ico", "", 200},
		{"POST", host, "/favicon.ico", "", 405},
		{"GET", "other.example", "/favicon.ico", "", 404},
		{"GET", host, prefix + "/api/review", "", 200},
		{"GET", host, "/api/review", "", 404},
		{"GET", host, "/", "", 404},
		{"GET", host, prefix + "/go.mod", "", 404},
		{"GET", "other.example", prefix + "/api/review", "", 404},
		{"POST", host, prefix + "/api/notes", "", 403},
		{"POST", host, prefix + "/api/notes", "https://other.example", 403},
		{"POST", host, prefix + "/api/notes", "http://" + host, 400}, // invalid file ID reaches the API
		{"GET", host, prefix + "/api/ai-review", "", 405},
		{"POST", host, prefix + "/api/ai-review", "https://other.example", 403},
		{"POST", host, prefix + "/api/ai-review", "http://" + host, 400},
	} {
		req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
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
}

func TestWebUsage(t *testing.T) {
	var help strings.Builder
	if err := run([]string{"web", "-h"}, false, io.Discard, &help); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"vendorseal web", "-base", "-module", "-port", "-no-open"} {
		if !strings.Contains(help.String(), flag) {
			t.Errorf("missing %q in web help", flag)
		}
	}
	for _, args := range [][]string{{"web", "-port", "65536"}, {"web", "-print"}, {"web", "one", "two"}} {
		if _, ok := run(args, false, io.Discard, io.Discard).(usageError); !ok {
			t.Errorf("expected usage error for %q", args)
		}
	}
}
