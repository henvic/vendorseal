package ai

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henvic/vendorseal/internal/review"
)

func TestLocalURL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"":                             "http://127.0.0.1:11434/v1/models",
		"http://localhost:1234/":       "http://localhost:1234/v1/models",
		"https://LOCALHOST:8443/":      "https://localhost:8443/v1/models",
		"http://[::1]:8080/v1/":        "http://[::1]:8080/v1/models",
		"https://127.0.0.2/llama/v1":   "https://127.0.0.2/llama/v1/models",
		"http://127.0.0.1:011434/./v1": "http://127.0.0.1:11434/v1/models",
		"http://127.0.0.1:11434//":     "http://127.0.0.1:11434/v1/models",
	} {
		u, err := localURL(raw)
		if err != nil || u.JoinPath("models").String() != want {
			t.Errorf("localURL(%q) = %v, %v, want catalog %s", raw, u, err, want)
		}
	}
	for _, raw := range []string{
		"file:///tmp/socket", "127.0.0.1:1234", "http://0.0.0.0", "http://[::]", "https://example.org",
		"http://localhost.example.org", "http://127.0.0.1@other.example", "http://192.168.1.1:8080/v1",
		"http://127.0.0.1:0/v1", "http://127.0.0.1:65536/v1",
		"http://user:secret@localhost/", "http://localhost/?secret", "http://localhost/#secret", "http://%secret",
	} {
		if _, err := localURL(raw); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("localURL(%q) error = %v", raw, err)
		}
	}
	tr := localTransport()
	if tr.Proxy != nil || !tr.DisableKeepAlives || tr.TLSHandshakeTimeout == 0 {
		t.Fatalf("unexpected localTransport defaults: proxy=%v keepAlives=%v tlsTimeout=%v", tr.Proxy != nil, !tr.DisableKeepAlives, tr.TLSHandshakeTimeout)
	}
	for _, addr := range []string{"example.org:443", "192.168.1.1:8080", "0.0.0.0:11434"} {
		if _, err := tr.DialContext(t.Context(), "tcp", addr); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("localTransport.DialContext(%q) = %v, want loopback error", addr, err)
		}
	}
}

func TestLocalDiscovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := &Client{
		Env: Env{OpenAIAPIKey: "cloud-key"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatalf("unexpected %s %s", r.Method, r.URL)
			return nil, nil
		}),
	}
	want := Provider{ID: "local", Name: "Local", Auth: "Local server", RequiresModel: true}
	probes := []Provider{
		{ID: "ollama", Name: "Ollama", Auth: "Local server", RequiresModel: true, AutoDiscover: true},
		{ID: "lmstudio", Name: "LM Studio", Auth: "Local server", RequiresModel: true, AutoDiscover: true},
	}
	got := client.Providers(dir)
	if slices.Contains(got, want) || !slices.Contains(got, probes[0]) || !slices.Contains(got, probes[1]) {
		t.Fatalf("default discovery candidates = %+v", got)
	}
	client.Env.LocalURL = "http://127.0.0.1:1234/v1"
	if got := client.Providers(dir); len(got) <= 1 || !slices.Contains(got, want) {
		t.Fatalf("configured providers = %+v", got)
	}
	client.Env.LocalURL = ""
	client.LocalOnly = true
	if got := client.Providers(dir); !slices.Equal(got, probes) {
		t.Fatalf("local providers = %+v", got)
	}
	if _, err := client.Models(t.Context(), dir, "openai"); err == nil {
		t.Fatal("allowed cloud model lookup in local-only mode")
	}
	if _, err := client.runProviderModel(t.Context(), dir, "codex", &modelSelection{requested: "test"}, []byte("diff")); err == nil {
		t.Fatal("allowed cloud review in local-only mode")
	}
	for _, provider := range []string{"local", "ollama", "lmstudio"} {
		if client.CLIAuthWarning(provider) != "" {
			t.Errorf("unexpected CLI warning for %s", provider)
		}
		for _, id := range []string{"", "model:cloud", "model:1b-cloud", "model:CLOUD"} {
			if _, err := client.runProviderModel(t.Context(), dir, provider, &modelSelection{requested: id}, []byte("diff")); err == nil {
				t.Errorf("accepted %s model %q", provider, id)
			}
		}
	}
	client.Env.LocalURL = "https://example.org"
	if got := client.Providers(dir); len(got) != 3 || got[0].ID != "local" || got[0].Unavailable == "" || !slices.Equal(got[1:], probes) {
		t.Errorf("invalid local URL enabled a provider: %+v", got)
	}
	if _, err := client.Models(t.Context(), dir, "local"); err == nil {
		t.Error("accepted a remote catalog")
	}
}

func TestLocalModelServers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id, origin, catalog, response, request string
		want                                   []Model
	}{
		{
			id: "ollama", origin: "http://127.0.0.1:11434", catalog: "/api/tags", request: "llama3.2",
			response: `{"models":[
				{"name":"llama3.2:latest","model":"llama3.2:latest"},
				{"name":"llama3.2:latest"},{"name":"coder:7b"},{"model":"other/model:8b"},
				{"name":"model:cloud"},{"model":"model:80b-cloud"},{"name":"model:cloud","model":"alias"},
				{"name":"remote-alias","remote_host":"https://example.org"},
				{"name":"another-alias","remote_model":"remote"},{"name":"bad id"}
			]}`,
			want: []Model{{"llama3.2:latest", "llama3.2:latest"}, {"coder:7b", "coder:7b"}, {"other/model:8b", "other/model:8b"}},
		},
		{
			id: "lmstudio", origin: "http://127.0.0.1:1234", catalog: "/api/v1/models", request: "coder:7b",
			response: `{"models":[
				{"type":"llm","key":"org/model","display_name":"A model","loaded_instances":[]},
				{"type":"llm","key":"org/coder","display_name":"Org Coder","loaded_instances":[{"id":"org/coder"},{"id":"coder:7b"},{"id":"other-instance"}]},
				{"type":"embedding","key":"embed"},{"type":"decision","key":"other"},{"type":"llm","key":"bad id"}
			]}`,
			want: []Model{{"org/coder", "Org Coder"}, {"coder:7b", "coder:7b"}, {"other-instance", "other-instance"}, {"org/model", "A model"}},
		},
	} {
		t.Run(tc.id, func(t *testing.T) {
			posts, catalogs := 0, 0
			chatPath := "/v1/chat/completions"
			if tc.id == "ollama" {
				chatPath = "/api/chat"
			}
			c := &Client{
				LocalOnly: true,
				Env:       Env{LocalURL: "http://127.0.0.1:9876/custom", LocalAPIKey: "private", OpenAIAPIKey: "cloud", CodexAPIKey: "cloud"},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
						t.Error("sent a credential to an auto-discovered server")
					}
					var data string
					switch r.Method + " " + r.URL.String() {
					case "GET " + tc.origin + tc.catalog:
						catalogs++
						if catalogs == 1 {
							if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > time.Second {
								t.Error("discovery has no short timeout")
							}
						} else if deadline, ok := r.Context().Deadline(); ok && time.Until(deadline) <= time.Second {
							t.Error("review pre-flight catalog reused the 1s discovery timeout")
						}
						if r.Body != nil && r.Body != http.NoBody {
							t.Error("sent data during discovery")
						}
						data = tc.response
					case "POST " + tc.origin + chatPath:
						posts++
						var req struct {
							Model    string
							Messages []struct{ Content string }
						}
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != tc.request || len(req.Messages) != 2 || req.Messages[1].Content != "diff" {
							t.Fatalf("unexpected chat request: %+v, %v", req, err)
						}
						data = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}]}`
						if tc.id == "ollama" {
							data = `{"done":true,"done_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}`
						}
					default:
						t.Fatalf("unexpected request %s %s", r.Method, r.URL)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
				}),
			}
			models, err := c.Models(t.Context(), "", tc.id)
			if err != nil || !slices.Equal(models, tc.want) || posts != 0 {
				t.Fatalf("discovered %+v, posts=%d, error=%v", models, posts, err)
			}
			if tc.id == "ollama" {
				reviewCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if _, err := c.runProviderModel(reviewCtx, "", tc.id, &modelSelection{requested: "remote-alias"}, []byte("diff")); err == nil || posts != 0 {
					t.Fatalf("remote alias: posts=%d, error=%v", posts, err)
				}
				c.Env.LocalURL = ""
				if _, err := c.runProviderModel(reviewCtx, "", "local", &modelSelection{requested: "remote-alias"}, []byte("diff")); err == nil || posts != 0 {
					t.Fatalf("default local remote alias: posts=%d, error=%v", posts, err)
				}
			}
			reviewCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			selection := &modelSelection{requested: tc.request, apiOnly: true}
			out, err := c.runProviderModel(reviewCtx, "", tc.id, selection, []byte("diff"))
			if err != nil || string(out) != `{"findings":[]}` || selection.name() != tc.request || posts != 1 {
				t.Errorf("review = %q, model=%q, posts=%d, error=%v", out, selection.name(), posts, err)
			}
		})
	}
}

func TestLocalDiscoveryFailures(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"ollama", "lmstudio"} {
		p, _ := lookupProviderAdapter(id)
		for _, data := range []string{`{"data":[{"id":"unrelated-service"}]}`, `not json`} {
			if models, err := p.parseModels([]byte(data), false); err == nil || len(models) != 0 {
				t.Errorf("%s accepted %s: %v", id, data, models)
			}
		}
		for _, data := range []string{`{"models":[]}`, `{"models":[{"name":"model:cloud","type":"embedding","key":"embed"}]}`} {
			if models, err := p.parseModels([]byte(data), false); err != nil || models == nil || len(models) != 0 {
				t.Errorf("%s empty catalog = %+v, %v", id, models, err)
			}
		}
		offline := &Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})}
		if models, err := offline.Models(t.Context(), "", id); err != nil || models == nil || len(models) != 0 {
			t.Errorf("%s offline discovery = %+v, %v", id, models, err)
		}
		if _, err := offline.runProviderModel(t.Context(), "", id, &modelSelection{requested: "test"}, []byte("diff")); !errors.Is(err, errLocalOffline) {
			t.Errorf("%s offline review error = %v", id, err)
		}
		calls := 0
		client := &Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://example.org/"}}, Body: http.NoBody}, nil
		})}
		if _, err := client.Models(t.Context(), "", id); err == nil || calls != 1 {
			t.Errorf("%s discovery redirect: calls=%d, error=%v", id, calls, err)
		}
		expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		timedOut := &Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, r.Context().Err()
		})}
		if _, err := timedOut.Models(expired, "", id); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s caller deadline exceeded = %v, want context.DeadlineExceeded", id, err)
		}
	}
}

func TestLocalReview(t *testing.T) {
	t.Parallel()
	const model = "qwen2.5-coder:7b"
	const patch = "@@ -0,0 +1 @@\n+package dep\n"
	change := review.Change{Path: "vendor/example.org/dep/a.go", Module: "example.org/dep", Status: "A"}
	view := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	opts := Options{Provider: "local", Model: model, APIOnly: true}
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			var paths []string
			if batch {
				paths = []string{"example.org/dep/a.go", "example.org/dep/b.go"}
			}
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != "http://127.0.0.1:8080/v1/chat/completions" ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected local request %s %s, headers %v", r.Method, r.URL, r.Header)
				}
				var req struct {
					Model    string
					Stream   bool
					Tools    json.RawMessage
					Messages []struct{ Role, Content string }
					Format   struct {
						Type       string
						JSONSchema struct {
							Name   string
							Strict bool
							Schema json.RawMessage
						} `json:"json_schema"`
					} `json:"response_format"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if req.Model != model || req.Stream || req.Tools != nil || len(req.Messages) != 2 ||
					req.Messages[0].Role != "system" || req.Messages[0].Content != reviewInstructions ||
					req.Messages[1].Role != "user" || !strings.Contains(req.Messages[1].Content, "+package dep") ||
					strings.Contains(req.Messages[1].Content, `"files"`) != batch {
					t.Fatal("unexpected local review request")
				}
				want, _ := json.Marshal(findingsJSONSchema(paths))
				schema := req.Format.JSONSchema
				if req.Format.Type != "json_schema" || schema.Name != "vendorseal_findings" || !schema.Strict || !bytes.Equal(schema.Schema, want) {
					t.Errorf("unexpected format %+v", req.Format)
				}
				file := ""
				if batch {
					file = `"file":"example.org/dep/a.go",`
				}
				content := `{"findings":[{` + file + `"side":"new","start":1,"end":1,"comment":"Fixture.","redFlag":false}]}`
				response := fmt.Sprintf(`{"model":"resolved:7b","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q,"reasoning_content":"private"}}]}`, content)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
			})
			client := &Client{Env: Env{LocalURL: "http://127.0.0.1:8080/v1", OpenAIAPIKey: "never-send", CodexAPIKey: "never-send"}, Transport: transport}
			var notes []review.Note
			var used string
			var err error
			if batch {
				var b Batch
				for id, path := range paths {
					c := change
					c.Path = "vendor/" + path
					if _, err := b.Append(id, c, view, nil); err != nil {
						t.Fatal(err)
					}
				}
				byID, reported, reviewErr := client.ReviewBatch(t.Context(), "", opts, b)
				notes, used, err = byID[0], reported, reviewErr
			} else {
				notes, used, err = client.ReviewFile(t.Context(), "", opts, change, view, nil)
			}
			if err != nil || used != "resolved:7b" || len(notes) != 1 || notes[0].Tool != "local" || notes[0].Model != used || notes[0].Comment != "Fixture." {
				t.Fatalf("review = %+v, %q, %v", notes, used, err)
			}
		})
	}
}

func TestLocalReviewFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{307, "private", "HTTP 307"},
		{400, "private", "JSON schema"},
		{401, "private", "VENDORSEAL_LOCAL_API_KEY"},
		{404, "private", "model not found"},
		{500, "private", "HTTP 500"},
		{200, strings.Repeat("x", 4*outputLimit+1), "oversized"},
		{200, `{"error":"private"}`, "invalid local"},
		{200, `{"error":"private","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"private"}}]}`, "invalid local"},
		{200, `{"choices":[]}`, "invalid local"},
		{200, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"private"}}]}`, "truncated"},
		{200, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"private","tool_calls":[{}]}}]}`, "complete text"},
		{200, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"private","refusal":"private"}}]}`, "complete text"},
	} {
		calls := 0
		c := &Client{Env: Env{LocalURL: "http://127.0.0.1:8080/v1"}, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://example.org/"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		_, err := c.runProviderModel(t.Context(), "", "local", &modelSelection{requested: "test"}, []byte("diff"))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private") || calls != 1 {
			t.Errorf("HTTP %d: error %v after %d calls, want %q", tc.status, err, calls, tc.want)
		}
	}
	for _, tc := range []struct {
		status int
		body   string
	}{
		{400, `{"error":"Cannot truncate prompt with n_keep (5000) >= n_ctx (4096)"}`},
		{400, `{"error":{"message":"This model's maximum context length is 4096 tokens. However, you requested 5120 tokens"}}`},
		{400, `{"error":{"type":"exceed_context_size_error"}}`},
		{500, `{"error":{"message":"Context size has been exceeded."}}`},
	} {
		c := &Client{Env: Env{LocalURL: "http://127.0.0.1:8080/v1"}, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		if _, err := c.runProviderModel(t.Context(), "", "local", &modelSelection{requested: "test"}, []byte("diff")); !errors.Is(err, errLocalContext) {
			t.Errorf("HTTP %d %s: error = %v, want errLocalContext", tc.status, tc.body, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	c := &Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cancel()
		return nil, r.Context().Err()
	})}
	if _, err := c.Models(ctx, "", "local"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled catalog error = %v", err)
	}
}

func TestExplicitOllamaURLSafeguards(t *testing.T) {
	t.Parallel()
	const patch = "@@ -0,0 +1 @@\n+package dep\n"
	change := review.Change{Path: "vendor/example.org/dep/a.go", Module: "example.org/dep", Status: "A"}
	view := review.View{Patch: patch, PatchID: review.PatchID(patch)}
	for _, rawURL := range []string{
		"http://127.0.0.1:11434/v1",
		"http://127.0.0.1:11434",
		"http://127.0.0.1:11434//",
		"http://127.0.0.1:11434/./v1",
		"http://127.0.0.1:11434//v1",
		"http://127.0.0.1:11434/x/../v1",
		"http://127.0.0.1:011434/v1",
		"http://localhost:11434/v1/",
		"http://[::1]:11434/v1",
	} {
		t.Run(rawURL, func(t *testing.T) {
			var tagsCalls, chatCalls int
			client := &Client{
				LocalOnly: true,
				Env:       Env{LocalURL: rawURL, LocalAPIKey: "proxy-key"},
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "Bearer proxy-key" {
						t.Errorf("missing explicit LocalAPIKey on %s %s", r.Method, r.URL)
					}
					switch r.Method + " " + r.URL.Path {
					case "GET /api/tags":
						tagsCalls++
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[
							{"name":"llama3.2:latest","model":"llama3.2:latest"},
							{"name":"remote-alias","remote_host":"https://ollama.com"},
							{"name":"cloud:cloud"}
						]}`))}, nil
					case "POST /api/chat":
						chatCalls++
						var req struct {
							Truncate, Shift, Stream *bool
						}
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Fatal(err)
						}
						for _, flag := range []*bool{req.Truncate, req.Shift, req.Stream} {
							if flag == nil || *flag {
								t.Errorf("explicit Ollama URL must disable truncate, shift and stream")
							}
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
							`{"model":"llama3.2:latest","done":true,"done_reason":"stop","message":{"role":"assistant","content":"{\"findings\":[]}"}}`,
						))}, nil
					default:
						t.Fatalf("unexpected request %s %s", r.Method, r.URL)
						return nil, nil
					}
				}),
			}
			models, err := client.Models(t.Context(), "", "local")
			if err != nil || !slices.Equal(models, []Model{{"llama3.2:latest", "llama3.2:latest"}}) {
				t.Fatalf("Models(%s) = %+v, %v", rawURL, models, err)
			}
			var dispatched, dispatchedBytes int
			reqCtx := WithRequest(t.Context(), func(n int) {
				dispatched++
				dispatchedBytes += n
			})
			if _, _, err := client.ReviewFile(reqCtx, "", Options{Provider: "local", Model: "remote-alias"}, change, view, nil); err == nil || chatCalls != 0 || dispatched != 0 || dispatchedBytes != 0 {
				t.Fatalf("accepted remote alias on %s: chatCalls=%d, dispatched=%d (%d bytes), err=%v", rawURL, chatCalls, dispatched, dispatchedBytes, err)
			}
			nilCtx := WithActivity(WithRequest(t.Context(), nil), nil)
			if _, used, err := client.ReviewFile(nilCtx, "", Options{Provider: "local", Model: "llama3.2"}, change, view, nil); err != nil || used != "llama3.2:latest" || chatCalls != 1 {
				t.Fatalf("ReviewFile(%s) with nil observers = used=%q, chatCalls=%d, err=%v", rawURL, used, chatCalls, err)
			}
			if _, used, err := client.ReviewFile(reqCtx, "", Options{Provider: "local", Model: "llama3.2"}, change, view, nil); err != nil || used != "llama3.2:latest" || chatCalls != 2 || dispatched != 1 || dispatchedBytes == 0 {
				t.Fatalf("ReviewFile(%s) = used=%q, chatCalls=%d, dispatched=%d (%d bytes), err=%v", rawURL, used, chatCalls, dispatched, dispatchedBytes, err)
			}
			if tagsCalls != 4 {
				t.Errorf("expected 4 /api/tags calls, got %d", tagsCalls)
			}
		})
	}
	// An explicit Ollama URL still surfaces connection failures instead of
	// silently returning an empty auto-discovery list.
	offline := &Client{
		Env: Env{LocalURL: "http://127.0.0.1:11434/v1"},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		}),
	}
	if _, err := offline.Models(t.Context(), "", "local"); err == nil || !strings.Contains(err.Error(), "VENDORSEAL_LOCAL_URL") {
		t.Errorf("offline explicit Ollama URL error = %v", err)
	}
}

func TestLocalTransportLocalhost(t *testing.T) {
	t.Parallel()
	// Certificate valid strictly for DNS:localhost (no IP SAN), so rewriting
	// localhost to 127.0.0.1 would fail TLS verification.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	var gotHost string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		io.WriteString(w, `{"data":[{"id":"local:1b"}]}`)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tr := localTransport()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	c := &Client{Env: Env{LocalURL: "https://localhost:" + port}, Transport: tr}
	models, err := c.Models(t.Context(), "", "local")
	if err != nil || !slices.Equal(models, []Model{{"local:1b", "local:1b"}}) {
		t.Fatalf("https://localhost models = %+v, %v", models, err)
	}
	if wantHost := net.JoinHostPort("localhost", port); gotHost != wantHost {
		t.Errorf("Host header = %q, want %q", gotHost, wantHost)
	}

	// Verify http://localhost falls back to [::1] for IPv6-only listeners.
	ln6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	srv6 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"v6:1b"}]}`)
	}))
	srv6.Listener = ln6
	srv6.Start()
	defer srv6.Close()

	_, port6, err := net.SplitHostPort(ln6.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c6 := &Client{Env: Env{LocalURL: "http://localhost:" + port6}}
	models6, err := c6.Models(t.Context(), "", "local")
	if err != nil || !slices.Equal(models6, []Model{{"v6:1b", "v6:1b"}}) {
		t.Fatalf("IPv6 localhost models = %+v, %v", models6, err)
	}
}
