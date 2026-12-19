package golem_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/guard"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/permission"
	"github.com/abubakarsiddik31/golem/tool"
)

// guardedAgent builds an agent whose delete_file tool never defers by
// itself, so any pause comes from the registered guards.
func guardedAgent(t *testing.T, responses []model.Response, guards ...guard.ToolGuard) (*queuedModel, *golem.Agent[gateDeps, string], *guardRecorder) {
	t.Helper()
	return guardedAgentWith(t, responses, nil, guards...)
}

// guardRecorder records the executions of the guarded delete_file tool.
type guardRecorder struct {
	runs int
	args []string
}

// guardedAgentWith is guardedAgent plus extra agent options.
func guardedAgentWith(t *testing.T, responses []model.Response, extra []golem.Option[gateDeps, string], guards ...guard.ToolGuard) (*queuedModel, *golem.Agent[gateDeps, string], *guardRecorder) {
	t.Helper()
	client := &queuedModel{responses: responses}
	runs := &guardRecorder{}
	deleteFile := tool.MustNew(tool.Tool[gateDeps]{
		Name:        "delete_file",
		Description: "Delete a file.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		Exec: func(_ context.Context, _ gateDeps, args json.RawMessage) (tool.Result, error) {
			runs.runs++
			runs.args = append(runs.args, string(args))
			return tool.Text("deleted"), nil
		},
	})
	opts := append([]golem.Option[gateDeps, string]{
		golem.WithTools[gateDeps, string](deleteFile),
		golem.WithToolGuards[gateDeps, string](guards...),
	}, extra...)
	agent, err := golem.New[gateDeps, string](client,
		golem.DecodeFunc[string](func(_ context.Context, r model.Response) (string, error) {
			return r.Message.Content, nil
		}), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client, agent, runs
}

func finalResponse(text string) model.Response {
	return model.Response{Message: model.Message{Role: model.RoleAssistant, Content: text}}
}

func askGuard(reason string) guard.ToolGuard {
	return func(context.Context, model.ToolCall) guard.Result { return guard.Ask(reason) }
}

func TestAskGuardPausesBeforeTheToolRuns(t *testing.T) {
	t.Parallel()
	_, agent, runs := guardedAgent(t, []model.Response{pauseResponse("delete_file")}, askGuard("confirm delete"))
	result := pausedRun(t, agent)
	if runs.runs != 0 {
		t.Fatalf("tool ran %d times before approval, want 0", runs.runs)
	}
	if result.Pending == nil || len(result.Pending.Approvals) != 1 {
		t.Fatalf("pending = %#v, want one approval", result.Pending)
	}
	got := result.Pending.Approvals[0]
	if got.ToolName != "delete_file" || got.Reason != "confirm delete" || string(got.Args) != `{"path":"notes.txt"}` {
		t.Fatalf("pending call = %#v", got)
	}
}

func TestAskGuardApprovalRunsTheToolOnResume(t *testing.T) {
	t.Parallel()
	_, agent, runs := guardedAgent(t, []model.Response{pauseResponse("delete_file"), finalResponse("done")}, askGuard("confirm"))
	paused := pausedRun(t, agent)
	result, err := agent.RunWithDeferredResults(context.Background(), golem.RunContext[gateDeps]{}, paused.Messages,
		golem.DeferredResults{Approvals: map[string]golem.Approval{"call-1": {Approved: true}}}, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if runs.runs != 1 || result.Output != "done" {
		t.Fatalf("runs=%d output=%q, want one approved execution", runs.runs, result.Output)
	}
}

func TestAskGuardDenialNeverRunsTheTool(t *testing.T) {
	t.Parallel()
	client, agent, runs := guardedAgent(t, []model.Response{pauseResponse("delete_file"), finalResponse("ok")}, askGuard("confirm"))
	paused := pausedRun(t, agent)
	_, err := agent.RunWithDeferredResults(context.Background(), golem.RunContext[gateDeps]{}, paused.Messages,
		golem.DeferredResults{Approvals: map[string]golem.Approval{"call-1": {Reason: "not today"}}}, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if runs.runs != 0 {
		t.Fatalf("denied call ran the tool %d times", runs.runs)
	}
	sent := client.requests[1].Messages
	if last := sent[len(sent)-1]; !strings.Contains(last.Content, "not today") {
		t.Fatalf("denial result = %#v, want the reason", last)
	}
}

func TestBlockAfterAskStillBlocks(t *testing.T) {
	t.Parallel()
	block := func(context.Context, model.ToolCall) guard.Result { return guard.Block("forbidden") }
	client, agent, runs := guardedAgent(t, []model.Response{pauseResponse("delete_file"), finalResponse("fine")}, askGuard("confirm"), block)
	result, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "delete")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Pending != nil || runs.runs != 0 || result.Output != "fine" {
		t.Fatalf("pending=%v runs=%d output=%q, want a block, not a pause", result.Pending, runs.runs, result.Output)
	}
	sent := client.requests[1].Messages
	if last := sent[len(sent)-1]; !strings.Contains(last.Content, "forbidden") {
		t.Fatalf("tool result = %q, want the block refusal", last.Content)
	}
}

func TestAskAtOtherBoundariesBlocks(t *testing.T) {
	t.Parallel()
	client := &queuedModel{responses: []model.Response{finalResponse("never")}}
	agent, err := golem.New[gateDeps, string](client,
		golem.DecodeFunc[string](func(_ context.Context, r model.Response) (string, error) { return r.Message.Content, nil }),
		golem.WithInputGuards[gateDeps, string](func(context.Context, string) guard.Result { return guard.Ask("nope") }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "hi")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(client.requests) != 0 || !strings.Contains(result.Output, "blocked") {
		t.Fatalf("requests=%d output=%q, want a fail-closed block", len(client.requests), result.Output)
	}
}

func TestPermissionPolicyGatesByRule(t *testing.T) {
	t.Parallel()
	g, err := permission.Policy{Rules: []permission.Rule{
		{Tool: "delete_*", Decision: permission.Ask, Reason: "deletes need sign-off"},
	}, Default: permission.Allow}.Guard()
	if err != nil {
		t.Fatalf("Guard: %v", err)
	}
	_, agent, runs := guardedAgent(t, []model.Response{pauseResponse("delete_file")}, g)
	result := pausedRun(t, agent)
	if runs.runs != 0 || result.Pending.Approvals[0].Reason != "deletes need sign-off" {
		t.Fatalf("runs=%d pending=%#v", runs.runs, result.Pending)
	}
}

func TestDenyUnansweredResolvesEveryPendingCall(t *testing.T) {
	t.Parallel()
	client, agent, runs := guardedAgent(t, []model.Response{pauseResponse("delete_file"), finalResponse("gave up")}, askGuard("confirm"))
	paused := pausedRun(t, agent)
	result, err := agent.RunWithDeferredResults(context.Background(), golem.RunContext[gateDeps]{}, paused.Messages,
		golem.DenyUnanswered(paused.Pending, ""), "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if runs.runs != 0 || result.Output != "gave up" {
		t.Fatalf("runs=%d output=%q", runs.runs, result.Output)
	}
	sent := client.requests[1].Messages
	if last := sent[len(sent)-1]; !strings.Contains(last.Content, "No one is available") {
		t.Fatalf("denial = %q, want the default unattended message", last.Content)
	}
}

func TestDenyUnansweredCoversExternalAndNil(t *testing.T) {
	t.Parallel()
	got := golem.DenyUnanswered(&golem.DeferredRequests{
		Approvals: []golem.PendingToolCall{{CallID: "a"}},
		External:  []golem.PendingToolCall{{CallID: "e"}},
	}, "custom")
	if got.Approvals["a"].Approved || got.Approvals["a"].Reason != "custom" || got.External["e"] == "" {
		t.Fatalf("results = %#v", got)
	}
	if empty := golem.DenyUnanswered(nil, ""); empty.Approvals != nil || empty.External != nil {
		t.Fatalf("nil pending = %#v, want zero results", empty)
	}
}

func TestApprovedResumeAppliesArgumentReplacement(t *testing.T) {
	t.Parallel()
	clamp := func(context.Context, model.ToolCall) guard.Result {
		return guard.Replace(`{"path":"/tmp/safe"}`)
	}
	_, agent, rec := guardedAgent(t, []model.Response{pauseResponse("delete_file"), finalResponse("done")}, clamp, askGuard("confirm"))
	paused := pausedRun(t, agent)
	if _, err := agent.RunWithDeferredResults(context.Background(), golem.RunContext[gateDeps]{}, paused.Messages,
		golem.DeferredResults{Approvals: map[string]golem.Approval{"call-1": {Approved: true}}}, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(rec.args) != 1 || rec.args[0] != `{"path":"/tmp/safe"}` {
		t.Fatalf("executed args = %v, want the replaced arguments", rec.args)
	}
}

func TestApprovedResumeStillEnforcesBlock(t *testing.T) {
	t.Parallel()
	var blocking bool
	gate := func(context.Context, model.ToolCall) guard.Result {
		if blocking {
			return guard.Block("policy changed")
		}
		return guard.Ask("confirm")
	}
	client, agent, rec := guardedAgent(t, []model.Response{pauseResponse("delete_file"), finalResponse("done")}, gate)
	paused := pausedRun(t, agent)
	blocking = true
	if _, err := agent.RunWithDeferredResults(context.Background(), golem.RunContext[gateDeps]{}, paused.Messages,
		golem.DeferredResults{Approvals: map[string]golem.Approval{"call-1": {Approved: true}}}, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if rec.runs != 0 {
		t.Fatalf("tool ran %d times; a Block must hold on the approved re-run", rec.runs)
	}
	sent := client.requests[1].Messages
	if last := sent[len(sent)-1]; !strings.Contains(last.Content, "policy changed") {
		t.Fatalf("result = %q, want the block refusal", last.Content)
	}
}

func TestApprovedResumeAppliesResultGuardsAndOutputLimit(t *testing.T) {
	t.Parallel()
	redact := guard.ResultGuard(func(context.Context, model.ToolCall, tool.Result) guard.Result {
		return guard.Replace("[redacted]")
	})
	client, agent, _ := guardedAgentWith(t, []model.Response{pauseResponse("delete_file"), finalResponse("done")},
		[]golem.Option[gateDeps, string]{golem.WithResultGuards[gateDeps, string](redact)}, askGuard("confirm"))
	paused := pausedRun(t, agent)
	if _, err := agent.RunWithDeferredResults(context.Background(), golem.RunContext[gateDeps]{}, paused.Messages,
		golem.DeferredResults{Approvals: map[string]golem.Approval{"call-1": {Approved: true}}}, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	sent := client.requests[1].Messages
	if last := sent[len(sent)-1]; last.Content != "[redacted]" {
		t.Fatalf("approved result = %q, want the result guard's replacement", last.Content)
	}
}
