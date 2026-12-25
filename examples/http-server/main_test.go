package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/testmodel"
)

func post(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

func TestConversationAcrossEndpoints(t *testing.T) {
	h, err := newHandler(testmodel.StreamFunc(offline))
	if err != nil {
		t.Fatal(err)
	}
	first := post(t, h, "/chat", `{"conversation_id":"a","message":"Hello"}`)
	var reply answer
	if err := json.Unmarshal(first.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if first.Code != 200 || reply.ConversationID != "a" || reply.Answer != "Turn 1: Hello" ||
		reply.InputTokens != 10 || reply.OutputTokens != 5 || reply.CostUSD <= 0 {
		t.Fatalf("first response: %d %+v", first.Code, reply)
	}

	second := post(t, h, "/chat/stream", `{"conversation_id":"a","message":"Hi\nthere"}`)
	if second.Header().Get("Content-Type") != "text/event-stream" || !second.Flushed {
		t.Fatal("expected a flushed event stream")
	}
	events := strings.Split(strings.TrimSuffix(second.Body.String(), "\n\n"), "\n\n")
	if len(events) != 3 || events[0] != "event: delta\ndata: \"Turn 2: \"" ||
		events[1] != "event: delta\ndata: \"Hi\\nthere\"" {
		t.Fatalf("unexpected events: %q", events)
	}
	data, ok := strings.CutPrefix(events[2], "event: done\ndata: ")
	var done answer
	if !ok || json.Unmarshal([]byte(data), &done) != nil || done.ConversationID != "a" ||
		done.Answer != "Turn 2: Hi\nthere" || done.InputTokens != 20 {
		t.Fatalf("unexpected final event: %s", events[2])
	}

	other := post(t, h, "/chat", `{"conversation_id":"b","message":"Hello"}`)
	if !strings.Contains(other.Body.String(), "Turn 1: Hello") {
		t.Fatal(other.Body.String())
	}
	for _, body := range []string{`{}`, `{"message":" "}`, `{"message":"hello"} {}`} {
		if w := post(t, h, "/chat", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", body, w.Code)
		}
	}
}

func TestRequestCancellationReachesModel(t *testing.T) {
	for _, path := range []string{"/chat", "/chat/stream"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			called := false
			h, err := newHandler(testmodel.StreamFunc(func(run context.Context, _ model.Request, _ func(model.Delta) error) (model.Response, error) {
				called = true
				cancel()
				if !errors.Is(run.Err(), context.Canceled) {
					t.Fatal("request cancellation did not reach model")
				}
				return model.Response{}, run.Err()
			}))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"message":"hello"}`))
			h.ServeHTTP(httptest.NewRecorder(), req)
			if !called {
				t.Fatal("model was not called")
			}
		})
	}
}

func TestLimitAfterFirstDeltaEndsStreamWithError(t *testing.T) {
	h, err := newHandler(testmodel.StreamFunc(func(ctx context.Context, req model.Request, emit func(model.Delta) error) (model.Response, error) {
		res, err := offline(ctx, req, emit)
		res.Usage.OutputTokens = 16001
		return res, err
	}))
	if err != nil {
		t.Fatal(err)
	}
	w := post(t, h, "/chat/stream", `{"message":"test"}`)
	body := w.Body.String()
	if !strings.HasPrefix(body, "event: delta") || !strings.Contains(body, "event: error") || strings.Contains(body, "event: done") {
		t.Fatalf("expected deltas followed by an error: %q", body)
	}
}
