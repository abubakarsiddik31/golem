package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTavilySearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("User-Agent") != "test-search" {
			t.Error("expected JSON POST with configured user agent")
		}
		if r.Header.Get("Authorization") != "Bearer test-key" || r.URL.RawQuery != "" {
			t.Error("expected bearer authentication and no query parameters")
		}
		var body struct {
			Query string `json:"query"`
			Limit int    `json:"max_results"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Query != "Go & agents" || body.Limit != 1 {
			t.Errorf("unexpected search request: %+v (%v)", body, err)
		}
		fmt.Fprint(w, `{"results":[{"title":"First","url":"https://example.org","content":"Excerpt","score":0.9},{"title":"Extra"}]}`)
	}))
	defer server.Close()

	var backend Backend = &Tavily{APIKey: "test-key", Endpoint: server.URL, Client: server.Client(), UserAgent: "test-search", Timeout: 5 * time.Second}
	hits, err := backend.Search(t.Context(), "Go & agents", 1)
	want := Result{Title: "First", URL: "https://example.org", Snippet: "Excerpt"}
	if err != nil || len(hits) != 1 || hits[0] != want {
		t.Fatalf("Search = %+v, %v; want [%+v]", hits, err, want)
	}
}

func TestTavilySkipsMissingURLsBeforeApplyingLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"results":[{"title":"No link"},{"url":"https://example.org","content":"Excerpt"}]}`)
	}))
	defer server.Close()

	hits, err := (&Tavily{APIKey: "test-key", Endpoint: server.URL}).Search(t.Context(), "q", 1)
	want := Result{URL: "https://example.org", Snippet: "Excerpt"}
	if err != nil || len(hits) != 1 || hits[0] != want {
		t.Fatalf("Search = %+v, %v; want [%+v]", hits, err, want)
	}
}

func TestTavilyResponses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"empty", 200, `{"results":[]}`, false},
		{"malformed", 200, `{"results":`, true},
		{"oversized", 200, strings.Repeat(" ", int(maxBodyBytes)) + `{"results":[]}`, true},
		{"rate limit", 429, `{"detail":"test-key"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.UserAgent() != DefaultUserAgent {
					t.Error("missing default user agent")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			endpoint := strings.Replace(server.URL, "://", "://user:pass@", 1) + "?token=private#part"
			hits, err := (&Tavily{APIKey: "test-key", Endpoint: endpoint}).Search(t.Context(), "q", 2)
			if (err != nil) != tc.wantErr || len(hits) != 0 {
				t.Fatalf("Search = %v, %v", hits, err)
			}
			if err != nil && strings.Contains(err.Error(), "test-key") {
				t.Fatal("credential in error")
			}
			if tc.name == "oversized" && !strings.Contains(err.Error(), "too large") {
				t.Fatalf("expected response size error, got %v", err)
			}
			if tc.status != 200 {
				var status *StatusError
				if !errors.As(err, &status) || status.StatusCode != tc.status || status.URL != server.URL {
					t.Fatalf("expected status error, got %v", err)
				}
			}
		})
	}
}

func TestTavilyRejectsInvalidRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request")
	}))
	defer server.Close()
	backend := &Tavily{Endpoint: server.URL}
	if _, err := backend.Search(t.Context(), "q", 1); err == nil {
		t.Fatal("accepted missing API key")
	}
	backend.APIKey = "test-key"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := backend.Search(ctx, "q", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if hits, err := backend.Search(t.Context(), "q", 0); err != nil || len(hits) != 0 {
		t.Fatalf("zero limit: %v, %v", hits, err)
	}
}
