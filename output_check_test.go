package golem_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
)

type checkDeps struct{ Verified map[string]bool }

func checkedAgent(t *testing.T, responses []model.Response, opts ...golem.Option[checkDeps, string]) (*queuedModel, *golem.Agent[checkDeps, string]) {
	t.Helper()
	client := &queuedModel{responses: responses}
	agent, err := golem.New[checkDeps, string](client, golem.DecodeText(), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client, agent
}

// verifyClaim rejects any answer not in deps.Verified, as a ModelRetry.
func verifyClaim(_ context.Context, rc golem.RunContext[checkDeps], answer string) error {
	if rc.Deps.Verified[answer] {
		return nil
	}
	return &model.ModelRetry{Err: fmt.Errorf("%q is not a verified record", answer)}
}

func TestOutputCheckLoopsTheRejectionBackToTheModel(t *testing.T) {
	t.Parallel()
	client, agent := checkedAgent(t, []model.Response{finalResponse("rec-404"), finalResponse("rec-7")},
		golem.WithOutputCheck[checkDeps, string](verifyClaim),
		golem.WithOutputRetries[checkDeps, string](1))
	result, err := agent.Run(context.Background(), golem.RunContext[checkDeps]{Deps: checkDeps{Verified: map[string]bool{"rec-7": true}}}, "which record?")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Output != "rec-7" || len(client.requests) != 2 {
		t.Fatalf("output=%q requests=%d, want a corrected second answer", result.Output, len(client.requests))
	}
	sent := client.requests[1].Messages
	if last := sent[len(sent)-1]; last.Role != model.RoleUser || !strings.Contains(last.Content, `"rec-404" is not a verified record`) {
		t.Fatalf("correction message = %#v, want the check's reason", last)
	}
}

func TestOutputCheckWithoutRetryBudgetFailsAtDecode(t *testing.T) {
	t.Parallel()
	_, agent := checkedAgent(t, []model.Response{finalResponse("rec-404"), finalResponse("rec-7")},
		golem.WithOutputCheck[checkDeps, string](verifyClaim))
	_, err := agent.Run(context.Background(), golem.RunContext[checkDeps]{}, "which record?")
	var runErr *golem.RunError
	var retry *model.ModelRetry
	if !errors.As(err, &runErr) || runErr.Stage != golem.StageDecode || !errors.As(err, &retry) {
		t.Fatalf("error = %v, want a decode-stage failure carrying the rejection", err)
	}
}

func TestOutputCheckHardErrorIsNotRetried(t *testing.T) {
	t.Parallel()
	boom := errors.New("verifier unavailable")
	client, agent := checkedAgent(t, []model.Response{finalResponse("x"), finalResponse("y")},
		golem.WithOutputCheck[checkDeps, string](func(context.Context, golem.RunContext[checkDeps], string) error { return boom }),
		golem.WithOutputRetries[checkDeps, string](3))
	_, err := agent.Run(context.Background(), golem.RunContext[checkDeps]{}, "go")
	if !errors.Is(err, boom) || len(client.requests) != 1 {
		t.Fatalf("error = %v requests=%d, want one attempt and the cause preserved", err, len(client.requests))
	}
}

func TestOutputChecksRunInOrderFirstRejectionWins(t *testing.T) {
	t.Parallel()
	var order []string
	first := func(context.Context, golem.RunContext[checkDeps], string) error {
		order = append(order, "first")
		return &model.ModelRetry{Err: errors.New("first says no")}
	}
	second := func(context.Context, golem.RunContext[checkDeps], string) error {
		order = append(order, "second")
		return nil
	}
	_, agent := checkedAgent(t, []model.Response{finalResponse("a")},
		golem.WithOutputCheck[checkDeps, string](first),
		golem.WithOutputCheck[checkDeps, string](second))
	if _, err := agent.Run(context.Background(), golem.RunContext[checkDeps]{}, "go"); err == nil {
		t.Fatal("a rejected output was accepted")
	}
	if strings.Join(order, ",") != "first" {
		t.Fatalf("ran %v, want only the first check", order)
	}
}

func TestNilOutputCheckFailsNew(t *testing.T) {
	t.Parallel()
	if _, err := golem.New[checkDeps, string](&queuedModel{}, golem.DecodeText(),
		golem.WithOutputCheck[checkDeps, string](nil)); err == nil {
		t.Fatal("a nil output check was accepted")
	}
}
