package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SearXNG searches a self-hosted instance with its JSON format enabled.
type SearXNG struct {
	// BaseURL is the required instance root, including any path prefix.
	BaseURL string
	// Client defaults to an HTTP client with DefaultTimeout.
	Client *http.Client
	// Timeout, when positive, adds a per-search deadline.
	Timeout time.Duration
	// UserAgent defaults to DefaultUserAgent.
	UserAgent string
	// Categories limits the search to these categories. Empty uses instance defaults.
	Categories []string
}

var _ Backend = (*SearXNG)(nil)

// Search returns up to limit results in the order provided by SearXNG.
func (s *SearXNG) Search(ctx context.Context, query string, limit int) ([]Result, error) {
	root, err := url.Parse(s.BaseURL)
	if err != nil || root.Hostname() == "" || (root.Scheme != "https" && root.Scheme != "http") {
		return nil, fmt.Errorf("websearch: SearXNG requires an HTTP or HTTPS BaseURL")
	}
	if s.Timeout < 0 {
		return nil, fmt.Errorf("websearch: SearXNG timeout must not be negative")
	}
	if limit <= 0 {
		return nil, nil
	}
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	endpoint := root.JoinPath("search")
	values := endpoint.Query()
	values.Set("format", "json")
	values.Set("q", query)
	if len(s.Categories) != 0 {
		values.Set("categories", strings.Join(s.Categories, ","))
	}
	endpoint.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("websearch: build SearXNG request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent(s.UserAgent))
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		// The request URL includes the user's search text.
		if urlErr, ok := err.(*url.Error); ok {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("websearch: SearXNG request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		endpoint.RawQuery, endpoint.Fragment, endpoint.User = "", "", nil
		status := &StatusError{StatusCode: resp.StatusCode, URL: endpoint.String()}
		if resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("%w: JSON may be disabled on this SearXNG instance. Check search.formats in settings.yml", status)
		}
		return nil, status
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("websearch: read SearXNG response: %w", err)
	}
	if int64(len(body)) > maxBodyBytes {
		return nil, fmt.Errorf("websearch: SearXNG response exceeds %d bytes", maxBodyBytes)
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("websearch: decode SearXNG response: %w", err)
	}
	if data.Results == nil {
		return nil, fmt.Errorf("websearch: missing SearXNG results array")
	}
	results := make([]Result, 0, min(limit, len(data.Results)))
	for _, row := range data.Results {
		if row.URL == "" {
			continue
		}
		results = append(results, Result{Title: row.Title, URL: row.URL, Snippet: row.Content})
		if len(results) == limit {
			break
		}
	}
	return results, nil
}
