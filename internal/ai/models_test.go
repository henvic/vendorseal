package ai

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestModelCatalog(t *testing.T) {
	const codex = `{"models":[{"slug":"fixture","display_name":"Fixture model","visibility":"list","supported_in_api":true},{"slug":"other","visibility":"hide"},{"slug":"signed-in","visibility":"list","supported_in_api":false}]}`
	for _, tc := range []struct {
		provider, catalog string
		key               bool
		want              []Model
	}{
		{"codex", codex, true, []Model{{"fixture", "Fixture model"}}},
		{"codex", codex, false, []Model{{"fixture", "Fixture model"}, {"signed-in", "signed-in"}}},
		{"claude", `{"type":"control_response","response":{"request_id":"models","subtype":"success","response":{"models":[{"value":"alias","displayName":"Account choice"},{"value":"--invalid","displayName":"Invalid"}]}}}`, false, []Model{{"alias", "Account choice"}}},
		{"agent", "Available models\n\nchoice[effort=high] - Account choice\nchoice[effort=high] - duplicate\n", false, []Model{{"choice[effort=high]", "Account choice"}}},
		{"agy", "fixture-v2    Account choice\nfixture-v1\tEarlier choice\n", false, []Model{{"fixture-v2", "Account choice"}, {"fixture-v1", "Earlier choice"}}},
	} {
		got, err := parseModels(tc.provider, []byte(tc.catalog), tc.key)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %+v, %v; want %+v", tc.provider, got, err, tc.want)
		}
		if _, err := parseModels(tc.provider, []byte("unauthenticated"), tc.key); err == nil {
			t.Errorf("%s accepted empty catalog", tc.provider)
		}
	}
}

func TestAccountModelIntersection(t *testing.T) {
	client := openAIClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.openai.com/v1/models" || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("model discovery used the wrong route or authentication")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"available"},{"id":"not-in-cli"}]}`))}, nil
	}))
	models, err := accountModels(t.Context(), client, "fixture", []Model{{"unavailable", "Unavailable"}, {"available", "From the CLI"}})
	if err != nil || !slices.Equal(models, []Model{{"available", "From the CLI"}}) {
		t.Fatalf("account model picker: %+v, %v", models, err)
	}
}
