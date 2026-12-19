package websearch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSearXNGSearch(t *testing.T) {
	const query = "a + b & c"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/prefix/search" || q.Get("q") != query || q.Get("format") != "json" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if q.Get("categories") != "news,science" {
			t.Errorf("categories = %q", q.Get("categories"))
		}
		if r.Header.Get("Accept") != "application/json" || r.UserAgent() != "fixture" {
			t.Errorf("headers: %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"first","url":"https://example.com","content":"summary"},{"title":"second","url":"https://example.org"}]}`))
	}))
	defer server.Close()
	backend := &SearXNG{BaseURL: server.URL + "/prefix/", Client: server.Client(), UserAgent: "fixture", Categories: []string{"news", "science"}}
	got, err := backend.Search(context.Background(), query, 1)
	want := Result{Title: "first", URL: "https://example.com", Snippet: "summary"}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("got %#v, %v", got, err)
	}
}

func TestSearXNGUsesOnePageAndSkipsMissingURLs(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 1 {
			http.Error(w, "unexpected page request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"No URL"},{"url":""},{"url":"https://example.org"}]}`))
	}))
	defer server.Close()
	backend := &SearXNG{BaseURL: server.URL}
	got, err := backend.Search(t.Context(), "q", MaxResultsLimit)
	if err != nil || len(got) != 1 || got[0] != (Result{URL: "https://example.org"}) {
		t.Fatalf("got %#v, %v", got, err)
	}
}

func TestSearXNGDisabledJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
			t.Error("missing instance credentials")
		}
		http.Error(w, "private body", http.StatusForbidden)
	}))
	defer server.Close()
	root := strings.Replace(server.URL, "://", "://user:pass@", 1) + "/prefix/?token=private#part"
	backend := &SearXNG{BaseURL: root}
	_, err := backend.Search(context.Background(), "private query", 2)
	var status *StatusError
	if !errors.As(err, &status) || status.StatusCode != 403 || !strings.Contains(err.Error(), "search.formats") || strings.Contains(err.Error(), "private") {
		t.Fatalf("error = %v", err)
	}
	if status.URL != server.URL+"/prefix/search" {
		t.Fatalf("status URL = %q", status.URL)
	}
}

func TestSearXNGResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantErr    bool
	}{
		{"empty", `{"results":[]}`, false},
		{"malformed", `{"results":`, true},
		{"missing", `{}`, true},
		{"oversized", strings.Repeat(" ", int(maxBodyBytes)) + `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("categories") {
					t.Error("empty categories override instance defaults")
				}
				if r.UserAgent() != DefaultUserAgent {
					t.Errorf("User-Agent = %q", r.UserAgent())
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			backend := &SearXNG{BaseURL: server.URL}
			got, err := backend.Search(context.Background(), "test", 2)
			if (err != nil) != tc.wantErr || len(got) != 0 {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestSearXNGCancellationAndConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected request") }))
	defer server.Close()
	backend := &SearXNG{BaseURL: server.URL}
	if _, err := backend.Search(ctx, "private", 1); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private") {
		t.Fatalf("cancel: %v", err)
	}
	if results, err := backend.Search(context.Background(), "test", 0); err != nil || len(results) != 0 {
		t.Fatalf("zero limit: %v %v", results, err)
	}
	for _, invalid := range []*SearXNG{{}, {BaseURL: "relative"}, {BaseURL: server.URL, Timeout: -1}} {
		if _, err := invalid.Search(context.Background(), "test", 1); err == nil {
			t.Error("expected configuration error")
		}
	}
}
