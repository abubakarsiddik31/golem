// Package runner orchestrates the sequential model/tool execution loop. It
// is internal: the public entry point is Agent.Run in the root package,
// which owns stage classification for returned errors.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/abubakarsiddik31/golem/guard"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/tool"
)

// ErrLoopLimit reports that the run exhausted its model turns before the
// model produced a response without tool calls. The core maps it to
// StageLoop.
var ErrLoopLimit = errors.New("runner: model turn limit exceeded")

// ErrContentFilter reports that the provider's safety filter stopped a
// response and the caller asked the loop to treat that as an error. The
// filtered response is returned on Outcome.Response and Outcome.Messages
// so the caller can classify it with evidence.
var ErrContentFilter = errors.New("runner: model response stopped by content filter")

// LoopError reports a tool call repeated beyond the configured bound. It
// carries the call that would have exceeded it so the core can expose a
// typed error with evidence.
type LoopError struct {
	Pattern   string
	ToolNames []string
	ToolName  string
	Args      json.RawMessage
	Count     int
	Threshold int
	Message   string
}

func (e *LoopError) Error() string {
	if e.ToolName != "" {
		return fmt.Sprintf("runner: %s loop on tool %q (%d, limit %d)", e.Pattern, e.ToolName, e.Count, e.Threshold)
	}
	return fmt.Sprintf("runner: %s loop (%d, limit %d)", e.Pattern, e.Count, e.Threshold)
}

// ToolError reports a tool execution failure or a model request for a tool
// that was not declared. The core maps it to StageTool and callers can
// reach the cause with errors.Is and errors.As. A tool rejection whose
// correction budget was exhausted lands here too, the *model.ModelRetry
// preserved in the chain.
type ToolError struct {
	ToolName string
	CallID   string
	Err      error
}

func (e *ToolError) Error() string {
	return fmt.Sprintf("runner: tool %q (call %q): %v", e.ToolName, e.CallID, e.Err)
}

// Unwrap exposes the originating tool error, or nil for an unknown tool.
func (e *ToolError) Unwrap() error {
	return e.Err
}

// CanceledError reports that a tool ended the run on purpose by returning
// the *tool.Canceled sentinel. The core maps it to the cancellation stage;
// the sentinel stays reachable through Unwrap for errors.As.
type CanceledError struct {
	ToolName string
	CallID   string
	Err      error
}

func (e *CanceledError) Error() string {
	return fmt.Sprintf("runner: tool %q (call %q) canceled the run: %v", e.ToolName, e.CallID, e.Err)
}

// Unwrap exposes the *tool.Canceled sentinel.
func (e *CanceledError) Unwrap() error {
	return e.Err
}

// Outcome is the terminal state of a loop: the final response, the full
// ordered conversation evidence, usage summed across turns, the last
// turn's terminal cause, and activity counts for usage bounds. An error
// return keeps the evidence the loop accumulated: Messages runs through
// the last completed model turn — a failed provider call contributes
// nothing, a tool batch that fails contributes none of its results, and
// a tool batch ended by the *tool.Canceled sentinel keeps the results
// recorded before the stop plus the synthesized closings after it —
// Usage sums the completed turns, FinishReason is the last completed
// turn's cause, and the counts include the failed provider attempt.
// Callers surface that partial evidence; a run that failed before any
// activity returns the zero Outcome.
type Outcome struct {
	Response model.Response
	Messages []model.Message
	Usage    model.Usage
	// FinishReason is the provider's terminal cause of the last
	// completed model turn: the final response's cause on success, the
	// last completed turn's cause on failure.
	FinishReason model.FinishReason
	// ModelCalls counts provider calls, including retried attempts.
	ModelCalls int
	// ToolExecutions counts tool executions attempted; unknown-tool
	// requests and interrupted output-tool co-emissions do not count.
	// Calls that deferred do not count either; their approved re-runs on
	// resume do.
	ToolExecutions int
	// Pending is non-empty when the loop paused on deferred tool calls:
	// the run ended mid-conversation awaiting their resolution. Response
	// is the assistant turn that requested the calls, and Messages ends
	// with the results of the batch's executed calls only.
	Pending []PendingCall
	// WrappedUp reports that a Budget bound ended the run through the
	// WrapUp turn: the final response answers a run that ran out of
	// budget.
	WrappedUp bool
}

// PendingCall is one tool call that deferred instead of executing.
type PendingCall struct {
	Call model.ToolCall
	// Defer is the sentinel the tool returned, with its kind and reason.
	Defer tool.Deferred
}

// RetryConfig bounds and paces retries of failed model calls.
// Tool executions and output decoding are never retried; tool rejections
// are fed back to the model under their own budget instead.
type RetryConfig struct {
	// MaxAttempts bounds model calls per turn, including the first. It must
	// be at least 1; 1 disables retries.
	MaxAttempts int
	// Backoff returns the wait after the 1-based number of the attempt that
	// just failed, before the next attempt. nil means no wait.
	Backoff func(attempt int) time.Duration
}

// SpillConfig configures lossless spill of oversized tool results.
type SpillConfig struct {
	Threshold int
	Put       func(ctx context.Context, text string) (handle string, err error)
}

// SummaryConfig configures summarization of oversized tool results.
type SummaryConfig struct {
	Threshold int
	Summarize func(ctx context.Context, toolName, text string) (string, error)
}

// ToolConfig controls execution of declared tools. Zero values preserve the
// original sequential behavior: no default timeout and no parallel calls.
type ToolConfig struct {
	// Budget, when non-nil, is checked after each model response and
	// before each following turn with the loop's own cumulative usage
	// and activity. A non-nil error ends the run with that error — or,
	// with WrapUp set, grants one final turn; see WrapUp.
	Budget func(usage model.Usage, modelCalls, toolExecutions int) error
	// WrapUp, when non-empty and Budget reports an error, answers the
	// bound with one last model turn instead of failing: tool calls the
	// model requested are closed unexecuted, WrapUp is sent as a user
	// message, and that turn runs with Budget unchecked. If the turn
	// still requests tools, the run fails with the Budget error.
	WrapUp         string
	DefaultRetries int
	DefaultTimeout time.Duration
	Parallel       bool
	// Search, when non-nil, hides the tools it names behind a
	// runner-owned discovery tool and advertises a match from the next
	// request onward; see SearchConfig.
	Search *SearchConfig
	// ToolGuards run over each call's arguments in order before the
	// tool executes; see guard.ApplyToolCall. A blocked or rejected
	// call never executes.
	ToolGuards []guard.ToolGuard
	// ResultGuards run over each successful tool result in order
	// before the model sees it; see guard.ApplyToolResult.
	ResultGuards []guard.ResultGuard
	// OutputLimit caps each tool result's text before it enters history,
	// in bytes; zero disables the cap. A tool's MaxOutputBytes overrides
	// it. The reduced text is what the model sees and what persists.
	OutputLimit int
	// LoopThreshold bounds how many times one tool call — same name and
	// canonically equal arguments — may be requested in a run. Zero
	// disables the check; the call that would exceed the bound fails the
	// run before it executes.
	LoopThreshold int
	// Loop configures the broader loop checks; LoopThreshold is the
	// legacy repeated-call shorthand.
	Loop *LoopConfig
	// Spill, when non-nil, stores result text at or above its threshold
	// and replaces it with a marker. Put failures fall back to
	// OutputLimit.
	Spill *SpillConfig
	// Summary, when non-nil, condenses result text at or above its
	// threshold. A summary error or empty result falls back to
	// OutputLimit.
	Summary *SummaryConfig
	// Prepare, when non-nil, filters or rewrites the advertised tool
	// specs before every model request. Returned specs must name tools
	// that were already declared this turn — it cannot add callable
	// tools — and must keep the configured output tool when one is
	// active. A non-nil error ends the run before the request is sent.
	Prepare func(ctx context.Context, specs []model.ToolSpec) ([]model.ToolSpec, error)
	// RejectContentFilter stops the run when a model response carries
	// FinishContentFilter, before tool calls in that response execute.
	// The loop returns ErrContentFilter with the response preserved on
	// the outcome.
	RejectContentFilter bool
}

// EventKind identifies one observable point of the execution loop.
type EventKind string

const (
	// EventRunStart precedes a run's first model turn, after
	// configuration is validated. It is the first event of a run and is
	// followed, eventually, by exactly one EventRunEnd.
	EventRunStart EventKind = "run_start"
	// EventRunEnd follows a run's terminal point: success, failure,
	// cancellation, loop exhaustion, or a pause on deferred calls. It
	// carries the run's accumulated usage and, on failure, the terminal
	// error. It is the last event of a run; no other event of that run
	// follows it.
	EventRunEnd EventKind = "run_end"
	// EventModelStart precedes one provider call attempt.
	EventModelStart EventKind = "model_start"
	// EventModelEnd follows one provider call attempt, carrying the
	// attempt's usage and error.
	EventModelEnd EventKind = "model_end"
	// EventToolStart precedes one tool execution.
	EventToolStart EventKind = "tool_start"
	// EventToolEnd follows one tool execution, carrying the result or the
	// error; a correction rejection carries a *model.ModelRetry error.
	EventToolEnd EventKind = "tool_end"
	// EventOutputRejected marks a decoder rejection starting a correction
	// round. The agent emits it; the runner loop never does, because only
	// the agent knows the decoder's verdict.
	EventOutputRejected EventKind = "output_rejected"
	// EventDeferred marks a tool call that deferred instead of executing:
	// the run pauses with the call pending, surfaced in Outcome.Pending.
	// No EventToolEnd follows for a deferred call.
	EventDeferred EventKind = "deferred"
	// EventCanceled marks the tool call that ended the run with the
	// *tool.Canceled sentinel: the boundary after which nothing else
	// executes. It follows the cancelling call's tool-end event; CallID
	// and ToolName identify the call and Err carries the sentinel.
	EventCanceled EventKind = "canceled"
)

// Event is one observation of an executing run. The fields a kind
// carries are documented on the kind; the rest are zero. Kind, order,
// and per-kind field meaning are a compatibility promise for observers.
type Event struct {
	// Kind identifies which fields carry meaning.
	Kind EventKind
	// Turn indexes the model turn within the current loop. Correction
	// rounds restart the loop; EventOutputRejected marks the boundary.
	Turn int
	// Attempt is the 1-based provider call attempt within the turn.
	Attempt int
	// CallID and ToolName identify one requested tool execution.
	CallID   string
	ToolName string
	// Args is the raw model-produced argument object of the call.
	Args json.RawMessage
	// Result is the tool result text of a successful execution.
	Result string
	// Parts is the non-text evidence a successful execution produced;
	// mirrors the parts stored on the tool message.
	Parts []model.Part
	// Err is the attempt or execution error. A correction rejection
	// carries *model.ModelRetry.
	Err error
	// Usage is the provider-recorded consumption of one attempt.
	Usage model.Usage
	// RunID and ConversationID identify the emitting run and the
	// conversation it continues; constant across every event of one
	// run, so a shared agent's interleaved event streams stay
	// attributable.
	RunID          string
	ConversationID string
}

// RunIdentity is the identity a run stamps on its evidence: the run
// itself and the conversation it continues. The agent resolves both
// before the loop — the run ID minted per run unless supplied, the
// conversation ID inherited from history unless pinned — and the runner
// applies them to every message it adds and every event it emits.
type RunIdentity struct {
	RunID          string
	ConversationID string
}

// Stamp marks a run-created message with the run's identity.
func (ids RunIdentity) Stamp(message *model.Message) {
	message.RunID = ids.RunID
	message.ConversationID = ids.ConversationID
}

// Observer receives run events synchronously, in deterministic
// execution order: EventRunStart first, then model attempts in call
// order — tool starts before and tool ends after execution, with
// parallel groups emitting starts in model emission order before the
// group runs and ends in the same order after it completes — and
// EventRunEnd last, on every terminal path. A call whose execution returns a deferred sentinel
// reports EventDeferred in place of its tool end, in emission order
// within its group. A call whose execution returns the *tool.Canceled
// sentinel reports EventCanceled right after its tool end, as the final
// tool event of the run; calls of groups the stop prevented from
// starting emit nothing. Observers run inline with execution and must
// not block; cancel the run context to stop the run from an observer.
type Observer func(Event)

// emitEvent forwards event to emit when one is registered.
func emitEvent(emit Observer, event Event) {
	if emit != nil {
		emit(event)
	}
}

// Execute runs the sequential loop: call the model,
// execute any requested tool calls in order, append the evidence, and
// repeat until the model responds without tool calls or a limit or error
// ends the run. The caller's context is checked before every model call
// and tool execution. maxIterations bounds model turns and must be
// at least 1; retry bounds retried model calls per turn.
// toolRetries bounds how many tool rejections — errors carrying
// *model.ModelRetry — are fed back to the model for correction per run;
// it must not be negative. outputTool names a synthesized tool whose call
// ends the run as the final output; empty means no output tool.
func Execute[Deps any](
	ctx context.Context,
	m model.Model,
	tools []tool.Tool[Deps],
	deps Deps,
	req model.Request,
	maxIterations int,
	retry RetryConfig,
	toolRetries int,
	outputTool string,
) (Outcome, error) {
	return ExecuteWithToolConfig(ctx, m, tools, deps, req, maxIterations, retry,
		ToolConfig{DefaultRetries: toolRetries}, outputTool, nil, nil, RunIdentity{})
}

// ExecuteWithToolConfig runs the loop with explicit tool policy and an
// optional event observer; see Observer for the ordering guarantees.
// ids stamps every message the loop adds and every event it emits with
// the run's identity.
func ExecuteWithToolConfig[Deps any](
	ctx context.Context,
	m model.Model,
	tools []tool.Tool[Deps],
	deps Deps,
	req model.Request,
	maxIterations int,
	retry RetryConfig,
	toolConfig ToolConfig,
	outputTool string,
	emit Observer,
	preSend func(ctx context.Context, req model.Request) error,
	ids RunIdentity,
) (Outcome, error) {
	if retry.MaxAttempts < 1 {
		return Outcome{}, fmt.Errorf("runner: retry MaxAttempts must be at least 1, got %d", retry.MaxAttempts)
	}
	emit = observeIdentity(emit, ids)
	return execute(ctx, tools, deps, req, maxIterations, toolConfig, outputTool, emit, preSend, ids,
		func(ctx context.Context, request model.Request, turn int) (model.Response, int, error) {
			return generate(ctx, m, request, retry, turn, emit)
		})
}

// ExecuteStream runs the same loop as Execute over streamed model calls:
// every fragment is forwarded to onDelta in arrival order,
// across tool turns and correction feedbacks, and the outcome is the
// assembled run, identical in shape to Execute's. The model must
// implement model.StreamingModel. There is deliberately no retry
// parameter: streamed turns are single-attempt, because retrying a
// stream would replay fragments the caller has already seen; retryable
// failures fail the run classified. A non-nil error from onDelta stops
// the run and is returned as-is. outputTool names a synthesized tool
// whose call ends the run as the final output; empty means no output tool.
func ExecuteStream[Deps any](
	ctx context.Context,
	m model.Model,
	tools []tool.Tool[Deps],
	deps Deps,
	req model.Request,
	maxIterations int,
	toolRetries int,
	outputTool string,
	onDelta func(model.Delta) error,
) (Outcome, error) {
	return ExecuteStreamWithToolConfig(ctx, m, tools, deps, req, maxIterations,
		ToolConfig{DefaultRetries: toolRetries}, outputTool, nil, onDelta, nil, RunIdentity{})
}

// ExecuteStreamWithToolConfig runs streamed turns with explicit tool
// policy and an optional event observer; see Observer for the ordering
// guarantees. ids stamps every message the loop adds and every event it
// emits with the run's identity.
func ExecuteStreamWithToolConfig[Deps any](
	ctx context.Context,
	m model.Model,
	tools []tool.Tool[Deps],
	deps Deps,
	req model.Request,
	maxIterations int,
	toolConfig ToolConfig,
	outputTool string,
	emit Observer,
	onDelta func(model.Delta) error,
	preSend func(ctx context.Context, req model.Request) error,
	ids RunIdentity,
) (Outcome, error) {
	streamer, ok := m.(model.StreamingModel)
	if !ok {
		return Outcome{}, fmt.Errorf("runner: model %T does not support streaming", m)
	}
	emit = observeIdentity(emit, ids)
	return execute(ctx, tools, deps, req, maxIterations, toolConfig, outputTool, emit, preSend, ids,
		func(ctx context.Context, request model.Request, turn int) (model.Response, int, error) {
			emitEvent(emit, Event{Kind: EventModelStart, Turn: turn, Attempt: 1})
			response, err := streamer.GenerateStream(ctx, request, onDelta)
			event := Event{Kind: EventModelEnd, Turn: turn, Attempt: 1, Usage: response.Usage}
			if err != nil {
				event.Err = err
			}
			emitEvent(emit, event)
			return response, 1, err
		})
}

// observeIdentity binds a run's identity to its observer: every event
// the run emits carries the same RunID and ConversationID. A nil
// observer stays nil.
func observeIdentity(emit Observer, ids RunIdentity) Observer {
	if emit == nil {
		return nil
	}
	base := emit
	return func(event Event) {
		event.RunID, event.ConversationID = ids.RunID, ids.ConversationID
		base(event)
	}
}

// turnCall produces one model response for a turn and reports how many
// provider calls the turn consumed, retries included. Injecting it lets
// the loop run over plain or streamed model calls without duplicating
// policy. turn is the 0-based index of the turn in this loop, for event
// attribution.
type turnCall func(ctx context.Context, request model.Request, turn int) (model.Response, int, error)

// runCounts accumulates activity across the turns of one loop.
type runCounts struct {
	modelCalls     int
	toolExecutions int
}

// execute is the shared loop of Execute and ExecuteStream: identical
// turn limits, tool execution, rejection feedback, and evidence order.
// outputTool, when non-empty, names the synthesized output tool: the
// model's first call to it ends the run. preSend, when non-nil, runs
// before every model call; a non-nil error ends the run before the
// request is sent, with the evidence accumulated so far. ids stamps
// the messages the loop adds — assistant turns and the tool results —
// with the run's identity; the request's own messages pass through
// untouched.
func execute[Deps any](
	ctx context.Context,
	tools []tool.Tool[Deps],
	deps Deps,
	req model.Request,
	maxIterations int,
	toolConfig ToolConfig,
	outputTool string,
	emit Observer,
	preSend func(ctx context.Context, req model.Request) error,
	ids RunIdentity,
	call turnCall,
) (outcome Outcome, err error) {
	var counts runCounts
	if maxIterations < 1 {
		return Outcome{}, fmt.Errorf("runner: maxIterations must be at least 1, got %d", maxIterations)
	}
	if toolConfig.DefaultRetries < 0 {
		return Outcome{}, fmt.Errorf("runner: default tool retries must not be negative, got %d", toolConfig.DefaultRetries)
	}
	if toolConfig.DefaultTimeout < 0 {
		return Outcome{}, fmt.Errorf("runner: default tool timeout must not be negative, got %s", toolConfig.DefaultTimeout)
	}
	if len(req.ToolSpecs) == 0 && len(tools) > 0 && toolConfig.Search == nil {
		return Outcome{}, fmt.Errorf("runner: tools registered without matching tool specs")
	}
	if outputTool != "" && findSpec(req.ToolSpecs, outputTool) == nil {
		return Outcome{}, fmt.Errorf("runner: output tool %q has no matching tool spec", outputTool)
	}

	// The run's boundary events bracket everything the loop emits, so a
	// tracer can open one root span per run. They fire on every terminal
	// path — success, failure, cancellation, loop exhaustion, and the
	// deferred pause — because the deferred call below runs on each.
	emitEvent(emit, Event{Kind: EventRunStart})
	defer func() {
		emitEvent(emit, Event{Kind: EventRunEnd, Usage: outcome.Usage, Err: err})
	}()

	index := newSearchIndex(toolConfig.Search, tools)
	dispatch := tools
	if index != nil {
		dispatch = make([]tool.Tool[Deps], 0, len(tools)+1)
		dispatch = append(dispatch, tools...)
		dispatch = append(dispatch, searchTool[Deps](index))
	}

	messages := make([]model.Message, len(req.Messages))
	copy(messages, req.Messages)
	var usage model.Usage
	var lastFinish model.FinishReason
	feedbacks := make(map[string]int)
	repeats := make(map[string]int)
	var loopState *loopState
	if toolConfig.Loop != nil {
		loopState = newLoopState(*toolConfig.Loop)
	}

	wrapped := false
	// budgetStop answers a crossed Budget bound: with WrapUp set it
	// closes any unanswered tool calls, appends the wrap-up instruction,
	// and reports true so the loop runs the final turn; otherwise the
	// caller fails the run with err.
	budgetStop := func(pending []model.ToolCall) bool {
		if toolConfig.WrapUp == "" || wrapped {
			return false
		}
		for _, c := range pending {
			closing := model.Message{Role: model.RoleTool, ToolCallID: c.ID, ToolName: c.Name,
				Content: "Not executed: the run reached its usage limit."}
			ids.Stamp(&closing)
			messages = append(messages, closing)
		}
		instruction := model.Message{Role: model.RoleUser, Content: toolConfig.WrapUp}
		ids.Stamp(&instruction)
		messages = append(messages, instruction)
		wrapped = true
		return true
	}

	for turn := 0; ; turn++ {
		if err := ctx.Err(); err != nil {
			return partialOutcome(messages, usage, counts, lastFinish), err
		}
		if turn > 0 && toolConfig.Budget != nil && !wrapped {
			if berr := toolConfig.Budget(usage, counts.modelCalls, counts.toolExecutions); berr != nil {
				if !budgetStop(nil) {
					return partialOutcome(messages, usage, counts, lastFinish), berr
				}
			}
		}
		turnLimit := maxIterations
		if wrapped {
			turnLimit++ // the wrap-up turn is on top of the iteration bound
		}
		if turn >= turnLimit {
			return partialOutcome(messages, usage, counts, lastFinish), fmt.Errorf("%w after %d turns", ErrLoopLimit, maxIterations)
		}
		specs := advertisedSpecs(index, req.ToolSpecs, tools, messages)
		if toolConfig.Prepare != nil {
			prepared, err := toolConfig.Prepare(ctx, append([]model.ToolSpec(nil), specs...))
			if err != nil {
				return partialOutcome(messages, usage, counts, lastFinish), err
			}
			if err := validatePreparedSpecs(specs, prepared, outputTool); err != nil {
				return partialOutcome(messages, usage, counts, lastFinish), err
			}
			specs = prepared
		}
		request := model.Request{Messages: messages, ToolSpecs: specs, OutputSchema: req.OutputSchema}
		if preSend != nil {
			if err := preSend(ctx, request); err != nil {
				return partialOutcome(messages, usage, counts, lastFinish), err
			}
		}

		response, providerCalls, err := call(ctx, request, turn)
		if err != nil {
			counts.modelCalls += providerCalls
			return partialOutcome(messages, usage, counts, lastFinish), err
		}
		counts.modelCalls += providerCalls
		lastFinish = response.FinishReason
		// priorMessages is the history the model actually answered: a
		// search in this same response has not been seen yet, so it must
		// not reveal a tool for calls in the same batch.
		priorMessages := messages
		ids.Stamp(&response.Message)
		messages = append(messages, response.Message)
		usage.InputTokens += response.Usage.InputTokens
		usage.OutputTokens += response.Usage.OutputTokens
		usage.CacheReadTokens += response.Usage.CacheReadTokens
		usage.CacheWriteTokens += response.Usage.CacheWriteTokens
		usage.ReasoningTokens += response.Usage.ReasoningTokens

		if toolConfig.RejectContentFilter && response.FinishReason == model.FinishContentFilter {
			return Outcome{Response: response, Messages: messages, Usage: usage,
				FinishReason: response.FinishReason,
				ModelCalls:   counts.modelCalls, ToolExecutions: counts.toolExecutions}, ErrContentFilter
		}

		if toolConfig.Budget != nil && len(response.Message.ToolCalls) > 0 {
			if berr := toolConfig.Budget(usage, counts.modelCalls, counts.toolExecutions); berr != nil {
				_, answers := findCallByName(response.Message.ToolCalls, outputTool)
				switch {
				case outputTool != "" && answers:
					// The model is finishing; the caller's post-run
					// check decides what a crossed bound means.
				case wrapped:
					// The wrap-up turn may only answer; a tool request
					// there means the model could not finish in budget.
					return partialOutcome(messages, usage, counts, lastFinish), berr
				case budgetStop(response.Message.ToolCalls):
					continue
				default:
					return partialOutcome(messages, usage, counts, lastFinish), berr
				}
			}
		}

		if len(response.Message.ToolCalls) == 0 {
			outcome := Outcome{Response: response, Messages: messages, Usage: usage,
				FinishReason: response.FinishReason, WrappedUp: wrapped,
				ModelCalls: counts.modelCalls, ToolExecutions: counts.toolExecutions}
			if loopState != nil {
				if loopErr := loopState.checkText(response.Message.Content); loopErr != nil {
					if loopState.cfg.Action == LoopNudge {
						messages = append(messages, nudgeMessage(loopErr))
						loopState.reset()
						continue
					}
					return outcome, loopErr
				}
			}
			return outcome, nil
		}

		if outputTool != "" {
			if call, ok := findCallByName(response.Message.ToolCalls, outputTool); ok {
				outcome := finishOnOutput(messages, usage, response, call)
				outcome.ModelCalls = counts.modelCalls
				outcome.ToolExecutions = counts.toolExecutions
				outcome.FinishReason = response.FinishReason
				outcome.WrappedUp = wrapped
				return outcome, nil
			}
		}

		if err := index.checkAvailable(response.Message.ToolCalls, priorMessages); err != nil {
			return partialOutcome(messages, usage, counts, lastFinish), err
		}
		if loopState != nil {
			if loopErr := loopState.checkPre(response.Message.ToolCalls); loopErr != nil {
				if loopState.cfg.Action == LoopNudge {
					messages = append(messages, nudgeToolResults(response.Message.ToolCalls, loopErr.Message)...)
					messages = append(messages, nudgeMessage(loopErr))
					loopState.reset()
					continue
				}
				return partialOutcome(messages, usage, counts, lastFinish), loopErr
			}
		}

		toolMessages, pending, err := runToolCalls(ctx, dispatch, deps, response.Message.ToolCalls, toolConfig, feedbacks, repeats, &counts, turn, emit)
		if err != nil {
			// A canceled run keeps the batch's recorded results and
			// synthesized closings as evidence; every other failure
			// contributes none of its results.
			var canceled *CanceledError
			if errors.As(err, &canceled) && len(toolMessages) > 0 {
				for i := range toolMessages {
					ids.Stamp(&toolMessages[i])
				}
				messages = append(messages, toolMessages...)
			}
			return partialOutcome(messages, usage, counts, lastFinish), err
		}
		for i := range toolMessages {
			ids.Stamp(&toolMessages[i])
		}
		messages = append(messages, toolMessages...)
		if len(pending) > 0 {
			return Outcome{Response: response, Messages: messages, Usage: usage,
				FinishReason: response.FinishReason,
				ModelCalls:   counts.modelCalls, ToolExecutions: counts.toolExecutions, Pending: pending}, nil
		}
		if loopState != nil {
			loopState.commitCalls(response.Message.ToolCalls)
			if loopErr := loopState.commitResults(response.Message.ToolCalls, toolMessages); loopErr != nil {
				if loopState.cfg.Action == LoopNudge {
					messages = append(messages, nudgeMessage(loopErr))
					loopState.reset()
					continue
				}
				return partialOutcome(messages, usage, counts, lastFinish), loopErr
			}
		}
	}
}

// validatePreparedSpecs enforces the contract of ToolConfig.Prepare:
// preparation may filter or rewrite the specs advertised this turn, but
// it cannot invent a callable tool or remove the output tool the run
// needs to finish. Duplicate names and malformed schemas fail before the
// request, so a bad prepare function cannot send an unrunnable request.
func validatePreparedSpecs(declared, prepared []model.ToolSpec, outputTool string) error {
	allowed := make(map[string]struct{}, len(declared))
	for _, spec := range declared {
		allowed[spec.Name] = struct{}{}
	}
	seen := make(map[string]struct{}, len(prepared))
	for _, spec := range prepared {
		if spec.Name == "" {
			return fmt.Errorf("runner: prepared tool spec has an empty name")
		}
		if _, ok := allowed[spec.Name]; !ok {
			return fmt.Errorf("runner: prepared tools added %q, which is not declared this turn", spec.Name)
		}
		if _, duplicate := seen[spec.Name]; duplicate {
			return fmt.Errorf("runner: prepared tools contain %q more than once", spec.Name)
		}
		if len(spec.Schema) == 0 || !json.Valid(spec.Schema) {
			return fmt.Errorf("runner: prepared tool %q has no valid schema", spec.Name)
		}
		seen[spec.Name] = struct{}{}
	}
	if outputTool != "" {
		if _, ok := seen[outputTool]; !ok {
			return fmt.Errorf("runner: prepared tools removed the output tool %q", outputTool)
		}
	}
	return nil
}

// partialOutcome packages the evidence a failed loop accumulated, so a
// run that errors keeps its transcript, usage, activity counts, and the
// last completed turn's terminal cause.
func partialOutcome(messages []model.Message, usage model.Usage, counts runCounts, finish model.FinishReason) Outcome {
	return Outcome{Messages: messages, Usage: usage, FinishReason: finish,
		ModelCalls: counts.modelCalls, ToolExecutions: counts.toolExecutions}
}

type toolCallResult[Deps any] struct {
	call     model.ToolCall
	declared tool.Tool[Deps]
	result   tool.Result
	err      error
	// guarded marks a call a guard resolved without executing the
	// tool: blocked or rejected before exec, or a result a guard
	// blocked after exec. It does not count toward tool activity.
	guarded bool
}

// runToolCalls validates every requested call, executes them either in
// emission order or concurrent barrier-separated groups, then emits results
// in emission order regardless of completion order. A call whose execution
// returns a *tool.Deferred sentinel is not executed to a result: it is
// recorded as pending, reported with EventDeferred, and the batch's other
// calls still run. A call whose execution returns the *tool.Canceled
// sentinel ends the run: executed calls before it in emission order keep
// their recorded results, the cancelling call and everything after it —
// same-group siblings included — are closed with the synthesized
// interrupted result, later groups never start, and a pause is discarded.
// The returned messages carry results for the executed calls plus those
// synthesized closings; pending lists every deferred call in emission
// order, nil when the run was canceled.
func runToolCalls[Deps any](ctx context.Context, tools []tool.Tool[Deps], deps Deps, calls []model.ToolCall, config ToolConfig, feedbacks, repeats map[string]int, counts *runCounts, turn int, emit Observer) ([]model.Message, []PendingCall, error) {
	results := make([]toolCallResult[Deps], len(calls))
	for i, call := range calls {
		declared, ok := findTool(tools, call.Name)
		if !ok {
			return nil, nil, &ToolError{ToolName: call.Name, CallID: call.ID, Err: fmt.Errorf("tool was not declared for this run")}
		}
		results[i] = toolCallResult[Deps]{call: call, declared: declared}
	}
	if config.LoopThreshold > 0 {
		for _, item := range results {
			fingerprint := toolCallFingerprint(item.call)
			repeats[fingerprint]++
			if repeats[fingerprint] > config.LoopThreshold {
				return nil, nil, &LoopError{
					Pattern:   "repeated_call",
					ToolNames: []string{item.call.Name},
					ToolName:  item.call.Name,
					Args:      append(json.RawMessage(nil), item.call.Args...),
					Count:     repeats[fingerprint],
					Threshold: config.LoopThreshold,
				}
			}
		}
	}
	for start := 0; start < len(results); {
		end := start + 1
		if config.Parallel && !results[start].declared.Sequential {
			for end < len(results) && !results[end].declared.Sequential {
				end++
			}
		}
		runToolGroup(ctx, results[start:end], deps, config, config.DefaultTimeout, config.Parallel && end-start > 1, counts, turn, emit)
		if groupCanceled(results[start:end]) {
			// The stop ends the batch: work that had not started never
			// runs, so the caller's stop gesture cannot launch it.
			break
		}
		start = end
	}
	messages := make([]model.Message, 0, len(results))
	var pending []PendingCall
	var canceledErr *CanceledError
	for _, item := range results {
		if canceledErr != nil {
			break
		}
		var deferred *tool.Deferred
		if item.err != nil && errors.As(item.err, &deferred) {
			if deferred.Kind != tool.DeferApproval && deferred.Kind != tool.DeferExternal {
				return nil, nil, &ToolError{ToolName: item.call.Name, CallID: item.call.ID,
					Err: fmt.Errorf("tool deferred without a kind: %w", item.err)}
			}
			pending = append(pending, PendingCall{Call: item.call, Defer: *deferred})
			continue
		}
		if item.err == nil {
			for j, part := range item.result.Parts {
				if err := part.Validate(); err != nil {
					return nil, nil, &ToolError{ToolName: item.call.Name, CallID: item.call.ID,
						Err: fmt.Errorf("tool produced an invalid part %d: %w", j, err)}
				}
			}
			messages = append(messages, model.Message{Role: model.RoleTool, ToolCallID: item.call.ID,
				ToolName: item.call.Name, Content: item.result.Text, Parts: item.result.Parts})
			continue
		}
		// Cancellation and deadlines keep their identity through the
		// ToolError chain — errors.Is still matches them — while gaining
		// the tool stage, so a run stopped inside a tool reports where it
		// stopped.
		if errors.Is(item.err, context.Canceled) || errors.Is(item.err, context.DeadlineExceeded) {
			return nil, nil, &ToolError{ToolName: item.call.Name, CallID: item.call.ID, Err: item.err}
		}
		// A deliberate stop is the tool's authority over the run, not a
		// failure: close out the batch cleanly instead of aborting.
		var stopped *tool.Canceled
		if errors.As(item.err, &stopped) {
			canceledErr = &CanceledError{ToolName: item.call.Name, CallID: item.call.ID, Err: item.err}
			emitEvent(emit, Event{Kind: EventCanceled, Turn: turn, CallID: item.call.ID, ToolName: item.call.Name, Err: item.err})
			continue
		}
		// A definitive failure is the tool's result, not a correction
		// request: record it, let the model decide what to do next, and
		// leave the retry budget alone.
		var failed *tool.Failed
		if errors.As(item.err, &failed) {
			messages = append(messages, model.Message{Role: model.RoleTool, ToolCallID: item.call.ID,
				ToolName: item.call.Name, Content: failed.Reason, Failed: true})
			continue
		}
		var rejection *model.ModelRetry
		limit := config.DefaultRetries
		if item.declared.MaxRetries != nil {
			limit = *item.declared.MaxRetries
		}
		if feedbacks[item.declared.Name] < limit && errors.As(item.err, &rejection) {
			feedbacks[item.declared.Name]++
			messages = append(messages, model.Message{Role: model.RoleTool, ToolCallID: item.call.ID, ToolName: item.call.Name,
				Content: fmt.Sprintf("Your tool call was rejected: %v. Correct the arguments and call the tool again.", rejection.Err)})
			continue
		}
		return nil, nil, &ToolError{ToolName: item.call.Name, CallID: item.call.ID, Err: terminalToolError(feedbacks[item.declared.Name], item.err)}
	}
	if canceledErr != nil {
		// The run ends here, so nothing past the stop reaches the model as
		// a result — and nothing stays unanswered: every call without a
		// recorded result (the cancelling call, same-group siblings after
		// it, calls of groups that never ran, deferred calls) is closed
		// with the same synthesized no-result message history repair
		// uses, keeping the transcript resumable without repair. A pause
		// is discarded: the run ends canceled, not pending.
		pending = nil
		for _, item := range results {
			if !hasResultMessage(messages, item.call.ID) {
				messages = append(messages, model.Message{Role: model.RoleTool, ToolCallID: item.call.ID,
					ToolName: item.call.Name, Content: interruptedToolResult})
			}
		}
		return messages, nil, canceledErr
	}
	return messages, pending, nil
}

// toolCallFingerprint identifies one call by name and canonical
// arguments. encoding/json sorts map keys, so equivalent objects with
// different key order compare equal; malformed arguments fall back to the
// raw bytes rather than hiding a repeat.
func toolCallFingerprint(call model.ToolCall) string {
	var value any
	if err := json.Unmarshal(call.Args, &value); err != nil {
		return call.Name + "\x00raw:" + string(call.Args)
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return call.Name + "\x00raw:" + string(call.Args)
	}
	return call.Name + "\x00" + string(canonical)
}

// groupCanceled reports whether any executed call in the group returned
// the cancellation sentinel.
func groupCanceled[Deps any](group []toolCallResult[Deps]) bool {
	var stopped *tool.Canceled
	for _, item := range group {
		if item.err != nil && errors.As(item.err, &stopped) {
			return true
		}
	}
	return false
}

// hasResultMessage reports whether the recorded messages already answer
// the call.
func hasResultMessage(messages []model.Message, callID string) bool {
	for _, message := range messages {
		if message.ToolCallID == callID {
			return true
		}
	}
	return false
}

// runToolGroup executes one sequential or barrier-separated group,
// emitting tool events around each execution. Sequential groups emit
// start and end per call; parallel groups emit every start in emission
// order before any call runs and every end in the same order after the
// group completes, so event order stays deterministic. A call that
// returns a deferred sentinel reports EventDeferred instead of a tool
// end and does not count as an execution.
func runToolGroup[Deps any](ctx context.Context, group []toolCallResult[Deps], deps Deps, config ToolConfig, timeout time.Duration, parallel bool, counts *runCounts, turn int, emit Observer) {
	if !parallel {
		for i := range group {
			if err := ctx.Err(); err != nil {
				group[i].err = err
				return
			}
			emitEvent(emit, Event{Kind: EventToolStart, Turn: turn, CallID: group[i].call.ID, ToolName: group[i].call.Name, Args: group[i].call.Args})
			resolveCall(ctx, &group[i], deps, config, timeout)
			if deferredEvent(emit, group[i], turn) {
				continue
			}
			if !group[i].guarded {
				counts.toolExecutions++
			}
			event := Event{Kind: EventToolEnd, Turn: turn, CallID: group[i].call.ID, ToolName: group[i].call.Name, Result: group[i].result.Text, Parts: group[i].result.Parts}
			if group[i].err != nil {
				event.Err = group[i].err
			}
			emitEvent(emit, event)
		}
		return
	}
	for i := range group {
		emitEvent(emit, Event{Kind: EventToolStart, Turn: turn, CallID: group[i].call.ID, ToolName: group[i].call.Name, Args: group[i].call.Args})
	}
	var wg sync.WaitGroup
	for i := range group {
		wg.Add(1)
		go func(item *toolCallResult[Deps]) {
			defer wg.Done()
			resolveCall(ctx, item, deps, config, timeout)
		}(&group[i])
	}
	wg.Wait()
	for i := range group {
		if deferredEvent(emit, group[i], turn) {
			continue
		}
		if !group[i].guarded {
			counts.toolExecutions++
		}
		event := Event{Kind: EventToolEnd, Turn: turn, CallID: group[i].call.ID, ToolName: group[i].call.Name, Result: group[i].result.Text, Parts: group[i].result.Parts}
		if group[i].err != nil {
			event.Err = group[i].err
		}
		emitEvent(emit, event)
	}
}

// deferredEvent reports and emits EventDeferred for a result whose error
// carries a deferred sentinel: true when the call deferred, false when it
// produced an ordinary outcome. It never rewrites item.err — the batch
// processor needs the sentinel to record the pending call.
func deferredEvent[Deps any](emit Observer, item toolCallResult[Deps], turn int) bool {
	var deferred *tool.Deferred
	if item.err == nil || !errors.As(item.err, &deferred) {
		return false
	}
	emitEvent(emit, Event{Kind: EventDeferred, Turn: turn, CallID: item.call.ID, ToolName: item.call.Name, Args: item.call.Args})
	return true
}

func findTool[Deps any](tools []tool.Tool[Deps], name string) (tool.Tool[Deps], bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return tool.Tool[Deps]{}, false
}

func findSpec(specs []model.ToolSpec, name string) *model.ToolSpec {
	for i := range specs {
		if specs[i].Name == name {
			return &specs[i]
		}
	}
	return nil
}

func findCallByName(calls []model.ToolCall, name string) (model.ToolCall, bool) {
	for _, call := range calls {
		if call.Name == name {
			return call, true
		}
	}
	return model.ToolCall{}, false
}

// executeTool applies the narrowest configured deadline to one call. The
// tool owns any work it starts and must honor ctx cancellation; this wrapper
// does not leave a goroutine behind to race a non-cooperative tool.
func executeTool[Deps any](ctx context.Context, declared tool.Tool[Deps], deps Deps, args json.RawMessage, defaultTimeout time.Duration) (tool.Result, error) {
	timeout := defaultTimeout
	if declared.Timeout != 0 {
		timeout = declared.Timeout
	}
	if timeout <= 0 {
		return declared.Exec(ctx, deps, args)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := declared.Exec(callCtx, deps, args)
	if ctx.Err() != nil {
		return tool.Result{}, ctx.Err()
	}
	if callCtx.Err() != nil {
		return tool.Result{}, callCtx.Err()
	}
	return result, err
}

// ExecuteApprovedCall re-runs one approved deferred call through the same
// guards and output policy as a first execution: the tool-call guards run
// with any Ask ignored (the decision was made), so argument rewrites and
// Block verdicts still apply; the tool executes under tool.WithApprovedCall;
// and result guards, the output limit, spill, and summary run over a
// successful result. A guard Block becomes the refusal text as the call's
// result. Failures return as errors for the caller to surface as tool errors.
func ExecuteApprovedCall[Deps any](ctx context.Context, declared tool.Tool[Deps], deps Deps, call model.ToolCall, config ToolConfig) (tool.Result, error) {
	item := toolCallResult[Deps]{call: call, declared: declared}
	resolveCall(tool.WithApprovedCall(ctx), &item, deps, config, config.DefaultTimeout)
	return item.result, item.err
}

// finishOnOutput ends the run on the model's call to the output tool.
// The call's arguments become the final response content — the decoder's
// validation boundary — while every other call in the same response is
// closed with an interrupted result: co-emitted calls are not executed,
// and the call/result pairing providers require stays intact. The output
// call itself is left for the caller to close, because only it knows
// whether the decoder accepts the arguments (a recorded result) or
// rejects them for correction (a rejection bound to the call).
func finishOnOutput(messages []model.Message, usage model.Usage, response model.Response, call model.ToolCall) Outcome {
	for _, other := range response.Message.ToolCalls {
		if other.ID == call.ID {
			continue
		}
		messages = append(messages, model.Message{
			Role:       model.RoleTool,
			ToolCallID: other.ID,
			ToolName:   other.Name,
			Content:    interruptedToolResult,
		})
	}
	final := response
	final.Message.Content = string(call.Args)
	return Outcome{Response: final, Messages: messages, Usage: usage}
}

// interruptedToolResult is the neutral result synthesized for a tool call
// that produced no outcome. It states the absence of a result — not a
// tool failure — so the model neither assumes an outcome nor treats the
// call as a provider error.
const interruptedToolResult = "Tool call was interrupted before execution; no result was produced. Call the tool again if you need its result."

// RepairHistory restores the call/result pairing providers require: every
// tool call is answered by a tool result, and every tool result references a
// call in the history. A run that ended before a requested tool executed — a
// crash, a cancelled stream, or hand-built history — leaves calls without
// results; each receives a synthesized result, placed directly after the
// assistant message that requested it, in call order. Results whose call is
// absent, including results that precede their call, are dropped: no
// provider accepts them.
//
// Repair only adds or removes pairing evidence; it never rewrites messages.
// It is deterministic and idempotent: synthesized results carry no
// wall-clock data, so repairing an already-repaired history returns it
// unchanged, and repeated resumes stay prompt-cache friendly. Pairing is by
// call ID; calls without an ID cannot be paired and are left as-is.
func RepairHistory(history []model.Message) []model.Message {
	repaired, _ := RepairHistoryWithReport(history)
	return repaired
}

// HistoryRepair reports what one normalization pass changed, so an
// application boundary can act on a damaged history instead of discovering
// it from a provider rejection.
type HistoryRepair struct {
	// Synthesized lists, in call order, the IDs of tool calls that
	// received the synthesized interrupted result.
	Synthesized []string
	// Dropped lists the tool-call IDs of orphaned results removed.
	Dropped []string
	// Truncated lists, in call order, the IDs of tool calls whose
	// arguments are not a valid JSON object. The arguments stay verbatim
	// in the history — this is detection, not a change, so the call stays
	// listed on every pass; adapters make it sendable on the wire.
	Truncated []string
}

// RepairHistoryWithReport is RepairHistory with a report: the history it
// returns is identical to RepairHistory's. Synthesized and Dropped name
// what this pass changed; Truncated names the damage the pass leaves in
// place by design — arguments stay verbatim, so a truncated call remains
// in the report on every pass, and adapters make it sendable on the wire.
func RepairHistoryWithReport(history []model.Message) ([]model.Message, HistoryRepair) {
	var report HistoryRepair
	for _, message := range history {
		if message.Role != model.RoleAssistant {
			continue
		}
		for _, call := range message.ToolCalls {
			if call.ID != "" && !argsAreObject(call.Args) {
				report.Truncated = append(report.Truncated, call.ID)
			}
		}
	}

	pending := make(map[string]struct{}, len(history))
	repaired := make([]model.Message, 0, len(history))
	dropped := false
	for _, message := range history {
		switch message.Role {
		case model.RoleAssistant:
			repaired = append(repaired, message)
			for _, call := range message.ToolCalls {
				if call.ID != "" {
					pending[call.ID] = struct{}{}
				}
			}
		case model.RoleTool:
			if _, requested := pending[message.ToolCallID]; requested {
				delete(pending, message.ToolCallID)
				repaired = append(repaired, message)
			} else {
				dropped = true
				report.Dropped = append(report.Dropped, message.ToolCallID)
			}
		default:
			repaired = append(repaired, message)
		}
	}
	if len(pending) == 0 && !dropped {
		return history, report
	}
	if len(pending) == 0 {
		return repaired, report
	}
	withResults := make([]model.Message, 0, len(repaired)+len(pending))
	for _, message := range repaired {
		withResults = append(withResults, message)
		for _, call := range message.ToolCalls {
			if _, unanswered := pending[call.ID]; unanswered {
				report.Synthesized = append(report.Synthesized, call.ID)
				withResults = append(withResults, model.Message{
					Role:       model.RoleTool,
					ToolCallID: call.ID,
					ToolName:   call.Name,
					Content:    interruptedToolResult,
				})
			}
		}
	}
	return withResults, report
}

// argsAreObject reports whether args is a valid JSON object, the shape
// every provider requires for tool-call arguments.
func argsAreObject(args json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(args))
	return strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed))
}

// generate calls the model once per turn, retrying retryable failures up to
// retry.MaxAttempts with context-aware waits between attempts, and reports
// the provider calls consumed, attempts included. A context error always
// wins over the model error: cancellation is returned raw, never retried
// or wrapped.
func generate(ctx context.Context, m model.Model, request model.Request, retry RetryConfig, turn int, emit Observer) (model.Response, int, error) {
	for attempt := 1; ; attempt++ {
		emitEvent(emit, Event{Kind: EventModelStart, Turn: turn, Attempt: attempt})
		response, err := m.Generate(ctx, request)
		event := Event{Kind: EventModelEnd, Turn: turn, Attempt: attempt, Usage: response.Usage}
		if err != nil {
			event.Err = err
		}
		emitEvent(emit, event)
		if err == nil {
			return response, attempt, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return model.Response{}, attempt, ctxErr
		}
		if attempt >= retry.MaxAttempts || !model.IsRetryable(err) {
			return model.Response{}, attempt, terminalModelError(attempt, err)
		}
		delay := time.Duration(0)
		if retry.Backoff != nil {
			delay = retry.Backoff(attempt)
		}
		if err := waitFor(ctx, delay); err != nil {
			return model.Response{}, attempt, err
		}
	}
}

// terminalModelError reports the final model failure. The attempt count is
// attached only when a retry actually happened, so runs without retries
// return the model error unchanged.
func terminalModelError(attempts int, err error) error {
	if attempts > 1 {
		return fmt.Errorf("runner: model failed after %d attempts: %w", attempts, err)
	}
	return err
}

// terminalToolError reports the final tool failure. The attempt count is
// attached only when a correction feedback actually happened, so runs
// without feedback return the tool error unchanged.
func terminalToolError(feedbacks int, err error) error {
	if feedbacks > 0 {
		return fmt.Errorf("tool failed after %d attempts: %w", feedbacks+1, err)
	}
	return err
}

// waitFor pauses for delay and returns nil, or returns the context error
// when ctx is done first. A non-positive delay skips the timer entirely
// but still honors cancellation.
func waitFor(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
