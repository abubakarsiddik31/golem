# Usage limits

## Purpose

Bound what one run can consume: input, output, and total tokens, plus the
model requests and tool executions it performs, counted across everything
the run does.

## When to use

Untrusted prompts, tools that trigger long exchanges, cost-sensitive
production — anywhere a runaway loop must stop.

## When a simpler bound suffices

`WithMaxIterations` already caps model turns per run; reach for usage
limits when the bound must be about tokens or spend, not turns.

## How it works

`golem.UsageLimit` carries six independent bounds; each zero value
means unbounded and the zero struct disables the limit entirely. Usage is
counted cumulatively across every model turn, retried call, and
correction round, and checked after each model response: the response
that crosses a bound fails the run at the `usage` stage — even when it
would have decoded successfully. A response that asks for tools stops the
run before those tools execute, so a runaway tool loop ends at the
crossing turn. The failure wraps a typed
`golem.UsageLimitError` naming the crossed dimension, its bound, and the
run's actual usage, and `RunError.Partial` preserves the conversation
including the crossing response, the usage it reported, and the run's
request and tool counts.

Tokens come from provider-reported usage. Requests and tool executions
are counted by the run itself: a request is one provider call, retried
attempts included, and a tool execution is one tool run — rejected calls
count, because the tool ran; unknown-tool requests and interrupted
output-tool co-emissions do not.

The sixth bound is about money: with `golem.WithPrice` wiring a
`model.Price`, `UsageLimit.Cost` bounds the run's cumulative priced cost
in US dollars, checked with the other bounds after each model response.
The price is the application's — rates from an adapter package or your
own terms — so the bound without a price fails construction. See
[Cost](cost.md) for the pricing seam.

The run surfaces those counts on every result, successful or not:
`Result.Requests` and `Result.ToolCalls` carry the same numbers the
limit checks and `RunError.Partial` preserves, so a cost ledger reads
them off the result instead of inferring activity from messages. The
counts cover one run only — a delegated sub-agent's activity stays in
the sub-agent's own result (see the agent delegation guide).

## Wrapping up instead of failing

A failed run throws away work the model already did. `golem.WithWrapUp`
answers a crossed bound with one last model turn instead: the tool calls
the model requested are closed unexecuted, an instruction is sent as a
user message (`golem.DefaultWrapUp` when you pass an empty string), and
the model's reply becomes the run's output with `Result.WrappedUp` set.
The wrap-up turn is on top of the limit, so a run can exceed it by one
response, and a response that finishes the run while crossing the bound
is accepted rather than failed. If the model asks for tools again on the
wrap-up turn, the run fails at the usage stage as it would without
`WithWrapUp`. Check `Result.WrappedUp` before treating the output as
complete. `PerRequestInputTokens` is unaffected: an oversized request
still never goes out.

## Example

`examples/usage-wrap-up` runs the same over-limit conversation with and
without `WithWrapUp` — offline, scripted model.

See `ExampleWithUsageLimit` in package docs:

```go
agent, _ := golem.New[struct{}, string](client, decoder,
    golem.WithUsageLimit[struct{}, string](golem.UsageLimit{TotalTokens: 10_000}),
)

result, err := agent.Run(ctx, runCtx, prompt)
var usageErr *golem.UsageLimitError
if errors.As(err, &usageErr) {
    // stop, alert, or degrade — the run did not finish
}
log.Printf("run used %d input and %d output tokens across %d requests and %d tool calls",
    result.Usage.InputTokens, result.Usage.OutputTokens, result.Requests, result.ToolCalls)
```

## API surface

- `golem.WithUsageLimit[Deps, Output](limit UsageLimit)`
- `golem.UsageLimit{InputTokens, OutputTokens, TotalTokens, Requests, ToolCalls int; PerRequestInputTokens int; Cost float64}`
- `golem.UsageLimitError{Kind, Limit, Actual}` via `RunError{Stage: StageUsage}` —
  the bounds are floats, whole numbers for tokens and activity, dollars
  for cost
- `golem.StageUsage`
- `golem.WithWrapUp[Deps, Output](instruction string)`, `golem.DefaultWrapUp`,
  `golem.Result.WrappedUp` — answer a crossed bound instead of failing
- `golem.Result.Requests`, `golem.Result.ToolCalls` — the counts a
  successful (or paused) run performed, shared with the limit's
  accounting; `golem.PartialResult.Requests`, `golem.PartialResult.ToolCalls`
  on failure

## Gotchas

- Providers that do not report usage count as zero tokens — a token limit
  never trips without provider-reported usage. Request and tool-call
  bounds count locally and always apply.
- Negative values fail construction.
- The check is post-response by design: one response may overshoot the
  bound before the run stops, and its requested tools never run. The exception is
  `UsageLimit.PerRequestInputTokens`: with a counter wired
  (`golem.WithTokenCounter`), the runner prices the request before it is
  sent and the oversized request never goes out — see
  [Token counting](token-counting.md).
- A cost bound prices usage at the rates you supplied; it is an
  estimate against your price snapshot, not a provider-enforced
  ceiling — see the [cost guide](cost.md)'s gotchas.
