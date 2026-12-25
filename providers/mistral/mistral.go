// Package mistral configures the OpenAI-compatible chat client for Mistral.
// Applications can supply a custom endpoint and HTTP client through openai.Config.
package mistral

import (
	"errors"
	"strings"

	"github.com/abubakarsiddik31/golem/providers/openai"
)

// DefaultBaseURL is Mistral's OpenAI-compatible endpoint prefix.
const DefaultBaseURL = "https://api.mistral.ai/v1"

// ModelSmallLatest is Mistral's rolling small-model alias. Check the
// Mistral console for current models and use Config.Model to select one.
const ModelSmallLatest = "mistral-small-latest"

// Preset requires an API key and fills BaseURL only when it is unset.
func Preset(cfg openai.Config) (openai.Config, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return openai.Config{}, errors.New("mistral: API key is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	return cfg, nil
}

// New creates a Mistral client. Callers must supply an API key and model.
func New(cfg openai.Config) (*openai.Client, error) {
	cfg, err := Preset(cfg)
	if err != nil {
		return nil, err
	}
	return openai.New(cfg)
}
