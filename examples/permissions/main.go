// Command permissions shows a rule-based permission policy gating tool
// calls: reads run freely, a delete pauses the run for approval, and a
// shell command that matches a deny rule is refused. The same pause is
// then resolved two ways — a person approves it, and an unattended run
// denies it with golem.DenyUnanswered. Offline: a scripted fake model,
// no network, no credentials.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/permission"
	"github.com/abubakarsiddik31/golem/testmodel"
	"github.com/abubakarsiddik31/golem/tool"
)

func main() {
	policy := permission.Policy{
		// Anything no rule names is allowed; an application that wants
		// the opposite sets Default to permission.Ask or permission.Deny.
		Default: permission.Allow,
		Rules: []permission.Rule{
			{Tool: "delete_*", Decision: permission.Ask, Reason: "deleting a file needs sign-off"},
			{Tool: "run_command", Decision: permission.Deny, Reason: "shell commands are disabled here",
				When: func(args json.RawMessage) bool { return strings.Contains(string(args), "rm ") }},
		},
	}
	gate, err := policy.Guard()
	if err != nil {
		fmt.Println("policy:", err)
		return
	}

	deleteFile := tool.MustNew(tool.Tool[struct{}]{
		Name:        "delete_file",
		Description: "Delete a file.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		Exec: func(_ context.Context, _ struct{}, args json.RawMessage) (tool.Result, error) {
			fmt.Println("  [tool] delete_file ran:", string(args))
			return tool.Text("deleted"), nil
		},
	})

	newAgent := func(responses ...model.Response) *golem.Agent[struct{}, string] {
		agent, err := golem.New[struct{}, string](testmodel.New().Respond(responses...),
			golem.DecodeText(),
			golem.WithTools[struct{}, string](deleteFile),
			golem.WithToolGuards[struct{}, string](gate))
		if err != nil {
			panic(err)
		}
		return agent
	}
	request := model.Response{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{
		{ID: "call-1", Name: "delete_file", Args: json.RawMessage(`{"path":"notes.txt"}`)},
	}}}
	answer := func(text string) model.Response {
		return model.Response{Message: model.Message{Role: model.RoleAssistant, Content: text}}
	}
	ctx := context.Background()
	runCtx := golem.RunContext[struct{}]{}

	// Attended: the policy pauses the run before delete_file executes;
	// a person approves, and the tool runs on resume.
	fmt.Println("attended run:")
	agent := newAgent(request, answer("notes.txt is gone"))
	paused, err := agent.Run(ctx, runCtx, "delete notes.txt")
	if err != nil {
		fmt.Println("run:", err)
		return
	}
	for _, call := range paused.Pending.Approvals {
		fmt.Printf("  approval needed for %s %s: %s\n", call.ToolName, call.Args, call.Reason)
	}
	resumed, err := agent.RunWithDeferredResults(ctx, runCtx, paused.Messages,
		golem.DeferredResults{Approvals: map[string]golem.Approval{"call-1": {Approved: true}}}, "")
	if err != nil {
		fmt.Println("resume:", err)
		return
	}
	fmt.Println("  output:", resumed.Output)

	// Unattended: nobody can answer, so DenyUnanswered turns the pause
	// into a refusal the model reads, and the run finishes.
	fmt.Println("unattended run:")
	agent = newAgent(request, answer("I could not delete notes.txt"))
	paused, err = agent.Run(ctx, runCtx, "delete notes.txt")
	if err != nil {
		fmt.Println("run:", err)
		return
	}
	resumed, err = agent.RunWithDeferredResults(ctx, runCtx, paused.Messages,
		golem.DenyUnanswered(paused.Pending, ""), "")
	if err != nil {
		fmt.Println("resume:", err)
		return
	}
	fmt.Println("  output:", resumed.Output)

	// Denied by rule: the policy blocks the call outright, so the model
	// reads a refusal and the run never pauses.
	fmt.Println("denied by rule:")
	decision, reason := policy.Evaluate(model.ToolCall{Name: "run_command", Args: json.RawMessage(`{"command":"rm -rf /"}`)})
	fmt.Printf("  run_command rm -rf: %s (%s)\n", decision, reason)
}
