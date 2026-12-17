# Permissions

## Purpose

Decide by rule whether a model-requested tool call may run, must wait
for a person, or is refused — without writing approval logic into every
tool. The `permission` package turns a list of rules into a tool guard;
calls that need a decision pause the run through the same deferred-tool
path a tool uses when it defers itself.

## When to use

Agents with tools that change things — deleting files, sending messages,
running commands — where some calls are safe, some need sign-off, and
some should never happen. Use it when one policy should cover many tools,
or when an operator rather than the tool author owns the rules.

When a single tool already knows its own gate, defer from inside that
tool (see [Deferred tools](deferred-tools.md)); when you only need to
refuse or rewrite, a plain [guard](guardrails.md) is enough.

## How it works

A `permission.Policy` holds rules and a default. Each `permission.Rule`
matches a tool name with a `path.Match` pattern (empty matches every
tool) and optionally the call's raw JSON arguments through `When`, then
assigns a decision:

| Decision | Effect |
|---|---|
| `permission.Allow` | the call runs |
| `permission.Ask` | the run pauses with a pending approval carrying the rule's reason; the tool does not run until approved |
| `permission.Deny` | the model reads a refusal in place of the tool result; the tool never runs |

Among the rules that match one call, Deny beats Ask and Ask beats Allow,
whatever the order they were written in. A call no rule matches receives
`Policy.Default`; its zero value is Ask, so an empty policy fails toward
asking, not toward allowing. `Policy.Guard` validates the policy — a
malformed pattern or an unknown decision is an error — and returns a
`guard.ToolGuard` for `golem.WithToolGuards`.

An Ask is the new `guard.Ask` verdict: the run ends with
`Result.Pending.Approvals` set, exactly as for a tool that defers
itself, and you resume with `Agent.RunWithDeferredResults`. Approving
executes the tool; denying hands the model your reason. An Ask does not
end the guard chain: a Block registered after it still wins, so a call a
later guard refuses never pauses. An approved call runs through
the guards again with Asks ignored, then executes, then passes the
result guards and output limits like any call: an argument rewrite or a
Block still holds after approval, and the guard that decided the Ask
runs a second time, so keep it a pure function of the call.

For a run nobody attends — a batch job, a scheduled agent —
`golem.DenyUnanswered(result.Pending, reason)` builds a
`DeferredResults` that denies every approval with the reason and answers
every external call with a "no one is attending" result, so the run
resumes and finishes instead of waiting.

## Example

`go run ./examples/permissions` runs offline: a delete pauses for
approval and is approved, the same pause is denied unattended, and a
shell command matching a deny rule is refused.

```go
gate, err := permission.Policy{
    Default: permission.Allow,
    Rules: []permission.Rule{
        {Tool: "delete_*", Decision: permission.Ask, Reason: "deletes need sign-off"},
        {Tool: "run_command", Decision: permission.Deny, Reason: "no shell here"},
    },
}.Guard()
if err != nil {
    return err
}
agent, err := golem.New[Deps, string](client, golem.DecodeText(),
    golem.WithTools[Deps, string](deleteFile),
    golem.WithToolGuards[Deps, string](gate))

result, _ := agent.Run(ctx, runCtx, "delete notes.txt")
if result.Pending != nil {
    // Ask a person, or deny without one:
    results := golem.DenyUnanswered(result.Pending, "")
    result, _ = agent.RunWithDeferredResults(ctx, runCtx, result.Messages, results, "")
}
```

## API surface

- `permission.Policy{Rules, Default}` — the rules and the fallback decision.
- `permission.Rule{Tool, When, Decision, Reason}` — one rule.
- `permission.Allow`, `permission.Ask`, `permission.Deny` — decisions;
  `Decision.String` names them.
- `Policy.Evaluate(call) (Decision, reason)` — the decision without
  running anything, for previews and tests.
- `Policy.Validate() error` and `Policy.Guard() (guard.ToolGuard, error)`.
- `guard.Ask(reason)` and `guard.ActionAsk` — the tool-call verdict that
  pauses for approval.
- `golem.DenyUnanswered(pending, reason) DeferredResults`.

## Gotchas

- A policy is a checkpoint on what the model asks for, not isolation. An
  allowed tool runs with the process's full authority, and a rule on
  arguments is only as strong as the parsing in `When`. Keep authorizing
  actions inside the tool, as the [threat model](../../THREAT_MODEL.md)
  asks.
- `When` receives model-produced JSON. Make an Allow rule return false,
  and a Deny or Ask rule return true, when the arguments do not parse.
- `guard.Ask` is valid only for tool calls. At the input, result, and
  output boundaries it blocks (fail-closed).
- A tool that also defers itself still pauses when its own gate says so;
  the policy's Ask and the tool's deferral each produce one pending call.
- Remembering a past approval ("allow this tool for the rest of the
  session") is application state: apply it by swapping the policy or
  adding an Allow rule before the resumed run.
- Decision record: [ADR 0059](../adr/0059-permission-policy.md).
