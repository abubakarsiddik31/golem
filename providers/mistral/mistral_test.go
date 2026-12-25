package mistral

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/providers/openai"
)

func TestPreset(t *testing.T) {
	t.Parallel()

	cfg := openai.Config{APIKey: "test-key", Model: ModelSmallLatest, MaxTokens: 64, HTTPClient: &http.Client{}}
	got, err := Preset(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := cfg
	want.BaseURL = "https://api.mistral.ai/v1"
	if got != want {
		t.Error("Preset should fill only the default Mistral base URL")
	}

	cfg.BaseURL = "https://proxy.invalid/mistral/v1"
	if got, err := Preset(cfg); err != nil || got != cfg {
		t.Errorf("Preset should preserve explicit settings, error = %v", err)
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"", " \t\n"} {
		cfg := openai.Config{APIKey: key, Model: ModelSmallLatest, BaseURL: "https://proxy.invalid/v1"}
		if _, err := Preset(cfg); err == nil {
			t.Error("Preset accepted an empty API key")
		}
		if _, err := New(cfg); err == nil {
			t.Error("New accepted an empty API key")
		}
	}
	if _, err := New(openai.Config{APIKey: "test-key"}); err == nil {
		t.Error("New accepted a missing model")
	}
}

func TestNewChatCompletion(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/proxy/v1/chat/completions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("expected the configured bearer token")
		}
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		} else if body.Model != "mistral-small-latest" {
			t.Errorf("model = %q, want mistral-small-latest", body.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"bonjour"},"finish_reason":"stop"}],"usage":{"prompt_tokens":14,"completion_tokens":5}}`)
	}))
	defer server.Close()
	client, err := New(openai.Config{
		APIKey:     "test-key",
		Model:      ModelSmallLatest,
		BaseURL:    server.URL + "/proxy/v1",
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Generate(t.Context(), model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Message.Content != "bonjour" || response.Usage.InputTokens != 14 || response.Usage.OutputTokens != 5 {
		t.Errorf("unexpected response %+v", response)
	}
}
