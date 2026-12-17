package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Tavily implements Backend using Tavily's search API.
type Tavily struct {
	// APIKey is required and sent only in the Authorization header.
	APIKey string
	// Client performs requests. A nil client uses DefaultTimeout.
	Client *http.Client
	// Endpoint overrides https://api.tavily.com/search for proxies or tests.
	Endpoint string
	// Timeout bounds one search in addition to the client's own deadline.
	Timeout time.Duration
	// UserAgent identifies the client. An empty value selects DefaultUserAgent.
	UserAgent string
}

// Search returns at most limit ranked results with Tavily's content excerpts.
func (t *Tavily) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	if strings.TrimSpace(t.APIKey) == "" {
		return nil, errors.New("websearch: Tavily requires an API key")
	}
	if limit <= 0 {
		return nil, nil
	}
	limit = min(limit, MaxResultsLimit)
	payload, err := json.Marshal(struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results"`
	}{query, limit})
	if err != nil {
		return nil, fmt.Errorf("websearch: encode Tavily request: %w", err)
	}

	endpoint := t.Endpoint
	if endpoint == "" {
		endpoint = "https://api.tavily.com/search"
	}
	if t.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("websearch: build Tavily request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+t.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent(t.UserAgent))

	client := t.Client
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("websearch: Tavily request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{StatusCode: resp.StatusCode, URL: endpoint}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("websearch: read Tavily response: %w", err)
	}
	if int64(len(body)) > maxBodyBytes {
		return nil, errors.New("websearch: Tavily response too large")
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("websearch: decode Tavily response: %w", err)
	}
	results := make([]Result, 0, min(len(data.Results), limit))
	for _, hit := range data.Results[:min(len(data.Results), limit)] {
		results = append(results, Result{Title: hit.Title, URL: hit.URL, Snippet: hit.Content})
	}
	return results, nil
}
