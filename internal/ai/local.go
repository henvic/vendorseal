package ai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/henvic/vendorseal/internal/review"
)

// DefaultLocalURL is the API base used by a standard local Ollama server.
const DefaultLocalURL = "http://127.0.0.1:11434/v1"

// A missing server is a normal discovery result, but an error when the user
// explicitly asks to review with that provider.
var errLocalOffline = errors.New("local model server unavailable")

// Named providers probe their native catalogs on fixed ports. Only the generic
// local provider uses the user-configured URL and token.
type localProvider struct {
	providerID string
	label      string
	baseURL    string
	catalog    string
	ollama     bool
}

var _ directReviewer = localProvider{}

func (p localProvider) id() string         { return p.providerID }
func (p localProvider) name() string       { return p.label }
func (p localProvider) autoDiscover() bool { return p.baseURL != "" }

func (p localProvider) apiKey(e Env) string {
	if p.autoDiscover() {
		return ""
	}
	return e.LocalAPIKey
}

// info describes the configured endpoint without contacting it.
func (p localProvider) info(env Env) Provider {
	info := Provider{ID: p.id(), Name: p.name(), Auth: "Local server", RequiresModel: true, AutoDiscover: p.autoDiscover()}
	if _, err := localURL(cmp.Or(p.baseURL, env.LocalURL)); err != nil {
		info.Unavailable = err.Error()
	}
	return info
}

// isOllamaURL reports whether raw addresses the default local Ollama port on
// its root, /v1, or /api base path.
func isOllamaURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := localURL(raw)
	if err != nil {
		return false
	}
	return u.Port() == "11434" && (u.Path == "/v1" || u.Path == "/api")
}

// localURL accepts an API base URL or the server root. Only localhost and
// loopback IP literals are accepted; credentials, queries and fragments are rejected.
func localURL(raw string) (*url.URL, error) {
	u, err := url.Parse(cmp.Or(raw, DefaultLocalURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("set VENDORSEAL_LOCAL_URL to a loopback HTTP or HTTPS API base URL")
	}
	host := u.Hostname()
	var isV6 bool
	if strings.EqualFold(host, "localhost") {
		host = "localhost"
	} else {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.IsLoopback() || addr.Zone() != "" {
			return nil, errors.New("VENDORSEAL_LOCAL_URL must use localhost or a loopback IP address")
		}
		host = addr.String()
		isV6 = addr.Is6()
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("set VENDORSEAL_LOCAL_URL to a loopback HTTP or HTTPS API base URL")
		}
		u.Host = net.JoinHostPort(host, strconv.Itoa(n))
	} else if isV6 {
		u.Host = "[" + host + "]"
	} else {
		u.Host = host
	}
	u.Path = path.Clean("/" + u.Path)
	u.RawPath = ""
	if u.Path == "/" {
		u.Path = "/v1"
	}
	return u, nil
}

// localTransport returns a cloned default HTTP transport with env proxies and
// keep-alives disabled and a loopback-only dialer that resolves localhost
// without consulting DNS or /etc/hosts.
func localTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DisableKeepAlives = true
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(host, "localhost") {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			if err == nil || ctx.Err() != nil {
				return conn, err
			}
			if conn6, err6 := dialer.DialContext(ctx, network, net.JoinHostPort("::1", port)); err6 == nil {
				return conn6, nil
			}
			return nil, err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
			return nil, errors.New("local model server address must be a loopback IP")
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	return t
}

// localModel excludes Ollama's explicitly cloud-routed model tags. The
// operator still controls what the local server does with other model IDs.
func localModel(id string) bool {
	id = strings.ToLower(id)
	return id != "" && !strings.HasSuffix(id, ":cloud") && !strings.HasSuffix(id, "-cloud")
}

// isLocalContextError classifies bounded local-server error responses that
// indicate the prompt exceeded the loaded model's context window without
// exposing any echoed source text.
func isLocalContextError(status int, body []byte) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	return containsAny(strings.ToLower(string(body)),
		"longer than the context", "exceeds the context", "exceeds the available context",
		"exceed_context_size_error", "context length exceeded", "context_length_exceeded",
		"context size has been exceeded", "input exceeds maximum context",
		"maximum context length", "greater than the context length",
		"loaded with context length of only", "cannot truncate prompt")
}

// request never uses environment proxies or follows redirects. Only
// report fixed diagnostics since the server can echo prompts and credentials.
func (p localProvider) request(ctx context.Context, c *Client, key, method string, body []byte) ([]byte, error) {
	base, err := localURL(cmp.Or(p.baseURL, c.env().LocalURL))
	if err != nil {
		return nil, err
	}
	endpoint := base.JoinPath("chat/completions")
	if method == http.MethodGet {
		endpoint = base.JoinPath("models")
		if p.catalog != "" {
			endpoint.Path = p.catalog
		}
	} else if p.ollama {
		endpoint.Path = "/api/chat"
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid local model server URL")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	transport := c.transport()
	if transport == nil {
		transport = localTransport()
	}
	res, err := directHTTPClient(transport).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if p.autoDiscover() {
			return nil, fmt.Errorf("%w (%s on %s)", errLocalOffline, p.name(), base.Host)
		}
		return nil, errors.New("could not reach the local model server (check that it is running and verify VENDORSEAL_LOCAL_URL)")
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		if method == http.MethodPost {
			// Classify a bounded error without exposing any echoed source.
			data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if isLocalContextError(res.StatusCode, data) {
				return nil, errLocalContext
			}
			return nil, fmt.Errorf("local model server rejected the review (HTTP %d). Check the model ID, context size and JSON schema support", res.StatusCode)
		}
		return nil, fmt.Errorf("local model server rejected the catalog request (HTTP %d)", res.StatusCode)
	case http.StatusUnauthorized, http.StatusForbidden:
		if p.autoDiscover() {
			return nil, fmt.Errorf("%s requires authentication. Configure VENDORSEAL_LOCAL_URL and VENDORSEAL_LOCAL_API_KEY to use the local provider", p.name())
		}
		return nil, errors.New("local model server authentication failed (check VENDORSEAL_LOCAL_API_KEY)")
	case http.StatusNotFound:
		if method == http.MethodGet && p.autoDiscover() {
			return nil, fmt.Errorf("%w (%s model catalog not found)", errLocalOffline, p.name())
		}
		if p.autoDiscover() {
			return nil, fmt.Errorf("%s endpoint or model not found", p.name())
		}
		return nil, errors.New("local endpoint or model not found (check VENDORSEAL_LOCAL_URL and the installed models)")
	case http.StatusInternalServerError:
		if method == http.MethodPost {
			data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if isLocalContextError(res.StatusCode, data) {
				return nil, errLocalContext
			}
		}
		return nil, fmt.Errorf("local model server returned HTTP %d", res.StatusCode)
	default:
		return nil, fmt.Errorf("local model server returned HTTP %d", res.StatusCode)
	}
	// Allow for JSON escaping and metadata around the bounded assistant text.
	const limit = 4 * outputLimit
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) > limit || !utf8.Valid(data) {
		return nil, errors.New("invalid or oversized local model server response")
	}
	return data, nil
}

// fetchModels retrieves and parses the server's model catalog using ctx directly.
func (p localProvider) fetchModels(ctx context.Context, client *Client) ([]Model, error) {
	data, err := p.request(ctx, client, p.apiKey(client.env()), http.MethodGet, nil)
	if err != nil {
		return nil, err
	}
	return p.parseModels(data, false)
}

// listModels bounds automatic probes independently from an explicitly
// configured catalog request. No credentials are sent to discovered servers.
func (p localProvider) listModels(ctx context.Context, client *Client, _ string) ([]Model, error) {
	if p.autoDiscover() {
		parent := ctx
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
		models, err := p.fetchModels(ctx, client)
		if err != nil && parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w (%s model discovery timed out)", errLocalOffline, p.name())
		}
		return models, err
	}
	return p.fetchModels(ctx, client)
}

// parseModels retains model tags, namespaces and loaded instance IDs.
func (p localProvider) parseModels(data []byte, _ bool) ([]Model, error) {
	var mc modelCollector
	switch {
	case p.ollama:
		var list struct {
			Models []struct {
				Name, Model string
				RemoteHost  string `json:"remote_host"`
				RemoteModel string `json:"remote_model"`
			}
		}
		if json.Unmarshal(data, &list) != nil || list.Models == nil {
			return nil, errors.New("could not read the Ollama model catalog")
		}
		for _, m := range list.Models {
			id := cmp.Or(m.Model, m.Name)
			if m.RemoteHost != "" || m.RemoteModel != "" || !localModel(id) || (m.Name != "" && !localModel(m.Name)) {
				continue
			}
			mc.add(id, id)
		}
	case p.id() == "lmstudio":
		var list struct {
			Models []struct {
				Type, Key   string
				DisplayName string                `json:"display_name"`
				Loaded      []struct{ ID string } `json:"loaded_instances"`
			}
		}
		if json.Unmarshal(data, &list) != nil || list.Models == nil {
			return nil, errors.New("could not read the LM Studio model catalog")
		}
		var loaded, unloaded modelCollector
		for _, m := range list.Models {
			if m.Type != "llm" || !localModel(m.Key) {
				continue
			}
			if len(m.Loaded) == 0 {
				unloaded.add(m.Key, m.DisplayName)
				continue
			}
			for _, instance := range m.Loaded {
				if localModel(instance.ID) {
					name := instance.ID
					if instance.ID == m.Key {
						name = m.DisplayName
					}
					loaded.add(instance.ID, name)
				}
			}
		}
		for _, m := range loaded.models {
			mc.add(m.ID, m.Name)
		}
		for _, m := range unloaded.models {
			mc.add(m.ID, m.Name)
		}
	default:
		var list struct{ Data []struct{ ID string } }
		if json.Unmarshal(data, &list) != nil || list.Data == nil {
			return nil, errors.New("could not read the local model catalog (check VENDORSEAL_LOCAL_URL)")
		}
		for _, m := range list.Data {
			if localModel(m.ID) {
				mc.add(m.ID, m.ID)
			}
		}
	}
	if len(mc.models) == 0 {
		if p.autoDiscover() {
			return []Model{}, nil
		}
		return nil, errors.New("no local models found. Install a chat model on the local server")
	}
	return mc.models, nil
}

// runDirectReview requests a structured completion and forwards only the
// assistant's final text to the shared findings validator.
func (p localProvider) runDirectReview(ctx context.Context, client *Client, key string, selection *modelSelection, prompt []byte) ([]byte, error) {
	// A locally named Ollama alias can route to the cloud. Check the current
	// catalog even for manually entered IDs, resumed runs and non-interactive scans.
	if p.ollama {
		models, err := p.fetchModels(ctx, client)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(models, func(m Model) bool {
			return strings.TrimSuffix(m.ID, ":latest") == strings.TrimSuffix(selection.requested, ":latest")
		}) {
			return nil, errors.New("choose a locally installed Ollama model")
		}
	}
	request := map[string]any{
		"model":  selection.requested,
		"stream": false,
		"messages": []map[string]string{
			{"role": "system", "content": selection.instructions()},
			{"role": "user", "content": string(prompt)},
		},
	}
	if p.ollama {
		// Chat Completions silently discards part of an oversized input.
		// Ollama's native API can instead reject it so we can split and retry.
		request["truncate"] = false
		request["shift"] = false
		request["options"] = map[string]any{"temperature": 0}
		request["format"] = selection.localSchema()
	} else {
		request["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name": "vendorseal_findings", "strict": true,
				"schema": selection.localSchema(),
			},
		}
	}
	if _, err := localURL(cmp.Or(p.baseURL, client.env().LocalURL)); err != nil {
		return nil, err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	reportRequest(ctx, len(prompt))
	data, err := p.request(ctx, client, key, http.MethodPost, body)
	if err != nil {
		return nil, err
	}
	type message struct {
		Role, Content, Refusal string
		ToolCalls              []json.RawMessage `json:"tool_calls"`
		FunctionCall           *json.RawMessage  `json:"function_call"`
	}
	var reply struct {
		Model      string
		Error      *json.RawMessage
		Done       bool
		DoneReason string `json:"done_reason"`
		Message    message
		Choices    []struct {
			FinishReason string `json:"finish_reason"`
			Message      message
		}
	}
	if json.Unmarshal(data, &reply) != nil || reply.Error != nil {
		return nil, errors.New("invalid local chat completion")
	}
	msg, reason := reply.Message, reply.DoneReason
	if p.ollama {
		if !reply.Done {
			return nil, errors.New("incomplete Ollama response")
		}
	} else {
		if len(reply.Choices) != 1 {
			return nil, errors.New("invalid local chat completion")
		}
		msg, reason = reply.Choices[0].Message, reply.Choices[0].FinishReason
	}
	if reason == "length" {
		return nil, errors.New("local model output was truncated. Increase the server's context or output limit")
	}
	if reason != "stop" || msg.Role != "assistant" || msg.Refusal != "" ||
		len(msg.ToolCalls) != 0 || msg.FunctionCall != nil || msg.Content == "" || len(msg.Content) > outputLimit {
		return nil, errors.New("local model did not return a complete text response")
	}
	if review.ValidModel(reply.Model) {
		selection.reported = reply.Model
	}
	return []byte(msg.Content), nil
}
