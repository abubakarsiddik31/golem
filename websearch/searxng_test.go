package websearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSearXNGSearch(t *testing.T) {
	const query = "a + b & c"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/prefix/search" || q.Get("q") != query || q.Get("format") != "json" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Accept") != "application/json" || r.UserAgent() != "fixture" {
			t.Errorf("headers: %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"first","url":"https://example.com","content":"summary"},{"title":"second","url":"https://example.org"}]}`))
	}))
	defer server.Close()
	backend := &SearXNG{BaseURL: server.URL + "/prefix/", Client: server.Client(), UserAgent: "fixture"}
	got, err := backend.Search(context.Background(), query, 1)
	want := Result{Title: "first", URL: "https://example.com", Snippet: "summary"}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("got %#v, %v", got, err)
	}
}
