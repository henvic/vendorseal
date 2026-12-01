package main

import (
	"context"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html web/style.css web/app.js web/vendorseal.svg web/favicon.ico
var webAssets embed.FS

func runWeb(ctx context.Context, r *review, base, module string, port int, noOpen bool, out, stderr io.Writer) error {
	api := newWebAPI(ctx, r, base, module)
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("open local review server: %w", err)
	}
	defer listener.Close()
	host := listener.Addr().String()
	prefix := "/" + rand.Text()
	url := "http://" + host + prefix + "/"
	if _, err := fmt.Fprintf(out, "Open %s\nPress Ctrl+C to stop the review server.\n", url); err != nil {
		return err
	}
	server := &http.Server{
		Handler:           webHandler(api, host, prefix),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       time.Minute,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	opened := make(chan error, 1)
	if !noOpen {
		go func() { opened <- openBrowser(url) }()
	}
	for {
		select {
		case err := <-opened:
			if err != nil {
				fmt.Fprintf(stderr, "Could not open a browser (%s). Open the URL above.\n", safeText(err.Error()))
			}
		case <-ctx.Done():
			shutdownErr := server.Shutdown(context.Background())
			if err := <-served; !errors.Is(err, http.ErrServerClosed) {
				return errors.Join(err, shutdownErr)
			}
			return shutdownErr
		case err := <-served:
			return errors.Join(err, server.Shutdown(context.Background()))
		}
	}
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Run()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Run()
	default:
		return exec.Command("xdg-open", url).Run()
	}
}

func webHandler(api *webAPI, host, prefix string) http.Handler {
	mux := http.NewServeMux()
	api.routes(mux)
	for route, name := range map[string]string{"/{$}": "index.html", "/style.css": "style.css", "/app.js": "app.js", "/favicon.svg": "vendorseal.svg", "/favicon.ico": "favicon.ico"} {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, webAssets, "web/"+name)
		})
	}
	review := http.StripPrefix(prefix, mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		// Older browsers look for the icon at the origin root.
		if r.Host == host && r.URL.Path == "/favicon.ico" {
			mux.ServeHTTP(w, r)
			return
		}
		if r.Host != host || !strings.HasPrefix(r.URL.Path, prefix+"/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != "http://"+host {
			http.Error(w, "This action must be requested from the local review.", http.StatusForbidden)
			return
		}
		review.ServeHTTP(w, r)
	})
}
