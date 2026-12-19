package golem_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
)

// wrapUpOptions bounds output tokens at 2, so pauseResponse (3 output
// tokens, a tool request) crosses the bound mid-run.
func wrapUpOptions(wrap bool) []golem.Option[gateDeps, string] {
	opts := []golem.Option[gateDeps, string]{
		golem.WithUsageLimit[gateDeps, string](golem.UsageLimit{OutputTokens: 2}),
	}
	if wrap {
		opts = append(opts, golem.WithWrapUp[gateDeps, string](""))
	}
	return opts
}

func TestWrapUpAnswersInsteadOfFailingAtTheLimit(t *testing.T) {
	t.Parallel()
	client, agent, runs := guardedAgentWith(t, []model.Response{pauseResponse("delete_file"), finalResponse("partial answer")}, wrapUpOptions(true))
	result, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "clean up")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !result.WrappedUp || result.Output != "partial answer" {
		t.Fatalf("WrappedUp=%v output=%q, want the wrap-up answer", result.WrappedUp, result.Output)
	}
	if runs.runs != 0 {
		t.Fatalf("tool ran %d times after the limit was crossed", runs.runs)
	}
	sent := client.requests[1].Messages
	last, closing := sent[len(sent)-1], sent[len(sent)-2]
	if last.Role != model.RoleUser || last.Content != golem.DefaultWrapUp {
		t.Fatalf("last message = %#v, want the default wrap-up instruction", last)
	}
	if closing.Role != model.RoleTool || closing.ToolCallID != "call-1" || !strings.Contains(closing.Content, "Not executed") {
		t.Fatalf("unanswered call was not closed: %#v", closing)
	}
}

func TestWithoutWrapUpTheLimitStillFails(t *testing.T) {
	t.Parallel()
	_, agent, runs := guardedAgentWith(t, []model.Response{pauseResponse("delete_file"), finalResponse("x")}, wrapUpOptions(false))
	_, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "clean up")
	var limit *golem.UsageLimitError
	var runErr *golem.RunError
	if !errors.As(err, &limit) || !errors.As(err, &runErr) || runErr.Stage != golem.StageUsage {
		t.Fatalf("error = %v, want a usage-stage UsageLimitError", err)
	}
	// The bound is enforced at the crossing response, before its tools run.
	if runs.runs != 0 || runErr.Partial == nil || runErr.Partial.Requests != 1 {
		t.Fatalf("tool ran %d times, partial = %#v; want a stop at the crossing turn", runs.runs, runErr.Partial)
	}
}

func TestWrapUpStillFailsWhenTheModelAsksForToolsAgain(t *testing.T) {
	t.Parallel()
	_, agent, runs := guardedAgentWith(t, []model.Response{pauseResponse("delete_file"), pauseResponse("delete_file")}, wrapUpOptions(true))
	_, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "clean up")
	var limit *golem.UsageLimitError
	if !errors.As(err, &limit) {
		t.Fatalf("error = %v, want UsageLimitError", err)
	}
	if runs.runs != 0 {
		t.Fatalf("tool ran %d times", runs.runs)
	}
}

func TestWrapUpHonorsToolCallLimit(t *testing.T) {
	t.Parallel()
	// One tool execution is allowed; the second round of tool requests
	// would be the second execution, which pushes the run over after it
	// runs. The wrap-up fires before a third model turn.
	opts := []golem.Option[gateDeps, string]{
		golem.WithUsageLimit[gateDeps, string](golem.UsageLimit{ToolCalls: 1}),
		golem.WithWrapUp[gateDeps, string]("Summarize now."),
	}
	first := pauseResponse("delete_file")
	first.Usage = model.Usage{}
	second := pauseResponse("delete_file")
	second.Message.ToolCalls[0].ID = "call-2"
	second.Usage = model.Usage{}
	client, agent, runs := guardedAgentWith(t, []model.Response{first, second, finalResponse("summary")}, opts)
	result, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "clean up")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !result.WrappedUp || result.Output != "summary" || runs.runs != 2 {
		t.Fatalf("WrappedUp=%v output=%q runs=%d", result.WrappedUp, result.Output, runs.runs)
	}
	sent := client.requests[2].Messages
	if last := sent[len(sent)-1]; last.Content != "Summarize now." {
		t.Fatalf("instruction = %q, want the custom one", last.Content)
	}
}

func TestWrapUpWithinLimitIsInert(t *testing.T) {
	t.Parallel()
	opts := []golem.Option[gateDeps, string]{
		golem.WithUsageLimit[gateDeps, string](golem.UsageLimit{OutputTokens: 1000}),
		golem.WithWrapUp[gateDeps, string](""),
	}
	_, agent, runs := guardedAgentWith(t, []model.Response{pauseResponse("delete_file"), finalResponse("done")}, opts)
	result, err := agent.Run(context.Background(), golem.RunContext[gateDeps]{}, "clean up")
	if err != nil || result.WrappedUp || result.Output != "done" || runs.runs != 1 {
		t.Fatalf("err=%v WrappedUp=%v output=%q runs=%d", err, result.WrappedUp, result.Output, runs.runs)
	}
}
