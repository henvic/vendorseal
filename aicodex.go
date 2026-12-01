package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// Codex normally advertises agent tools even in its read-only sandbox. Its
// documented model_providers endpoint lets us enforce an inference-only
// contract independently of which tools that CLI version has installed. The
// relay reconstructs both messages: only the reviewed input goes upstream,
// and only an assistant text message can ever reach the local tool dispatcher.
// https://developers.openai.com/codex/config-reference/
// https://developers.openai.com/api/reference/resources/responses/methods/create/
type codexBridge struct {
	url, token string
	model      string
	server     *http.Server
	cancel     context.CancelFunc
}

func newCodexBridge(ctx context.Context, key string, selection *aiModelSelection, prompt []byte, transport http.RoundTripper) (*codexBridge, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("open private Codex review endpoint: %w", err)
	}
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		t.DisableKeepAlives = true
		transport = t
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithCancel(ctx)
	b := &codexBridge{cancel: cancel, url: "http://" + listener.Addr().String() + "/v1", token: rand.Text(), model: selection.requested}
	var used atomic.Bool
	b.server = &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	b.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&request); err != nil || len(request.Model) == 0 || len(request.Model) > 128 {
			http.Error(w, "Invalid review request", http.StatusBadRequest)
			return
		}
		if !used.CompareAndSwap(false, true) {
			http.Error(w, "Review request already used", http.StatusConflict)
			return
		}
		if b.model != "" {
			request.Model = b.model
		}
		text, err := codexResponse(ctx, client, key, request.Model, prompt)
		if err != nil {
			http.Error(w, "OpenAI review request failed", http.StatusBadGateway)
			return
		}
		if modelIDPattern.MatchString(request.Model) {
			selection.reported.Store(&request.Model)
		}
		// Use a single text item. Never relay upstream events, tool names,
		// response instructions or other provider-controlled metadata.
		msg := map[string]any{"type": "message", "id": "msg_vendorseal", "role": "assistant", "status": "completed", "content": []map[string]string{{"type": "output_text", "text": text}}}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp_vendorseal", "status": "in_progress"}},
			{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "message", "id": "msg_vendorseal", "role": "assistant", "content": []any{}}},
			{"type": "response.output_text.delta", "output_index": 0, "item_id": "msg_vendorseal", "content_index": 0, "delta": text},
			{"type": "response.output_item.done", "output_index": 0, "item": msg},
			{"type": "response.completed", "response": map[string]any{"id": "resp_vendorseal", "status": "completed", "output": []any{msg}}},
		} {
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
	})
	go b.server.Serve(listener)
	return b, nil
}

func (b *codexBridge) args() []string {
	args := []string{
		"--no-daemon", "-a", "never", "exec", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check",
		"--sandbox", "read-only", "-c", `web_search="disabled"`, "-c", `model_provider="vendorseal"`,
		"-c", `model_providers.vendorseal.name="Vendorseal"`, "-c", "model_providers.vendorseal.base_url=" + strconv.Quote(b.url),
		"-c", `model_providers.vendorseal.env_key="VENDORSEAL_REVIEW_TOKEN"`, "-c", `model_providers.vendorseal.wire_api="responses"`,
		"-c", "model_providers.vendorseal.request_max_retries=0", "-c", "model_providers.vendorseal.stream_max_retries=0",
	}
	return append(withAIModel(args, b.model), "-")
}

func (b *codexBridge) close() { b.cancel(); b.server.Close() }

func codexResponse(ctx context.Context, client *http.Client, key, model string, prompt []byte) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": model, "instructions": aiReviewInstructions, "input": string(prompt),
		"max_output_tokens": 16384, "store": false, "tools": []any{}, "tool_choice": "none",
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("OpenAI review request failed")
	}
	// The response may also contain reasoning. Never return it to the CLI.
	var response struct {
		Status string `json:"status"`
		Output []struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		} `json:"output"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4*aiOutputLimit+1))
	if err != nil {
		return "", err
	}
	if len(data) > 4*aiOutputLimit || json.Unmarshal(data, &response) != nil || response.Status != "completed" {
		return "", errors.New("invalid OpenAI review response")
	}
	var out bytes.Buffer
	for _, item := range response.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" {
			return "", errors.New("unexpected OpenAI review output type")
		}
		for _, part := range item.Content {
			if part.Type != "output_text" || out.Len()+len(part.Text) > aiOutputLimit {
				return "", errors.New("unexpected OpenAI review message")
			}
			out.WriteString(part.Text)
		}
	}
	if out.Len() == 0 {
		return "", errors.New("OpenAI returned an empty review")
	}
	return out.String(), nil
}
