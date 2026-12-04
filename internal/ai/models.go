package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/henvic/vendorseal/internal/display"
	"github.com/henvic/vendorseal/internal/review"
)

type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Models asks the installed CLI for its picker entries without starting a turn.
// Use the review's credentials and isolated working directory for discovery too.
func Models(ctx context.Context, dir, provider string) ([]Model, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ws, err := openProviderWorkspace(dir, provider)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(ws.root)
	env := ws.env
	_, keyName := commandFor(provider)
	if ws.key != "" && provider != "codex" {
		env = append(env, keyName+"="+ws.key)
	}
	var args []string
	var input []byte
	switch provider {
	case "codex":
		if ws.key == "" {
			if err := linkCodexLogin(dir, ws.home); err != nil {
				return nil, err
			}
		}
		env = append(env, "CODEX_HOME="+filepath.Join(ws.home, ".codex"))
		args = []string{"debug", "models"}
		if ws.key != "" {
			args = append(args, "--bundled")
		}
	case "claude":
		args = []string{"--bare"}
		if ws.key == "" {
			env, err = claudeLoginEnv(dir, env)
			if err != nil {
				return nil, err
			}
			args = []string{"--safe-mode", "--restricted"}
		}
		args = append(args, "--print", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--input-format", "stream-json", "--output-format", "stream-json")
		input = []byte(`{"type":"control_request","request_id":"models","request":{"subtype":"initialize"}}` + "\n")
	case "agent", "agy":
		if ws.key == "" {
			env, err = agentLoginEnv(dir, ws.home, provider, env)
			if err != nil {
				return nil, err
			}
		}
		if provider == "agent" {
			marker := filepath.Join(ws.work, ".git")
			if err := os.Mkdir(marker, 0700); err != nil {
				return nil, err
			}
			env = append(env, "GIT_DIR="+marker)
		} else if ws.key != "" {
			if err := writeReviewConfig(ws.home, ".gemini/antigravity-cli/settings.json", `{"modelProvider":"gemini"}`); err != nil {
				return nil, err
			}
		}
		args = []string{"models"}
	}
	out, err := commandOutput(ctx, ws.cli, ws.work, env, args, input, 8<<20)
	if err != nil {
		return nil, err
	}
	models, err := parseModels(provider, out, ws.key != "")
	if err == nil && provider == "codex" && ws.key != "" {
		return accountModels(ctx, openAIClient(nil), ws.key, models)
	}
	return models, err
}

// The API-key adapter keeps the credential outside Codex. Intersect the CLI's
// own picker with the account catalog from the same API used for reviews.
func accountModels(ctx context.Context, client *http.Client, key string, models []Model) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.openai.com/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("could not connect to the OpenAI model catalog")
	}
	defer res.Body.Close()
	var list struct{ Data []struct{ ID string } }
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list) != nil {
		return nil, errors.New("could not read the OpenAI account model catalog")
	}
	available := make(map[string]bool, len(list.Data))
	for _, item := range list.Data {
		available[item.ID] = true
	}
	models = slices.DeleteFunc(models, func(m Model) bool { return !available[m.ID] })
	if len(models) == 0 {
		return nil, errors.New("no CLI models found in the OpenAI account catalog")
	}
	return models, nil
}

func parseModels(provider string, out []byte, apiKey bool) ([]Model, error) {
	var models []Model
	seen := map[string]bool{}
	add := func(id, name string) {
		if review.ValidModel(id) && !seen[id] {
			seen[id] = true
			name = strings.TrimSpace(display.Text(name))
			if name == "" {
				name = id
			}
			models = append(models, Model{id, name})
		}
	}
	switch provider {
	case "codex":
		var catalog struct {
			Models []struct {
				Slug, Visibility string
				SupportedInAPI   *bool  `json:"supported_in_api"`
				Name             string `json:"display_name"`
			}
		}
		if err := json.Unmarshal(out, &catalog); err != nil {
			return nil, errors.New("invalid Codex model catalog")
		}
		for _, m := range catalog.Models {
			if m.Visibility == "list" && (!apiKey || m.SupportedInAPI == nil || *m.SupportedInAPI) {
				add(m.Slug, m.Name)
			}
		}
	case "claude":
		for line := range bytes.SplitSeq(out, []byte("\n")) {
			var msg struct {
				Type     string
				Response struct {
					ID       string `json:"request_id"`
					Subtype  string
					Response struct {
						Models []struct{ Value, DisplayName string }
					}
				}
			}
			if json.Unmarshal(line, &msg) == nil && msg.Type == "control_response" && msg.Response.ID == "models" && msg.Response.Subtype == "success" {
				for _, m := range msg.Response.Response.Models {
					add(m.Value, m.DisplayName)
				}
			}
		}
	case "agent", "agy":
		for line := range strings.SplitSeq(string(out), "\n") {
			line = strings.TrimSpace(line)
			var id, name string
			if provider == "agent" {
				id, name, _ = strings.Cut(line, " - ")
			} else {
				i := strings.IndexAny(line, " \t")
				if i < 0 {
					continue
				}
				id, name = line[:i], strings.TrimSpace(line[i:])
				if !strings.HasPrefix(line[i:], "  ") && line[i] != '\t' {
					continue
				}
			}
			if name != "" {
				add(id, name)
			}
		}
	}
	if len(models) == 0 {
		return nil, errors.New("the CLI returned no selectable models")
	}
	return models, nil
}
