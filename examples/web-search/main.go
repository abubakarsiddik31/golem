// Command web-search gives an agent the web_search tool and runs it
// offline against a fake backend. Pass -tavily for a live search.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/testmodel"
	"github.com/abubakarsiddik31/golem/websearch"
)

type backend struct{}

func (backend) Search(_ context.Context, query string, _ int) ([]websearch.Result, error) {
	return []websearch.Result{
		{Title: query + " — overview", URL: "https://example.com/overview", Snippet: "A short overview of the topic."},
		{Title: query + " — reference", URL: "https://example.com/reference", Snippet: "The detailed reference."},
	}, nil
}

func main() {
	live := flag.Bool("tavily", false, "use Tavily instead of the offline example")
	flag.Parse()
	var source websearch.Backend = backend{}
	answer := "Two results found; the overview is the place to start."
	if *live {
		key := os.Getenv("TAVILY_API_KEY")
		if key == "" {
			fmt.Println("Set TAVILY_API_KEY to run the Tavily example.")
			return
		}
		answer = "Search complete. See the tool output below."
		source = &websearch.Tavily{APIKey: key}
	}
	search := websearch.MustNew[struct{}](websearch.Config{Backend: source})

	client := testmodel.New().Respond(
		model.Response{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID:   "call-1",
			Name: websearch.ToolName,
			Args: json.RawMessage(`{"query":"Go agent frameworks","limit":2}`),
		}}}},
		model.Response{Message: model.Message{Role: model.RoleAssistant, Content: answer}},
	)
	agent, err := golem.New[struct{}, string](client,
		golem.DecodeText(),
		golem.WithInstructions[struct{}, string]("Search before answering, then summarize the result with webfetch left to the caller."),
		golem.WithTools[struct{}, string](search),
	)
	if err != nil {
		fmt.Println("golem.New:", err)
		return
	}

	result, err := agent.Run(context.Background(), golem.RunContext[struct{}]{}, "What should I read about Go agent frameworks?")
	if err != nil {
		fmt.Println("Run:", err)
		return
	}

	fmt.Println("answer:", result.Output)
	for _, message := range result.Messages {
		if message.Role == model.RoleTool {
			fmt.Printf("tool %s returned:\n%s\n", message.ToolName, message.Content)
		}
	}
}
