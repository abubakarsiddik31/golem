// Package golem provides typed building blocks for AI agents in Go.
package golem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/abubakarsiddik31/golem/guard"
	"github.com/abubakarsiddik31/golem/internal/runner"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/session"
	"github.com/abubakarsiddik31/golem/tokens"
	"github.com/abubakarsiddik31/golem/tool"
)

// DefaultMaxIterations bounds model turns per run when no explicit limit is configured.
const DefaultMaxIterations = 10

// Retry pacing used when attempts are enabled without an explicit backoff
// 500 ms doubling per failed attempt, capped at 30 s.
const (
	retryBaseBackoff = 500 * time.Millisecond
	retryMaxBackoff  = 30 * time.Second
)

// OutputDecoder validates and converts a provider response to the agent's
// declared result type. It is the boundary at which model-produced data becomes
// application data. Returning *model.ModelRetry rejects a response the model
// can correct; with an output retry budget configured, the run feeds the
// rejection back to the model.
type OutputDecoder[Output any] interface {
	Decode(ctx context.Context, response model.Response) (Output, error)
}

// DecodeFunc adapts a function to an OutputDecoder.
type DecodeFunc[Output any] func(context.Context, model.Response) (Output, error)

// Decode converts response using f.
func (f DecodeFunc[Output]) Decode(ctx context.Context, response model.Response) (Output, error) {
	return f(ctx, response)
}

// Agent combines a model, instructions, tools, and a typed output boundary.
// Deps is the dependency value tools receive on every run.
type Agent[Deps any, Output any] struct {
	model              model.Model
	decoder            OutputDecoder[Output]
	instructions       string
	instructionsFunc   func(ctx context.Context, runCtx RunContext[Deps]) string
	promptContext      PromptContextFunc[Deps]
	prepareTools       PrepareToolsFunc[Deps]
	historyProcessor   HistoryProcessor
	tools              []tool.Tool[Deps]
	deferredTools      []tool.Tool[Deps]
	toolSearchLimit    int
	maxIterations      int
	maxAttempts        int
	retryBackoff       func(attempt int) time.Duration
	outputRetries      int
	outputChecks       []func(context.Context, RunContext[Deps], Output) error
	toolRetries        int
	toolTimeout        time.Duration
	toolOutputLimit    int
	loopThreshold      int
	loopPolicy         *LoopPolicy
	spillStore         tool.SpillStore
	spillThreshold     int
	spillSet           bool
	summaryFn          ToolOutputSummaryFunc
	summaryThreshold   int
	summarySet         bool
	parallelToolCalls  bool
	toolChoice         string
	contentFilterError bool
	outputSchema       json.RawMessage
	outputToolName     string
	outputToolSpec     model.ToolSpec
	usageLimit         UsageLimit
	wrapUp             string
	tokenCounter       tokens.Counter
	price              model.Price
	runEvents          func(RunEvent)
	inputGuards        []guard.InputGuard
	toolGuards         []guard.ToolGuard
	resultGuards       []guard.ResultGuard
	outputGuards       []guard.OutputGuard
}

// Option configures an Agent during construction.
type Option[Deps any, Output any] func(*Agent[Deps, Output])

// WithInstructions configures stable system instructions for every run.
func WithInstructions[Deps any, Output any](instructions string) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.instructions = instructions
	}
}

// InstructionsFunc builds the instructions of one run. ctx is the
// caller's run context, so a builder that consults external state can
// honor cancellation.
type InstructionsFunc[Deps any] func(ctx context.Context, runCtx RunContext[Deps]) string

// PromptContextFunc supplies user-role messages for one run, appended to
// the request after history and before the new prompt. It is the seam
// for per-run context an application derives from dependencies — a
// memory snapshot, retrieved passages, a tenant-specific reminder — that
// should read as user-provided data rather than system instructions.
// Every returned message must have RoleUser, non-empty content or parts,
// and no tool calls, thinking, or tool-result fields; the run stamps its
// identity on the messages it adds. It runs once per run, before the
// first model request; an error fails the run before any model call.
type PromptContextFunc[Deps any] func(ctx context.Context, runCtx RunContext[Deps]) ([]model.Message, error)

// WithInstructionsFunc configures instructions evaluated at the start of
// every run, so guidance can depend on runtime state such as the run's
// dependency value. The result joins static instructions — static text
// first, separated by a blank line — and an empty result contributes
// nothing. History system messages are replaced by the resolved
// instructions of the current run, exactly as for static instructions.
// Register one function; compose closures when several sources apply.
func WithInstructionsFunc[Deps any, Output any](fn InstructionsFunc[Deps]) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.instructionsFunc = fn
	}
}

// PrepareToolsFunc filters or rewrites the tool specs advertised on one
// model request. It sees the specs after deferred-tool discovery has
// revealed tools from history, so it can hide a tool on a later step
// without unregistering it. The returned specs must name tools that were
// already advertised; preparation cannot add a callable tool, and it
// must keep the configured output tool. The dependencies and run context
// let it decide from application state, such as the caller's role.
type PrepareToolsFunc[Deps any] func(ctx context.Context, runCtx RunContext[Deps], specs []model.ToolSpec) ([]model.ToolSpec, error)

// WithPrepareTools installs a function that filters or rewrites the
// tools advertised to the model before every request, including
// correction rounds. Returned specs may drop tools or change their
// description and schema; a spec naming an undeclared tool, a duplicate
// name, a malformed schema, or a missing output tool fails the run before
// the request is sent. A nil function is a no-op. This is the per-step
// counterpart to WithTools: registration stays static, advertisement can
// change.
func WithPrepareTools[Deps any, Output any](fn PrepareToolsFunc[Deps]) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.prepareTools = fn
	}
}

// WithPromptContext installs a function that supplies user-role messages
// for every run, appended after history and before the new prompt. It is
// evaluated once per run, after the history processor and before input
// guards and the request are built; an error fails the run before any
// model call. Messages must be well-formed user turns (see
// PromptContextFunc); the run stamps them with its identity and keeps
// them in the result evidence. A nil function is a no-op.
func WithPromptContext[Deps any, Output any](fn PromptContextFunc[Deps]) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.promptContext = fn
	}
}

// WithTools registers tools the model may request. Tools should be built
// with tool.New; New rejects invalid or duplicate declarations.
func WithTools[Deps any, Output any](tools ...tool.Tool[Deps]) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.tools = append(agent.tools, tools...)
	}
}

// WithDeferredTools registers tools the model may request but is not
// shown until it searches for them. Deferred tools are declared up front
// — name, description, and schema — and dispatched like any other tool;
// only their advertisement is withheld, so a large catalog costs one
// search_tools round trip instead of a schema on every request. The
// agent advertises a runner-owned search_tools tool when at least one
// tool is deferred (ADR 0033). WithToolChoice and WithDeferredTools are
// mutually exclusive.
func WithDeferredTools[Deps any, Output any](tools ...tool.Tool[Deps]) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.deferredTools = append(agent.deferredTools, tools...)
	}
}

// WithToolSearchLimit caps how many tools one search_tools call reveals.
// Zero uses the default of 5; a negative limit fails New. It has no
// effect without WithDeferredTools.
func WithToolSearchLimit[Deps any, Output any](limit int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.toolSearchLimit = limit
	}
}

// WithMaxIterations bounds model turns per run. It must be at least 1;
// otherwise New fails.
func WithMaxIterations[Deps any, Output any](iterations int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.maxIterations = iterations
	}
}

// WithMaxAttempts bounds how many times each model call may be attempted,
// including the first, when the model reports a retryable failure (408,
// 429, 5xx, transport faults). Tool and decode failures are never retried.
// The default is 1 — retries are opt-in — and values below 1
// fail New.
func WithMaxAttempts[Deps any, Output any](attempts int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.maxAttempts = attempts
	}
}

// WithRetryBackoff overrides the wait between retried model calls. backoff
// receives the 1-based number of the attempt that just failed. When
// attempts are enabled without an explicit backoff, runs wait with
// exponential backoff: 500 ms doubling, capped at 30 s.
func WithRetryBackoff[Deps any, Output any](backoff func(attempt int) time.Duration) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.retryBackoff = backoff
	}
}

// WithOutputRetries sets how many correction rounds a decoder may request
// by returning *model.ModelRetry: each round appends the rejection reason
// to the conversation and asks the model again. The default is
// 0 — self-correction is opt-in — and negative values fail New.
func WithOutputRetries[Deps any, Output any](retries int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.outputRetries = retries
	}
}

// WithOutputCheck registers a completion check that runs on every decoded
// output before the run returns it — the place to verify what the model
// claims against the world: run the tests, resolve the cited IDs, query
// the record it says it created. The check receives the run's RunContext,
// so it reaches the same dependencies the tools use.
//
// A check rejects the output by returning an error wrapping
// *model.ModelRetry; the reason goes back to the model as a user message
// and the run asks again, up to WithOutputRetries rounds (0 by default,
// so enable both). Any other error fails the run at the decode stage, and
// a nil result accepts. Checks run in registration order and the first
// rejection wins. A check runs only on outputs the decoder accepted and
// the output guards passed — not on a guard's refusal — and it can run
// again on each correction round, so keep it idempotent. A nil check
// fails New.
func WithOutputCheck[Deps any, Output any](check func(ctx context.Context, runCtx RunContext[Deps], output Output) error) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.outputChecks = append(agent.outputChecks, check)
	}
}

// WithOutputSchema declares the JSON Schema document describing the
// agent's expected final answer. Adapters that support structured output
// map it to their native mechanism; adapters that do not ignore it. The
// schema describes the expected shape to the model — the decoder remains
// the validation boundary. An empty schema disables the behavior; a
// non-empty schema that is not valid JSON fails New. Mutually exclusive
// with WithOutputTool, which expresses the same intent through an output
// tool call.
func WithOutputSchema[Deps any, Output any](schema json.RawMessage) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.outputSchema = schema
	}
}

// WithOutputTool declares tool-mode structured output: schema becomes the
// parameters of a synthesized output tool offered to the model, and the
// run ends on the model's first call to it. The call's arguments reach
// the decoder as the final response content, so DecodeJSON validates them
// like any other response — the decoder remains the validation boundary.
//
// Tool mode reaches every model with tool calling, including those
// without native JSON-schema output support. Calls co-emitted with the
// output call are not executed; they are closed with an interrupted
// result so the conversation keeps the call/result pairing providers
// require. The output call itself is closed in the result evidence after
// decoding: a recorded result on success, a rejection bound to the call
// when the decoder asks for correction. Mutually exclusive with
// WithOutputSchema. name must not collide with a registered tool;
// description may be empty; schema must be a non-empty valid JSON
// document.
func WithOutputTool[Deps any, Output any](name, description string, schema json.RawMessage) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.outputToolName = name
		agent.outputToolSpec = model.ToolSpec{Name: name, Description: description, Schema: schema}
	}
}

// WithToolRetries sets how many tool rejections a run feeds back to the
// model: a tool signals correctable arguments by returning an error
// wrapping *model.ModelRetry, and the run delivers the rejection as the
// call's tool result so the model can try again. The default
// is 0 — self-correction is opt-in — and negative values fail New. The
// budget counts total rejections per run and is additionally bounded by
// the model turn limit.
func WithToolRetries[Deps any, Output any](retries int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.toolRetries = retries
	}
}

// WithToolTimeout sets the default deadline for one tool execution. A tool's
// non-zero Timeout takes precedence. The zero value disables the default;
// negative values fail New. Tools must honor their context so work ends when
// the deadline expires.
func WithToolTimeout[Deps any, Output any](timeout time.Duration) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.toolTimeout = timeout
	}
}

// WithToolOutputLimit caps every tool result's text before it enters the
// conversation, in bytes. The reduction keeps the head and tail of an
// oversized result and appends a marker naming the original size, so the
// model sees a bounded result and the reduced form is what persists on
// later requests. Only text is capped; result parts pass through. A
// tool's MaxOutputBytes overrides the agent default, and zero disables
// the cap. Negative values fail New. This is a truncation policy, not a
// spill-to-storage or summarization feature.
func WithToolOutputLimit[Deps any, Output any](maxBytes int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.toolOutputLimit = maxBytes
	}
}

// WithLoopDetection bounds how many times one tool call — same tool and
// canonically equal arguments — may be requested in a run. When a call
// would exceed the bound, the run fails before that call executes with
// RunError{Stage: StageLoopDetected} wrapping *LoopDetectedError, so
// repeated polling cannot duplicate side effects. The count spans the
// whole run, not a sliding window; different arguments are different
// calls. Zero disables the check. Negative values fail New.
func WithLoopDetection[Deps any, Output any](maxRepeats int) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.loopThreshold = maxRepeats
	}
}

// WithLoopPolicy configures the broader loop checks: repeated identical
// calls, repeated call results, alternating A-B call patterns, and
// repeated final text. Each threshold is the number of repetitions
// allowed before the check fires; zero disables it. Window bounds how
// many recent calls the call-based checks inspect (zero uses 10).
// LoopStop fails the run with *LoopDetectedError; LoopNudge feeds a
// course-correction back to the model and continues, bounded by the
// run's iteration and usage limits. WithLoopPolicy and WithLoopDetection
// are mutually exclusive.
func WithLoopPolicy[Deps any, Output any](policy LoopPolicy) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.loopPolicy = &policy
	}
}

// WithInputGuards registers guards that run over the run's prompt in
// registration order before the first model call: Allow passes it on,
// Replace substitutes text for it (later guards see the replacement),
// and Block ends the run without a model call — a synthesized refusal
// message becomes the response and rides the normal decode path, so a
// typed output decoder only sees a refusal it can decode. Guards run
// on the prompt text of every run, including runs that resume a
// history; the supplied history itself is trusted and unscreened.
// Nil guards fail New.
func WithInputGuards[Deps any, Output any](guards ...guard.InputGuard) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.inputGuards = append(agent.inputGuards, guards...)
	}
}

// outputPolicyConfigs returns the spill and summary configurations the
// agent's tool-output options describe, nil when unset.
func (a *Agent[Deps, Output]) outputPolicyConfigs() (*runner.SpillConfig, *runner.SummaryConfig) {
	var spill *runner.SpillConfig
	if a.spillStore != nil {
		spill = &runner.SpillConfig{Threshold: a.spillThreshold, Put: a.spillStore.Put}
	}
	var summary *runner.SummaryConfig
	if a.summaryFn != nil {
		summary = &runner.SummaryConfig{Threshold: a.summaryThreshold, Summarize: a.summaryFn}
	}
	return spill, summary
}

// approvedToolConfig is the tool configuration an approved resume
// applies: the guards and output policy of a first execution.
func (a *Agent[Deps, Output]) approvedToolConfig() runner.ToolConfig {
	spill, summary := a.outputPolicyConfigs()
	return runner.ToolConfig{
		DefaultTimeout: a.toolTimeout,
		ToolGuards:     a.toolGuards,
		ResultGuards:   a.resultGuards,
		OutputLimit:    a.toolOutputLimit,
		Spill:          spill,
		Summary:        summary,
	}
}

// WithToolGuards registers guards that run over each tool call's
// arguments in registration order before the tool executes: Allow
// passes the call on, Replace substitutes raw JSON arguments (later
// guards and the tool see the replacement), Retry delivers the reason
// as the call's rejection within the WithToolRetries budget, and Block
// skips execution — the model reads a synthetic refusal where it
// expected the tool's output and can route around it. Ask pauses the
// run for approval before the tool executes, like a tool that defers
// itself (see RunWithDeferredResults). An approved call runs the chain
// again with Asks ignored, so a Replace or Block still applies, and a
// Block later in the chain wins over an earlier Ask. A guard-blocked
// call never executes and does not count toward the run's tool-call
// activity, but it emits its start and end events like any call. Nil
// guards fail New.
func WithToolGuards[Deps any, Output any](guards ...guard.ToolGuard) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.toolGuards = append(agent.toolGuards, guards...)
	}
}

// WithResultGuards registers guards that run over each successful tool
// result in registration order before the model sees it: Allow passes
// it on, Replace substitutes text (later guards see the replacement),
// and Block replaces the result with a synthetic refusal the model
// reads. The tool has already run when a result guard fires — blocking
// its result does not undo its side effects. Nil guards fail New.
func WithResultGuards[Deps any, Output any](guards ...guard.ResultGuard) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.resultGuards = append(agent.resultGuards, guards...)
	}
}

// WithOutputGuards registers guards that run over the final assistant
// text in registration order before decoding, on text-mode responses:
// Allow passes it on, Replace substitutes the text that is decoded,
// and Block fails the run with a RunError at the policy stage wrapping
// *guard.Blocked — the caller decides what to do with an output the
// model already produced. Output-tool responses are screened by result
// guards and the decoder instead. Nil guards fail New.
func WithOutputGuards[Deps any, Output any](guards ...guard.OutputGuard) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.outputGuards = append(agent.outputGuards, guards...)
	}
}

// WithParallelToolCalls lets independent calls returned in one model response
// run concurrently. Result messages remain in model emission order. A tool
// marked Sequential is a barrier: earlier calls finish, it runs alone, then
// later calls begin. The default is false for compatibility and predictable
// side effects.
func WithParallelToolCalls[Deps any, Output any]() Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.parallelToolCalls = true
	}
}

// WithToolChoice restricts this agent's advertised tools to name. It is a
// provider-neutral availability boundary: the selected tool is the only
// function sent to the model, so models that do not support a provider-native
// forced-choice flag still cannot request another registered tool. An empty or
// unregistered name fails New.
func WithToolChoice[Deps any, Output any](name string) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.toolChoice = name
	}
}

// WithContentFilterError makes a model response whose provider finish
// reason is FinishContentFilter fail the run with a typed
// *ContentFilterError at the new StageContentFilter stage, even when the
// provider also returned refusal or partial text. Without this option a
// content-filter response is ordinary output: its text is decoded and
// the cause is reported on Result.FinishReason, preserving v1 behavior.
// The filtered message stays inspectable on ContentFilterError.Message
// and on RunError.Partial. This is opt-in because providers and
// applications disagree on whether refusal text should reach the caller.
func WithContentFilterError[Deps any, Output any]() Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.contentFilterError = true
	}
}

// UsageLimit bounds a run's provider-recorded token consumption and its
// model-request and tool-execution activity. The zero value disables the
// limit; each dimension is independent, and zero within a set limit means
// that dimension is unbounded. Providers that do not report usage count
// as zero tokens, so a token limit never trips without provider-reported
// usage; requests and tool executions are counted by the run itself.
type UsageLimit struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
	// PerRequestInputTokens bounds one model request's estimated input,
	// enforced before the request is sent. It requires WithTokenCounter
	// and counts what the wired counter counts — see the tokens package
	// for the per-provider support matrix.
	PerRequestInputTokens int
	// Cost bounds a run's cumulative priced cost in US dollars, computed
	// at the WithPrice rates after each model response. It requires
	// WithPrice; the estimate is only as good as the supplied rates and
	// is not a billing guarantee.
	Cost float64
	// Requests bounds model calls, retried attempts included.
	Requests int
	// ToolCalls bounds tool executions.
	ToolCalls int
}

// runOptions carries per-run input configuration.
type runOptions struct {
	promptParts    []model.Part
	runObserver    func(RunEvent)
	runID          string
	conversationID string
	// session is the store a WithSession option wired, and sessionKey
	// the conversation ID it loads and saves under — pinned, or minted
	// at load time when none was. Both are empty on a sessionless run.
	session    session.Store
	sessionKey string
	// sessionRequired marks a server-held history run: the store is the
	// only conversation source, and caller-supplied history is rejected.
	sessionRequired bool
}

// RunOption customizes a single run. Options are evaluated once, at run
// start; invalid input fails the run before any model call.
type RunOption func(*runOptions)

// WithPromptParts appends non-text parts — images, documents, audio,
// video — after the prompt text of this run's user message. Parts must
// be well-formed (see model.Part.Validate); a malformed part, or parts
// on a history message other than a user message, fails the run up
// front. Which kinds and media types an adapter accepts is its own
// contract: unsupported combinations fail before any request.
func WithPromptParts(parts ...model.Part) RunOption {
	return func(opts *runOptions) {
		opts.promptParts = append(opts.promptParts, parts...)
	}
}

// WithPromptImageURL attaches one image reachable at url; the provider
// fetches it. See the multimodal support each adapter documents — not
// every provider accepts image URLs.
func WithPromptImageURL(url string) RunOption {
	return WithPromptParts(model.ImageURL(url))
}

// WithPromptImageData attaches one inline image with its media type, such
// as "image/png". Data is application-owned: treat it as immutable once
// attached.
func WithPromptImageData(mediaType string, data []byte) RunOption {
	return WithPromptParts(model.ImageData(mediaType, data))
}

// WithRunID supplies this run's identifier; the default mints one with
// golem.NewID. An empty value mints too — pass an identifier only to
// align a run's identity with one your infrastructure already has, such
// as a trace or request ID. The identifier rides the run's events, its
// Result, and every message the run adds to the conversation.
func WithRunID(id string) RunOption {
	return func(opts *runOptions) {
		opts.runID = id
	}
}

// WithConversationID pins the identifier of the conversation this run
// continues; the default resolves it from the supplied history — the
// most recent message carrying one — and mints a fresh identifier when
// none applies, starting a new conversation. An empty value resolves
// like the default. To fork: continue a history under a NEW identity by
// passing golem.NewID(), which the history's identifiers cannot
// override.
func WithConversationID(id string) RunOption {
	return func(opts *runOptions) {
		opts.conversationID = id
	}
}

// WithSession persists this run's conversation through store: the run
// loads the stored history under its conversation ID — see
// WithConversationID, which a sessionful run should pin — continues it
// with the prompt, and saves the full conversation back, so the next
// run with the same identifier sees this one's turns without the
// caller passing history by hand.
//
// The saved conversation is Result.Messages after success and
// RunError.Partial.Messages after a failure, so a cancelled or crashed
// run is resumable from the store; a failure before any activity saves
// nothing, leaving the previous conversation intact. A run given
// history explicitly bypasses loading — the caller's history is the
// conversation — and is saved back like any other. A load failure fails
// the run before any model call; a save failure returns the run's
// result AND the save error, because the model did answer — only the
// persistence failed.
func WithSession(store session.Store) RunOption {
	return func(opts *runOptions) {
		opts.session = store
	}
}

// WithSessionRequired turns the run's history server-held: the session
// store becomes the only conversation source, and caller-supplied
// history is rejected before any model call. The run must carry
// WithSession; a sessionless run fails up front. Combine with
// WithConversationID to pin which stored conversation continues.
//
// The security property this buys is on the deferred-resume path: a
// resolution — an approval, a denial, an externally supplied result —
// can only answer a tool call the stored conversation is waiting on,
// because the stored conversation is the only one validation ever
// sees. On a permissive run, a client that supplies its own history
// also supplies the tool calls an approval re-executes, arguments
// included. Approval itself stays a human-in-the-loop gate, not an
// authorization boundary: enforce who may act inside the tool, against
// the run's dependencies. See docs/guides/sessions.md.
func WithSessionRequired() RunOption {
	return func(opts *runOptions) {
		opts.sessionRequired = true
	}
}

// validatePromptInput checks the parts this run attaches: every part is
// well-formed, parts ride user messages and tool messages only (user
// prompts, and evidence tools produced), and history carries no parts on
// any other role. Thinking gets the mirror-image rule: reasoning blocks
// belong to assistant messages, so history carrying them elsewhere fails
// here. Validation runs before any model call so invalid input never
// reaches a provider.
func validatePromptInput(promptParts []model.Part, history []model.Message) error {
	for i, part := range promptParts {
		if err := part.Validate(); err != nil {
			return fmt.Errorf("golem: prompt part %d: %w", i, err)
		}
	}
	for i, message := range history {
		if message.Role != model.RoleUser && message.Role != model.RoleTool && len(message.Parts) > 0 {
			return fmt.Errorf("golem: history message %d: parts are only supported on user and tool messages", i)
		}
		for j, part := range message.Parts {
			if err := part.Validate(); err != nil {
				return fmt.Errorf("golem: history message %d part %d: %w", i, j, err)
			}
		}
		if message.Role != model.RoleAssistant && len(message.Thinking) > 0 {
			return fmt.Errorf("golem: history message %d: thinking is only supported on assistant messages", i)
		}
		for j, block := range message.Thinking {
			if err := block.Validate(); err != nil {
				return fmt.Errorf("golem: history message %d thinking block %d: %w", i, j, err)
			}
		}
	}
	return nil
}

// WithUsageLimit bounds the tokens a single run may consume and the model
// requests and tool executions it may make, counted across every model
// turn, retried call, and correction round. The check runs after each
// model response against the run's cumulative usage: the response that
// crosses a bound fails the run at the usage stage, even when it would
// have decoded successfully. Negative values fail New.
func WithUsageLimit[Deps any, Output any](limit UsageLimit) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.usageLimit = limit
	}
}

// DefaultWrapUp is the instruction WithWrapUp sends when given none.
const DefaultWrapUp = "You have reached this run's usage limit and can no longer use tools. " +
	"Answer now with the best result you can give from what you have already gathered, " +
	"and say plainly what is incomplete."

// WithWrapUp answers a crossed UsageLimit with one final model turn
// instead of failing the run. When a limit is crossed while the model is
// still working — it requested tools, or tool executions pushed the run
// over — the requested calls are closed unexecuted, instruction is sent
// as a user message (DefaultWrapUp when empty), and the model's reply is
// the run's output with Result.WrappedUp set. The bound is then enforced
// after every model response, not only when the run ends. If the model
// asks for tools again on that turn, the run fails at the usage stage as
// without WrapUp. The wrap-up turn is on top of the limit, so a run can
// exceed it by one response, and a response that finishes the run while
// crossing the bound is accepted rather than failed. It does not apply
// to PerRequestInputTokens, which stops a request before it is sent.
func WithWrapUp[Deps any, Output any](instruction string) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		if instruction == "" {
			instruction = DefaultWrapUp
		}
		agent.wrapUp = instruction
	}
}

// WithTokenCounter wires a tokens.Counter so the run can price a request
// before sending it: UsageLimit.PerRequestInputTokens turns the counter
// into a pre-send bound checked before every model call. A nil counter
// leaves the agent without one; setting the per-request bound without a
// counter fails New.
func WithTokenCounter[Deps any, Output any](counter tokens.Counter) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.tokenCounter = counter
	}
}

// WithPrice wires a model.Price so the run can report and bound cost:
// Result.Cost and PartialResult.Cost carry the run's cumulative usage
// priced at these rates, and UsageLimit.Cost turns the price into a
// post-response bound checked with the other usage limits. Rates are the
// application's or an adapter package's; Golem ships no price table. A
// nil price leaves cost unpriced at zero.
func WithPrice[Deps any, Output any](price model.Price) Option[Deps, Output] {
	return func(agent *Agent[Deps, Output]) {
		agent.price = price
	}
}

// New creates an Agent. A model and decoder are both required: Golem never
// guesses how untrusted model output becomes a typed application value.
func New[Deps any, Output any](
	modelClient model.Model,
	decoder OutputDecoder[Output],
	options ...Option[Deps, Output],
) (*Agent[Deps, Output], error) {
	if modelClient == nil {
		return nil, fmt.Errorf("golem: model is required")
	}
	if decoder == nil {
		return nil, fmt.Errorf("golem: output decoder is required")
	}

	agent := &Agent[Deps, Output]{
		model:         modelClient,
		decoder:       decoder,
		maxIterations: DefaultMaxIterations,
		maxAttempts:   1,
	}
	for _, option := range options {
		if option != nil {
			option(agent)
		}
	}
	if agent.maxIterations < 1 {
		return nil, fmt.Errorf("golem: max iterations must be at least 1, got %d", agent.maxIterations)
	}
	if agent.maxAttempts < 1 {
		return nil, fmt.Errorf("golem: max attempts must be at least 1, got %d", agent.maxAttempts)
	}
	if agent.outputRetries < 0 {
		return nil, fmt.Errorf("golem: output retries must not be negative, got %d", agent.outputRetries)
	}
	if agent.toolRetries < 0 {
		return nil, fmt.Errorf("golem: tool retries must not be negative, got %d", agent.toolRetries)
	}
	for i, check := range agent.outputChecks {
		if check == nil {
			return nil, fmt.Errorf("golem: output check %d is nil", i)
		}
	}
	for i, guard := range agent.inputGuards {
		if guard == nil {
			return nil, fmt.Errorf("golem: input guard %d is nil", i)
		}
	}
	for i, guard := range agent.toolGuards {
		if guard == nil {
			return nil, fmt.Errorf("golem: tool guard %d is nil", i)
		}
	}
	for i, guard := range agent.resultGuards {
		if guard == nil {
			return nil, fmt.Errorf("golem: result guard %d is nil", i)
		}
	}
	for i, guard := range agent.outputGuards {
		if guard == nil {
			return nil, fmt.Errorf("golem: output guard %d is nil", i)
		}
	}
	if agent.toolTimeout < 0 {
		return nil, fmt.Errorf("golem: tool timeout must not be negative, got %s", agent.toolTimeout)
	}
	if agent.toolOutputLimit < 0 {
		return nil, fmt.Errorf("golem: tool output limit must not be negative, got %d", agent.toolOutputLimit)
	}
	if agent.loopThreshold < 0 {
		return nil, fmt.Errorf("golem: loop threshold must not be negative, got %d", agent.loopThreshold)
	}
	if agent.loopThreshold > 0 && agent.loopPolicy != nil {
		return nil, fmt.Errorf("golem: WithLoopDetection and WithLoopPolicy are mutually exclusive")
	}
	if agent.loopPolicy != nil {
		policy := agent.loopPolicy
		if policy.Window < 0 {
			return nil, fmt.Errorf("golem: loop window must not be negative, got %d", policy.Window)
		}
		for name, threshold := range map[string]int{
			"repeated call": policy.RepeatedCall, "repeated result": policy.RepeatedResult,
			"alternating calls": policy.AlternatingCalls, "repeated text": policy.RepeatedText,
		} {
			if threshold < 0 {
				return nil, fmt.Errorf("golem: loop %s threshold must not be negative, got %d", name, threshold)
			}
			if threshold == 1 {
				return nil, fmt.Errorf("golem: loop %s threshold must be at least 2, got 1", name)
			}
		}
		if policy.Action != LoopStop && policy.Action != LoopNudge {
			return nil, fmt.Errorf("golem: unknown loop action %d", policy.Action)
		}
	}
	if agent.spillSet && agent.summarySet {
		return nil, fmt.Errorf("golem: tool output spill and summary modes are mutually exclusive")
	}
	if agent.spillSet && agent.spillStore == nil {
		return nil, fmt.Errorf("golem: tool output spill requires a store")
	}
	if agent.summarySet && agent.summaryFn == nil {
		return nil, fmt.Errorf("golem: tool output summary requires a function")
	}
	if agent.spillStore != nil {
		if agent.spillThreshold < 1 {
			return nil, fmt.Errorf("golem: tool output spill threshold must be at least 1, got %d", agent.spillThreshold)
		}
		readTool, err := agent.spillReadTool()
		if err != nil {
			return nil, err
		}
		agent.tools = append(agent.tools, readTool)
	}
	if agent.summaryFn != nil && agent.summaryThreshold < 1 {
		return nil, fmt.Errorf("golem: tool output summary threshold must be at least 1, got %d", agent.summaryThreshold)
	}
	if len(agent.outputSchema) > 0 && !json.Valid(agent.outputSchema) {
		return nil, fmt.Errorf("golem: output schema is not valid JSON")
	}
	if agent.outputToolName != "" {
		if len(agent.outputSchema) > 0 {
			return nil, fmt.Errorf("golem: output schema and output tool are mutually exclusive; configure one structured-output mode")
		}
		if len(agent.outputToolSpec.Schema) == 0 || !json.Valid(agent.outputToolSpec.Schema) {
			return nil, fmt.Errorf("golem: output tool %q: schema is required and must be valid JSON", agent.outputToolName)
		}
	}
	if agent.usageLimit.InputTokens < 0 || agent.usageLimit.OutputTokens < 0 || agent.usageLimit.TotalTokens < 0 ||
		agent.usageLimit.Requests < 0 || agent.usageLimit.ToolCalls < 0 || agent.usageLimit.PerRequestInputTokens < 0 ||
		agent.usageLimit.Cost < 0 {
		return nil, fmt.Errorf("golem: usage limit must not be negative, got %+v", agent.usageLimit)
	}
	if agent.usageLimit.PerRequestInputTokens > 0 && agent.tokenCounter == nil {
		return nil, fmt.Errorf("golem: usage limit PerRequestInputTokens requires WithTokenCounter; wire a tokens.Counter to enforce a pre-send bound")
	}
	if agent.usageLimit.Cost > 0 && agent.price == nil {
		return nil, fmt.Errorf("golem: usage limit Cost requires WithPrice; wire a model.Price to enforce a cost bound")
	}
	if err := validateTools(declaredTools(agent.tools, agent.deferredTools)); err != nil {
		return nil, err
	}
	if agent.toolSearchLimit < 0 {
		return nil, fmt.Errorf("golem: tool search limit must not be negative, got %d", agent.toolSearchLimit)
	}
	if len(agent.deferredTools) > 0 {
		if agent.toolChoice != "" {
			return nil, fmt.Errorf("golem: WithToolChoice and WithDeferredTools are mutually exclusive; a pinned tool leaves nothing to search")
		}
		if _, ok := findDeclaredTool(agent.tools, runner.SearchToolName); ok {
			return nil, fmt.Errorf("golem: tool name %q is reserved for tool search", runner.SearchToolName)
		}
		if _, ok := findDeclaredTool(agent.deferredTools, runner.SearchToolName); ok {
			return nil, fmt.Errorf("golem: tool name %q is reserved for tool search", runner.SearchToolName)
		}
		if agent.outputToolName == runner.SearchToolName {
			return nil, fmt.Errorf("golem: tool name %q is reserved for tool search", runner.SearchToolName)
		}
	}
	if agent.toolChoice != "" {
		if _, ok := findDeclaredTool(agent.tools, agent.toolChoice); !ok {
			return nil, fmt.Errorf("golem: chosen tool %q is not registered", agent.toolChoice)
		}
	}
	if agent.outputToolName != "" {
		for _, t := range agent.tools {
			if t.Name == agent.outputToolName {
				return nil, fmt.Errorf("golem: output tool %q collides with a registered tool", agent.outputToolName)
			}
		}
	}
	return agent, nil
}

// declaredTools returns every tool the agent can dispatch — eager and
// deferred — as one slice for validation. It never aliases the agent's
// own slices, so appending cannot corrupt them.
func declaredTools[Deps any](eager, deferred []tool.Tool[Deps]) []tool.Tool[Deps] {
	all := make([]tool.Tool[Deps], 0, len(eager)+len(deferred))
	all = append(all, eager...)
	return append(all, deferred...)
}

func validateTools[Deps any](tools []tool.Tool[Deps]) error {
	seen := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		if t.Name == "" {
			return fmt.Errorf("golem: tool name is required")
		}
		if t.Exec == nil {
			return fmt.Errorf("golem: tool %q: exec function is required", t.Name)
		}
		if t.MaxRetries != nil && *t.MaxRetries < 0 {
			return fmt.Errorf("golem: tool %q: max retries must not be negative, got %d", t.Name, *t.MaxRetries)
		}
		if t.Timeout < 0 {
			return fmt.Errorf("golem: tool %q: timeout must not be negative, got %s", t.Name, t.Timeout)
		}
		if _, duplicate := seen[t.Name]; duplicate {
			return fmt.Errorf("golem: tool %q: duplicate name", t.Name)
		}
		seen[t.Name] = struct{}{}
	}
	return nil
}

// RunContext carries explicit application dependencies for a run. Its Deps
// value flows to every tool executed during the run.
type RunContext[Deps any] struct {
	Deps Deps
}

// Result preserves the typed output and the normalized model evidence that
// produced it, including every tool-call exchange in execution order. This
// makes testing and observability possible without a tracing backend.
//
// A run that pauses on deferred tool calls reports Pending and skips
// decoding: Output is the zero value and Messages ends with the executed
// calls' results only. Check Pending before relying on Output.
type Result[Output any] struct {
	Output   Output
	Messages []model.Message
	Usage    model.Usage
	// FinishReason is the provider's terminal cause of the final model
	// turn: FinishStop for an answered run, FinishToolCall when the run
	// ended on tool calls (a paused run, or an output-tool run, both of
	// which the provider saw as tool requests), FinishLength when the
	// provider truncated the turn. Empty when the model reported no
	// cause.
	FinishReason model.FinishReason
	// Requests counts the model calls the run made, retried and failed
	// attempts included — the same count UsageLimit.Requests bounds and
	// RunError.Partial preserves on failure, so a cost ledger never has
	// to infer activity from messages. It counts this run only: a
	// delegated sub-agent's activity stays in the sub-agent's own result.
	Requests int
	// ToolCalls counts the tool executions the run attempted — rejected
	// calls included, because the tool ran; unknown-tool requests,
	// deferred calls, and interrupted output-tool co-emissions do not
	// count. An approved deferred call's re-run on resume does.
	ToolCalls int
	// Cost is the run's cumulative usage priced at the WithPrice rates in
	// US dollars — a best-effort estimate, not a billing figure. Zero
	// when no price is wired or the priced usage costs nothing.
	Cost float64
	// Pending is non-nil when the run paused awaiting deferred tool
	// calls; see DeferredRequests for the resolution contract.
	Pending *DeferredRequests
	// WrappedUp is true when a UsageLimit was crossed and the output is
	// the model's WithWrapUp answer rather than a normally finished run.
	WrappedUp bool
	// RunID identifies this run: minted fresh per run — never inherited
	// from history — unless WithRunID supplies one. It rides every event
	// the run emits and every message the run added to Messages, so a
	// shared agent's interleaved events stay attributable.
	RunID string
	// ConversationID identifies the conversation the run continued:
	// inherited from the most recent identified message of the supplied
	// history, pinned or forked with WithConversationID, and minted when
	// none applies. Chained RunWithHistory calls share it; messages
	// carrying it on Result.Messages re-identify the conversation after
	// storage round-trips, no session object required.
	ConversationID string
}

// Run executes the agent: it asks the configured model to answer prompt,
// executing requested tools along the way, and decodes the final response.
// Model calls are attempted up to the configured attempt limit; exhausted
// retries fail with the model stage, preserving the provider cause. Output
// the decoder rejects with *model.ModelRetry is fed back for correction up
// to the configured output retry budget, and tool calls a tool rejects
// with *model.ModelRetry are fed back up to the tool retry budget.
//
// Errors are wrapped in RunError with the failing stage. A run that had
// begun producing evidence — completed model turns, reported usage,
// executed tools — carries it as RunError.Partial; a failure before any
// activity leaves Partial nil. Cancellation and deadline errors are
// wrapped like every other failure and remain matchable with errors.Is
// through RunError.Unwrap. A tool that returns &tool.Canceled ends the
// run deliberately at the cancellation stage instead: not a failure, the
// sentinel stays reachable with errors.As, and Partial keeps the tool
// results recorded before the stop in a resume-ready transcript.
func (a *Agent[Deps, Output]) Run(ctx context.Context, runCtx RunContext[Deps], prompt string, opts ...RunOption) (Result[Output], error) {
	return a.execute(ctx, runCtx, nil, prompt, nil, opts...)
}

// RunWithHistory continues a conversation. history — typically the
// Result.Messages of a previous run — is sent before a fresh user prompt,
// and the result carries the full reconstructed conversation so runs
// chain. The agent's current instructions govern the request: any system
// messages in history are replaced by them, so guidance is re-evaluated
// per run and never duplicated.
//
// History is repaired before the request is built so it keeps the
// call/result pairing providers require: a tool call that never received a
// result — from a crashed or cancelled run, or hand-built history — gets a
// synthesized result stating no outcome was produced, and a result whose
// call is absent is dropped.
func (a *Agent[Deps, Output]) RunWithHistory(ctx context.Context, runCtx RunContext[Deps], history []model.Message, prompt string, opts ...RunOption) (Result[Output], error) {
	return a.execute(ctx, runCtx, history, prompt, nil, opts...)
}

// RunStream executes the agent like Run while streaming progress: every
// model fragment — text, tool-call arguments, and re-streamed correction
// rounds — is forwarded to onDelta in arrival order, across tool turns.
// The returned Result is identical in shape to Run's; deltas
// are advisory progress on top of the canonical run.
//
// The model must implement model.StreamingModel; otherwise RunStream
// fails up front with a plain error, before any stage runs — there is no
// silent fallback to non-streaming generation. Streamed model turns are
// single-attempt: retryable failures fail the run at the model stage
// instead of being retried, because a retried stream would replay
// fragments the caller already saw. An error returned from onDelta stops
// the run and surfaces at the model stage with the original error
// reachable via errors.Is. A nil onDelta is allowed and discards
// fragments. Failures carry RunError.Partial evidence like Run's.
func (a *Agent[Deps, Output]) RunStream(ctx context.Context, runCtx RunContext[Deps], prompt string, onDelta func(model.Delta) error, opts ...RunOption) (Result[Output], error) {
	if _, ok := a.model.(model.StreamingModel); !ok {
		return Result[Output]{}, fmt.Errorf("golem: model %T does not support streaming", a.model)
	}
	return a.execute(ctx, runCtx, nil, prompt, onDelta, opts...)
}

// RunStreamWithHistory continues a conversation like RunWithHistory while
// streaming progress; see RunStream for the streaming contract.
func (a *Agent[Deps, Output]) RunStreamWithHistory(ctx context.Context, runCtx RunContext[Deps], history []model.Message, prompt string, onDelta func(model.Delta) error, opts ...RunOption) (Result[Output], error) {
	if _, ok := a.model.(model.StreamingModel); !ok {
		return Result[Output]{}, fmt.Errorf("golem: model %T does not support streaming", a.model)
	}
	return a.execute(ctx, runCtx, history, prompt, onDelta, opts...)
}

func (a *Agent[Deps, Output]) execute(ctx context.Context, runCtx RunContext[Deps], history []model.Message, prompt string, onDelta func(model.Delta) error, opts ...RunOption) (Result[Output], error) {
	runOpts, history, err := a.prepareRun(ctx, history, opts...)
	if err != nil {
		return Result[Output]{}, err
	}
	identity := resolveIdentity(history, runOpts)
	contextMessages, err := a.resolvePromptContext(ctx, runCtx, identity)
	if err != nil {
		return Result[Output]{}, err
	}
	prompt, blocked := guard.ApplyInput(ctx, a.inputGuards, prompt)
	if blocked != nil {
		result, err := a.refusalRun(ctx, a.resolveInstructions(ctx, runCtx), history, contextMessages, prompt, runOpts.promptParts, identity, blocked)
		return a.finishRun(ctx, runOpts, identity, 0, result, err)
	}
	messages := a.requestMessages(a.resolveInstructions(ctx, runCtx), history, contextMessages, prompt, runOpts.promptParts, identity)
	result, err := a.runLoop(ctx, runCtx, messages, onDelta, identity, a.observerFor(runOpts))
	return a.finishRun(ctx, runOpts, identity, len(messages), result, err)
}

// refusalRun ends a blocked-input run without a model call: the
// original prompt stays in the conversation as evidence, a synthesized
// refusal response rides the normal decode path, and the decoded
// refusal is the run's output. A decoder that cannot accept plain
// refusal text fails the run at the decode stage — documented in
// ADR 0042.
func (a *Agent[Deps, Output]) refusalRun(ctx context.Context, instructions string, history, contextMessages []model.Message, prompt string, promptParts []model.Part, identity runner.RunIdentity, blocked *guard.Blocked) (Result[Output], error) {
	messages := a.requestMessages(instructions, history, contextMessages, prompt, promptParts, identity)
	refusal := model.Message{Role: model.RoleAssistant, Content: "Your request was blocked: " + blocked.Reason + "."}
	identity.Stamp(&refusal)
	messages = append(messages, refusal)
	output, err := a.decoder.Decode(ctx, model.Response{Message: refusal})
	if err != nil {
		return Result[Output]{}, &RunError{Stage: StageDecode, Err: err,
			Partial: &PartialResult{Messages: messages, RunID: identity.RunID, ConversationID: identity.ConversationID}}
	}
	return Result[Output]{Output: output, Messages: messages,
		RunID: identity.RunID, ConversationID: identity.ConversationID}, nil
}

// finishRun persists the run's conversation when a session store is
// wired: the canonical conversation after success, the partial evidence
// after a failure — a cancelled or crashed run stays resumable from the
// store — and nothing when a failure produced no evidence, which leaves
// the stored conversation intact. The save runs even when the run
// context is already done, because evidence survives cancellation by
// design; it cannot fail the run, but it is reported: a save failure
// returns the run's result and the save error together.
//
// inputLen excludes the initial request from the evidence of a failed run.
// Refusals and deferred resolutions already carry new evidence, so their
// callers pass zero.
func (a *Agent[Deps, Output]) finishRun(ctx context.Context, opts runOptions, identity runner.RunIdentity, inputLen int, result Result[Output], err error) (Result[Output], error) {
	if opts.session == nil {
		return result, err
	}
	var toSave []model.Message
	if err == nil {
		toSave = result.Messages
	} else {
		var runErr *RunError
		if errors.As(err, &runErr) && runErr.Partial != nil {
			// Partial can retain a previous assistant turn for the caller.
			// Only persist a transcript if this run made progress.
			p := runErr.Partial
			if len(p.Messages) > inputLen || p.ToolCalls > 0 || p.Usage != (model.Usage{}) {
				toSave = p.Messages
			}
		}
	}
	if len(toSave) == 0 {
		return result, err
	}
	if saveErr := opts.session.Save(context.WithoutCancel(ctx), identity.ConversationID, toSave); saveErr != nil {
		if err != nil {
			// The run already failed; report both causes.
			return Result[Output]{}, errors.Join(err,
				fmt.Errorf("golem: save session %q: %w", identity.ConversationID, saveErr))
		}
		return result, fmt.Errorf("golem: save session %q: %w", identity.ConversationID, saveErr)
	}
	return result, err
}

// resolveIdentity resolves the run's identity: the run ID minted fresh
// unless supplied, and the conversation ID pinned by option, else
// inherited from the most recent identified message of the prepared
// history — what the caller actually sent, a processor's output
// included — else the session's load key when a session opened a fresh
// conversation, else minted to start a new conversation.
func resolveIdentity(history []model.Message, opts runOptions) runner.RunIdentity {
	identity := runner.RunIdentity{RunID: opts.runID, ConversationID: opts.conversationID}
	if identity.RunID == "" {
		identity.RunID = NewID()
	}
	if identity.ConversationID == "" {
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].ConversationID != "" {
				identity.ConversationID = history[i].ConversationID
				break
			}
		}
	}
	if identity.ConversationID == "" {
		identity.ConversationID = opts.sessionKey
	}
	if identity.ConversationID == "" {
		identity.ConversationID = NewID()
	}
	return identity
}

// observerFor composes the run's event observers: the agent's
// construction-scoped observer first, then the run option's, so a
// shared agent keeps its global observation while a single run routes
// its own. Either may be nil.
func (a *Agent[Deps, Output]) observerFor(opts runOptions) func(RunEvent) {
	switch {
	case a.runEvents == nil:
		return opts.runObserver
	case opts.runObserver == nil:
		return a.runEvents
	default:
		agentObserver, runObserver := a.runEvents, opts.runObserver
		return func(event RunEvent) {
			agentObserver(event)
			runObserver(event)
		}
	}
}

// runLoop drives the shared tail of every run variant: the runner loop
// over the prepared request conversation, the usage bound, and the
// decode-or-correct boundary. It also returns a paused run: an outcome
// carrying pending deferred calls skips decoding — a pause has no final
// answer to validate — and surfaces them on Result.Pending. emit is the
// run's composed event observer; see observerFor. identity is the run's
// resolved identity (see resolveIdentity): it stamps the correction
// messages this loop builds, the events it emits, and the run's Result.
func (a *Agent[Deps, Output]) runLoop(ctx context.Context, runCtx RunContext[Deps], messages []model.Message, onDelta func(model.Delta) error, identity runner.RunIdentity, emit func(RunEvent)) (Result[Output], error) {
	var specs []model.ToolSpec
	for _, t := range a.tools {
		if a.toolChoice != "" && t.Name != a.toolChoice && t.Name != SpillReadToolName {
			continue
		}
		specs = append(specs, model.ToolSpec{
			Name:        t.Name,
			Description: t.Description,
			Schema:      t.Schema,
		})
	}
	if a.outputToolName != "" {
		specs = append(specs, a.outputToolSpec)
	}
	// Deferred tools stay declared and dispatchable but out of the
	// advertised set until the model searches for them.
	declared := declaredTools(a.tools, a.deferredTools)
	var search *runner.SearchConfig
	if len(a.deferredTools) > 0 {
		names := make([]string, len(a.deferredTools))
		for i, t := range a.deferredTools {
			names[i] = t.Name
		}
		search = &runner.SearchConfig{Deferred: names, Limit: a.toolSearchLimit}
	}
	var prepare func(ctx context.Context, specs []model.ToolSpec) ([]model.ToolSpec, error)
	if a.prepareTools != nil {
		prepare = func(ctx context.Context, specs []model.ToolSpec) ([]model.ToolSpec, error) {
			return a.prepareTools(ctx, runCtx, specs)
		}
	}
	var loop *runner.LoopConfig
	switch {
	case a.loopPolicy != nil:
		loop = &runner.LoopConfig{
			Window: a.loopPolicy.Window, RepeatedCall: a.loopPolicy.RepeatedCall,
			RepeatedResult: a.loopPolicy.RepeatedResult, Alternating: a.loopPolicy.AlternatingCalls,
			RepeatedText: a.loopPolicy.RepeatedText, Action: runner.LoopAction(a.loopPolicy.Action),
		}
	case a.loopThreshold > 0:
		loop = &runner.LoopConfig{RepeatedCall: a.loopThreshold, Action: runner.LoopStop}
	}
	spill, summary := a.outputPolicyConfigs()
	toolConfig := runner.ToolConfig{
		DefaultRetries:      a.toolRetries,
		DefaultTimeout:      a.toolTimeout,
		Parallel:            a.parallelToolCalls,
		Search:              search,
		ToolGuards:          a.toolGuards,
		ResultGuards:        a.resultGuards,
		OutputLimit:         a.toolOutputLimit,
		LoopThreshold:       a.loopThreshold,
		Loop:                loop,
		Spill:               spill,
		Summary:             summary,
		Prepare:             prepare,
		RejectContentFilter: a.contentFilterError,
	}
	retry := runner.RetryConfig{MaxAttempts: a.maxAttempts, Backoff: a.retryBackoff}
	if retry.Backoff == nil && a.maxAttempts > 1 {
		retry.Backoff = exponentialBackoff
	}
	preSend := a.preSendCheck()

	var usage model.Usage
	var modelCalls, toolExecutions int
	runCost := func() float64 {
		if a.price == nil {
			return 0
		}
		return a.price.Cost(usage)
	}

	for attempt := 0; ; attempt++ {
		// The bound is enforced inside the loop, against the run's
		// cumulative totals, after every model response, so a runaway
		// tool loop stops at the crossing turn. The post-run check below
		// still covers a final response that crosses it.
		baseUsage, baseCalls, baseTools := usage, modelCalls, toolExecutions
		toolConfig.WrapUp = a.wrapUp
		toolConfig.Budget = func(u model.Usage, calls, tools int) error {
			total := baseUsage
			addUsage(&total, u)
			var cost float64
			if a.price != nil {
				cost = a.price.Cost(total)
			}
			return a.usageLimit.check(total, baseCalls+calls, baseTools+tools, cost)
		}
		request := model.Request{Messages: messages, ToolSpecs: specs, OutputSchema: a.outputSchema}
		var outcome runner.Outcome
		var err error
		if onDelta != nil {
			outcome, err = runner.ExecuteStreamWithToolConfig(ctx, a.model, declared, runCtx.Deps,
				request, a.maxIterations, toolConfig, a.outputToolName, emit, onDelta, preSend, identity)
		} else {
			outcome, err = runner.ExecuteWithToolConfig(ctx, a.model, declared, runCtx.Deps,
				request, a.maxIterations, retry, toolConfig, a.outputToolName, emit, preSend, identity)
		}
		if err != nil {
			addUsage(&usage, outcome.Usage)
			modelCalls += outcome.ModelCalls
			toolExecutions += outcome.ToolExecutions
			partial := partialEvidence(identity, outcome.Messages, usage,
				outcome.FinishReason, modelCalls, toolExecutions, runCost())
			if errors.Is(err, runner.ErrContentFilter) {
				return Result[Output]{}, &RunError{Stage: StageContentFilter,
					Err: &ContentFilterError{Message: outcome.Response.Message}, Partial: partial}
			}
			var loopErr *runner.LoopError
			if errors.As(err, &loopErr) {
				return Result[Output]{}, &RunError{Stage: StageLoopDetected, Err: &LoopDetectedError{
					Pattern:   LoopPattern(loopErr.Pattern),
					ToolNames: append([]string(nil), loopErr.ToolNames...),
					ToolName:  loopErr.ToolName,
					Args:      append(json.RawMessage(nil), loopErr.Args...),
					Count:     loopErr.Count,
					Threshold: loopErr.Threshold,
				}, Partial: partial}
			}
			return Result[Output]{}, classifyRunError(err, partial)
		}
		addUsage(&usage, outcome.Usage)
		modelCalls += outcome.ModelCalls
		toolExecutions += outcome.ToolExecutions
		if err := a.usageLimit.check(usage, modelCalls, toolExecutions, runCost()); err != nil && a.wrapUp == "" {
			return Result[Output]{}, &RunError{Stage: StageUsage, Err: err,
				Partial: partialEvidence(identity, outcome.Messages, usage, outcome.FinishReason, modelCalls, toolExecutions, runCost())}
		}
		if len(outcome.Pending) > 0 {
			return Result[Output]{Messages: outcome.Messages, Usage: usage, FinishReason: outcome.FinishReason,
				Requests: modelCalls, ToolCalls: toolExecutions, Cost: runCost(),
				RunID: identity.RunID, ConversationID: identity.ConversationID,
				Pending: deferredRequests(outcome.Pending)}, nil
		}

		// Output guards screen the final assistant text of a text-mode
		// response before decoding; output-tool responses are screened
		// by result guards and the decoder instead (ADR 0042).
		if len(a.outputGuards) > 0 && len(outcome.Response.Message.ToolCalls) == 0 {
			content, blocked := guard.ApplyOutput(ctx, a.outputGuards, outcome.Response.Message.Content)
			if blocked != nil {
				return Result[Output]{}, &RunError{Stage: StagePolicy, Err: blocked,
					Partial: partialEvidence(identity, outcome.Messages, usage, outcome.FinishReason, modelCalls, toolExecutions, runCost())}
			}
			if content != outcome.Response.Message.Content {
				screened := outcome.Response
				screened.Message.Content = content
				outcome.Response = screened
			}
		}

		output, err := a.decoder.Decode(ctx, outcome.Response)
		if err == nil {
			for _, check := range a.outputChecks {
				if err = check(ctx, runCtx, output); err != nil {
					break
				}
			}
		}
		if err == nil {
			return Result[Output]{Output: output, Messages: a.closeOutputCall(outcome.Messages, outcome.Response),
				Usage: usage, FinishReason: outcome.FinishReason, WrappedUp: outcome.WrappedUp,
				Requests: modelCalls, ToolCalls: toolExecutions, Cost: runCost(),
				RunID: identity.RunID, ConversationID: identity.ConversationID}, nil
		}
		var rejection *model.ModelRetry
		if !errors.As(err, &rejection) || attempt >= a.outputRetries {
			if attempt > 0 {
				err = fmt.Errorf("golem: output failed validation after %d attempts: %w", attempt+1, err)
			}
			return Result[Output]{}, &RunError{Stage: StageDecode, Err: err,
				Partial: partialEvidence(identity, outcome.Messages, usage, outcome.FinishReason, modelCalls, toolExecutions, runCost())}
		}
		if emit != nil {
			emit(RunEvent{Kind: EventOutputRejected, Attempt: attempt + 1, Err: rejection,
				RunID: identity.RunID, ConversationID: identity.ConversationID})
		}
		// Correction round: keep the rejected response as
		// evidence, tell the model why it was rejected, and run again.
		// In tool mode the rejection binds to the output call, so the
		// correction round keeps the pairing providers require. The
		// correction message is this run's addition to the conversation,
		// so it carries the run's identity like every other added turn.
		if call, ok := findOutputCall(outcome.Response.Message.ToolCalls, a.outputToolName); ok {
			correction := model.Message{
				Role:       model.RoleTool,
				ToolCallID: call.ID,
				ToolName:   call.Name,
				Content: fmt.Sprintf("Your result was rejected: %v. "+
					"Correct the arguments and call %s again.", rejection.Err, a.outputToolName),
			}
			identity.Stamp(&correction)
			messages = append(outcome.Messages, correction)
			continue
		}
		correction := model.Message{
			Role:    model.RoleUser,
			Content: fmt.Sprintf("Your previous response was rejected: %v. Correct it and respond again.", rejection.Err),
		}
		identity.Stamp(&correction)
		messages = append(outcome.Messages, correction)
	}
}

func findDeclaredTool[Deps any](tools []tool.Tool[Deps], name string) (tool.Tool[Deps], bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return tool.Tool[Deps]{}, false
}

// recordedToolResult closes a successfully decoded output-tool call in the
// result evidence: the run completed with this output.
const recordedToolResult = "Result recorded."

// closeOutputCall closes the output-tool call of the final response, when
// the run used one, so result evidence keeps the call/result pairing
// providers require. On success the close is a recorded result; for a
// preSendCheck returns the pre-send bound the runner checks before every
// model call: with a counter and PerRequestInputTokens wired, it prices
// the would-be request and fails the run at the usage stage when the
// estimate crosses the bound. Without either, the run sends unchecked.
func (a *Agent[Deps, Output]) preSendCheck() func(ctx context.Context, req model.Request) error {
	if a.tokenCounter == nil || a.usageLimit.PerRequestInputTokens <= 0 {
		return nil
	}
	limit := a.usageLimit.PerRequestInputTokens
	return func(ctx context.Context, req model.Request) error {
		count, err := a.tokenCounter.CountTokens(ctx, tokens.CountInput{Messages: req.Messages, Tools: req.ToolSpecs})
		if err != nil {
			return fmt.Errorf("golem: token count failed before request: %w", err)
		}
		if count > limit {
			return &UsageLimitError{Kind: "per-request input token", Limit: float64(limit), Actual: float64(count)}
		}
		return nil
	}
}

// correction round the caller appends the rejection itself, bound to the
// call.
func (a *Agent[Deps, Output]) closeOutputCall(evidence []model.Message, response model.Response) []model.Message {
	if a.outputToolName == "" {
		return evidence
	}
	call, ok := findOutputCall(response.Message.ToolCalls, a.outputToolName)
	if !ok {
		return evidence
	}
	return append(evidence, model.Message{
		Role:       model.RoleTool,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Content:    recordedToolResult,
	})
}

func findOutputCall(calls []model.ToolCall, name string) (model.ToolCall, bool) {
	for _, call := range calls {
		if call.Name == name {
			return call, true
		}
	}
	return model.ToolCall{}, false
}

// resolveInstructions builds the instructions governing one run: the
// static text, then the evaluated function's result, separated by a blank
// line. Evaluation happens once per run, before the request conversation
// is built.
func (a *Agent[Deps, Output]) resolveInstructions(ctx context.Context, runCtx RunContext[Deps]) string {
	instructions := a.instructions
	if a.instructionsFunc == nil {
		return instructions
	}
	dynamic := a.instructionsFunc(ctx, runCtx)
	switch {
	case dynamic == "":
		return instructions
	case instructions == "":
		return dynamic
	default:
		return instructions + "\n\n" + dynamic
	}
}

// resolvePromptContext evaluates the run's prompt-context function once,
// validates its user-role messages, and stamps them with the run's
// identity. A nil function contributes nothing. Validation happens before
// any model call, so an application-authored malformed turn fails the run
// instead of reaching an adapter.
func (a *Agent[Deps, Output]) resolvePromptContext(ctx context.Context, runCtx RunContext[Deps], identity runner.RunIdentity) ([]model.Message, error) {
	if a.promptContext == nil {
		return nil, nil
	}
	contextMessages, err := a.promptContext(ctx, runCtx)
	if err != nil {
		return nil, fmt.Errorf("golem: prompt context: %w", err)
	}
	out := make([]model.Message, len(contextMessages))
	for i, message := range contextMessages {
		if err := validatePromptContextMessage(message); err != nil {
			return nil, fmt.Errorf("golem: prompt context message %d: %w", i, err)
		}
		identity.Stamp(&message)
		out[i] = message
	}
	return out, nil
}

func validatePromptContextMessage(message model.Message) error {
	if message.Role != model.RoleUser {
		return fmt.Errorf("role %q is not %q; prompt context is user-role data", message.Role, model.RoleUser)
	}
	if len(message.ToolCalls) > 0 || message.ToolCallID != "" || message.ToolName != "" || message.Failed {
		return fmt.Errorf("prompt context cannot carry tool-call or tool-result fields")
	}
	if len(message.Thinking) > 0 {
		return fmt.Errorf("prompt context cannot carry thinking blocks")
	}
	if strings.TrimSpace(message.Content) == "" && len(message.Parts) == 0 {
		return fmt.Errorf("prompt context message has no content or parts")
	}
	for i, part := range message.Parts {
		if err := part.Validate(); err != nil {
			return fmt.Errorf("part %d: %w", i, err)
		}
	}
	return nil
}

// requestMessages builds the ordered request conversation: the run's
// resolved instructions when set, the repaired history with system messages
// removed (instructions govern every run), the run's prompt context, and
// the new user prompt with its attached parts. The prompt context and the
// prompt are the run's additions, so they carry the run's identity;
// history passes through with the identity it already had.
func (a *Agent[Deps, Output]) requestMessages(instructions string, history, contextMessages []model.Message, prompt string, promptParts []model.Part, identity runner.RunIdentity) []model.Message {
	repaired := runner.RepairHistory(history)
	messages := make([]model.Message, 0, len(repaired)+len(contextMessages)+2)
	if instructions != "" {
		messages = append(messages, model.Message{
			Role:    model.RoleSystem,
			Content: instructions,
		})
	}
	for _, message := range repaired {
		if message.Role == model.RoleSystem {
			continue
		}
		messages = append(messages, message)
	}
	messages = append(messages, contextMessages...)
	promptMessage := model.Message{Role: model.RoleUser, Content: prompt, Parts: promptParts}
	identity.Stamp(&promptMessage)
	return append(messages, promptMessage)
}

// exponentialBackoff paces enabled retries: 500 ms after the first failed
// attempt, doubling per attempt, capped at 30 s.
func exponentialBackoff(attempt int) time.Duration {
	if attempt < 1 {
		return retryBaseBackoff
	}
	delay := retryBaseBackoff << (attempt - 1)
	if delay <= 0 || delay > retryMaxBackoff {
		return retryMaxBackoff
	}
	return delay
}

// classifyRunError maps runner outcomes to public stages, attaching the
// run's partial evidence. Cancellation and deadline errors ride a RunError
// like every other failure — Unwrap keeps them matchable with errors.Is —
// because wrapping is the only way their evidence survives. A deliberate
// in-tool stop (&tool.Canceled) lands at the cancellation stage, with the
// sentinel still reachable through errors.As. A crossed usage bound —
// post-response, or the pre-send per-request estimate — lands at the
// usage stage.
func classifyRunError(err error, partial *PartialResult) error {
	var toolErr *runner.ToolError
	var canceledErr *runner.CanceledError
	var limitErr *UsageLimitError
	switch {
	case errors.As(err, &canceledErr):
		return &RunError{Stage: StageCanceled, Err: err, Partial: partial}
	case errors.As(err, &toolErr):
		return &RunError{Stage: StageTool, Err: err, Partial: partial}
	case errors.As(err, &limitErr):
		return &RunError{Stage: StageUsage, Err: err, Partial: partial}
	case errors.Is(err, runner.ErrLoopLimit):
		return &RunError{Stage: StageLoop, Err: err, Partial: partial}
	default:
		return &RunError{Stage: StageModel, Err: err, Partial: partial}
	}
}

// partialEvidence builds the failed run's evidence record, or nil when
// the run produced nothing worth preserving: no model turn completed,
// no usage was reported, and no tool executed — a lone failed provider
// attempt is not evidence.
// addUsage sums one turn's provider-reported consumption into the run's
// cumulative usage, detail fields included.
func addUsage(dst *model.Usage, src model.Usage) {
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CacheReadTokens += src.CacheReadTokens
	dst.CacheWriteTokens += src.CacheWriteTokens
	dst.ReasoningTokens += src.ReasoningTokens
}

func partialEvidence(identity runner.RunIdentity, messages []model.Message, usage model.Usage, finish model.FinishReason, requests, toolCalls int, cost float64) *PartialResult {
	if toolCalls == 0 && usage.InputTokens == 0 && usage.OutputTokens == 0 && !hasAssistantTurn(messages) {
		return nil
	}
	return &PartialResult{Messages: messages, Usage: usage, FinishReason: finish,
		Requests: requests, ToolCalls: toolCalls, Cost: cost,
		RunID: identity.RunID, ConversationID: identity.ConversationID}
}

// hasAssistantTurn reports whether any completed model turn is in the
// evidence.
func hasAssistantTurn(messages []model.Message) bool {
	for _, message := range messages {
		if message.Role == model.RoleAssistant {
			return true
		}
	}
	return false
}
