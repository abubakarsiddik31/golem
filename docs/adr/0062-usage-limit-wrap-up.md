# ADR 0062: Enforce usage limits in the loop and optionally wrap up

Date: 2026-12-17
Status: Accepted

## Context

`WithUsageLimit` was documented as checked after every model response,
but the agent only checked cumulative usage after the whole tool loop
returned. A runaway loop therefore ran to the iteration cap before the
bound failed it, and a failed run discarded the work the model had
already done. Long-running agents commonly want a bounded run to end with
the best answer available instead of an error.

## Decision

- The runner takes an internal `Budget` check, called after each model
  response that requests tools and before each following turn, with the
  loop's cumulative usage and activity (the agent adds earlier correction
  rounds). A crossed bound stops the run at that turn, before the
  response's tools execute, with the same `UsageLimitError` at the usage
  stage. The post-run check remains for a final response that crosses.
- `golem.WithWrapUp(instruction)` answers a crossed bound with one extra
  model turn: requested tool calls are closed with a "Not executed"
  result, the instruction (`DefaultWrapUp` when empty) is sent as a user
  message, and the reply is the output with `Result.WrappedUp` set. A
  further tool request on that turn fails the run as before. With wrap-up
  configured, a final response that merely crosses the bound is accepted.

## Consequences

- Without `WithWrapUp`, failures happen earlier and `Partial` ends at the
  crossing assistant turn, whose tool calls are repaired on resume like
  any interrupted batch. The error type and stage are unchanged.
- A wrapped run can exceed the bound by one response; the guide says so.
- `Result` gains one field; the API change is additive.
- The turn cap is extended by one for the wrap-up turn so it cannot be
  starved by `WithMaxIterations`.

## Alternatives considered

- **Wrap up on the iteration cap too.** Deferred: it needs its own
  option semantics and is a separate decision.
- **Remove tools from the wrap-up request.** Rejected: providers disagree
  on tool-free requests whose history holds tool calls, and an output
  tool must stay callable; the instruction plus a failure fallback is
  portable.
- **Always wrap up.** Rejected: callers that alert on limit failures rely
  on the error.
