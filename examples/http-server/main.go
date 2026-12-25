// Command http-server serves one Golem agent as JSON and Server-Sent Events.
// It runs offline unless OPENAI_API_KEY is set.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/providers/openai"
	"github.com/abubakarsiddik31/golem/session"
	"github.com/abubakarsiddik31/golem/testmodel"
)

func main() {
	var m model.StreamingModel = testmodel.StreamFunc(offline)
	mode := "offline (set OPENAI_API_KEY to use OpenAI)"
	if key := os.Getenv("OPENAI_API_KEY"); key != "" {
		client, err := openai.New(openai.Config{APIKey: key, Model: "gpt-4o-mini"})
		if err != nil {
			log.Fatal(err)
		}
		m, mode = client, "OpenAI"
	}
	handler, err := newHandler(m)
	if err != nil {
		log.Fatal(err)
	}

	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Golem on http://%s — %s\n", ln.Addr(), mode)
	fmt.Println(`POST {"conversation_id":"demo","message":"Hello"} to /chat or /chat/stream. Ctrl+C to stop.`)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	// Shutdown closes the listener and drains active requests. The buffered
	// channel lets Serve return even if shutdown hits its deadline.
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		log.Fatal(err)
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(drain); err != nil {
			log.Fatal(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}
}

type chatRequest struct {
	ConversationID string `json:"conversation_id"`
	Message        string `json:"message"`
}

type answer struct {
	ConversationID string  `json:"conversation_id"`
	Answer         string  `json:"answer"`
	InputTokens    int     `json:"input_tokens"`
	OutputTokens   int     `json:"output_tokens"`
	CostUSD        float64 `json:"cost_usd"`
}

func newHandler(m model.StreamingModel) (http.Handler, error) {
	// Illustrative prices per million tokens. Use your provider's rates.
	price := openai.Price{InputPerMTok: 0.15, OutputPerMTok: 0.60, CacheReadPerMTok: 0.075}
	limit := golem.UsageLimit{TotalTokens: 16000, Requests: 5, Cost: 0.05}
	agent, err := golem.New[struct{}, string](m, golem.DecodeText(),
		golem.WithPrice[struct{}, string](price),
		golem.WithUsageLimit[struct{}, string](limit))
	if err != nil {
		return nil, fmt.Errorf("create chat agent: %w", err)
	}
	store := session.NewMemory()
	chat := func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if dec.Decode(&req) != nil || dec.Decode(&struct{}{}) != io.EOF || strings.TrimSpace(req.Message) == "" {
			http.Error(w, "expected one JSON object with a message", http.StatusBadRequest)
			return
		}
		opts := []golem.RunOption{golem.WithSession(store)}
		if id := strings.TrimSpace(req.ConversationID); id != "" {
			opts = append(opts, golem.WithConversationID(id))
		}
		// A client disconnect cancels the model call in either endpoint.
		ctx := r.Context()
		var run golem.RunContext[struct{}]
		var result golem.Result[string]
		var runErr error
		streaming := r.URL.Path == "/chat/stream"
		if streaming {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			result, runErr = agent.RunStream(ctx, run, req.Message, func(d model.Delta) error {
				if d.Content == "" {
					return nil
				}
				return event(w, "delta", d.Content)
			}, opts...)
		} else {
			result, runErr = agent.Run(ctx, run, req.Message, opts...)
		}
		if runErr != nil {
			if ctx.Err() != nil {
				return
			}
			// A previous delta may already have committed the HTTP status.
			if streaming {
				_ = event(w, "error", "run failed")
			} else {
				http.Error(w, "run failed", http.StatusBadGateway)
			}
			return
		}
		out := answer{
			ConversationID: result.ConversationID, Answer: result.Output, CostUSD: result.Cost,
			InputTokens: result.Usage.InputTokens, OutputTokens: result.Usage.OutputTokens,
		}
		if streaming {
			_ = event(w, "done", out)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /chat", chat)
	mux.HandleFunc("POST /chat/stream", chat)
	return mux, nil
}

// JSON encoding keeps newlines in model output inside one SSE data field.
func event(w http.ResponseWriter, name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// The fake counts turns from the supplied history, so reusing an ID is visible
// without a provider. Its usage figures are synthetic.
func offline(ctx context.Context, req model.Request, emit func(model.Delta) error) (model.Response, error) {
	turns := 0
	var message string
	for _, msg := range req.Messages {
		if msg.Role == model.RoleUser {
			turns++
			message = msg.Content
		}
	}
	prefix := fmt.Sprintf("Turn %d: ", turns)
	for _, text := range []string{prefix, message} {
		if err := ctx.Err(); err != nil {
			return model.Response{}, err
		}
		if err := testmodel.Emit(emit, model.Delta{Content: text}); err != nil {
			return model.Response{}, err
		}
	}
	return model.Response{
		Message:      model.Message{Role: model.RoleAssistant, Content: prefix + message},
		Usage:        model.Usage{InputTokens: 10 * turns, OutputTokens: 5},
		FinishReason: model.FinishStop,
	}, nil
}
