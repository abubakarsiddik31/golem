// Command usage-wrap-up shows a run that hits its usage limit but still
// answers. A scripted model keeps asking for a tool; once the output
// token bound is crossed, golem.WithWrapUp closes the pending tool call
// unexecuted, asks for a final answer from what the run has gathered,
// and returns it with Result.WrappedUp set. The same run without
// WithWrapUp fails at the usage stage. Offline: no network, no
// credentials.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/testmodel"
	"github.com/abubakarsiddik31/golem/tool"
)

func main() {
	search := tool.MustNew(tool.Tool[struct{}]{
		Name:        "search",
		Description: "Search the notes.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		Exec: func(_ context.Context, _ struct{}, _ json.RawMessage) (tool.Result, error) {
			return tool.Text("found one relevant note"), nil
		},
	})
	request := func(id string) model.Response {
		return model.Response{
			Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{
				{ID: id, Name: "search", Args: json.RawMessage(`{"q":"deadline"}`)},
			}},
			Usage: model.Usage{InputTokens: 40, OutputTokens: 30},
		}
	}
	answer := model.Response{
		Message: model.Message{Role: model.RoleAssistant, Content: "So far: one note mentions the deadline; I could not finish the search."},
		Usage:   model.Usage{InputTokens: 60, OutputTokens: 20},
	}
	limit := golem.UsageLimit{OutputTokens: 50}
	ctx := context.Background()

	// Without WrapUp the run fails once the bound is crossed.
	plain, err := golem.New[struct{}, string](testmodel.New().Respond(request("a"), request("b"), answer),
		golem.DecodeText(),
		golem.WithTools[struct{}, string](search),
		golem.WithUsageLimit[struct{}, string](limit))
	if err != nil {
		fmt.Println("golem.New:", err)
		return
	}
	if _, err := plain.Run(ctx, golem.RunContext[struct{}]{}, "when is the deadline?"); err != nil {
		var limitErr *golem.UsageLimitError
		fmt.Println("without WrapUp: failed:", errors.As(err, &limitErr), "-", err)
	}

	// With WrapUp the same run ends with an answer.
	graceful, err := golem.New[struct{}, string](testmodel.New().Respond(request("a"), request("b"), answer),
		golem.DecodeText(),
		golem.WithTools[struct{}, string](search),
		golem.WithUsageLimit[struct{}, string](limit),
		golem.WithWrapUp[struct{}, string](""))
	if err != nil {
		fmt.Println("golem.New:", err)
		return
	}
	result, err := graceful.Run(ctx, golem.RunContext[struct{}]{}, "when is the deadline?")
	if err != nil {
		fmt.Println("Run:", err)
		return
	}
	fmt.Printf("with WrapUp: wrapped up = %v, tool calls = %d\n", result.WrappedUp, result.ToolCalls)
	fmt.Println("output:", result.Output)
}
