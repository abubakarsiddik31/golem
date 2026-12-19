# ADR 0059: Permission policy and unattended denial

Date: 2026-12-17
Status: Accepted

## Context

Deferred approval (ADR 0018) pauses a run only when a tool defers
itself, so every tool author writes the gate and an operator cannot say
"ask before any delete" in one place. Pydantic AI Harness ships a
`Permissions` capability — allow, ask, or deny by rule and mode — and a
`DenyUnanswered` handler that lets an unattended run finish instead of
hanging on a pending approval. The OWASP agentic list names tool misuse
and unexpected code execution among its top risks, and a central policy
is the smallest control that addresses them.

## Decision

**Ask verdict.** `guard.ActionAsk` and `guard.Ask(reason)` join the
tool-call guard verdicts. In `ApplyToolCall` an Ask records an approval
deferral (`*tool.Deferred` of kind approval) and the chain continues, so
a later Block still refuses the call. At the input, result, and output
boundaries an Ask is an invalid verdict and blocks, as every unknown
verdict does. The runner already turns a deferral error into a pending
call, so pause, resume, events, and denial reuse the ADR 0018 path. An
approved resume now executes through the same guard chain and output
policy as a first execution — tool-call guards with Asks ignored, result
guards, the output limit, spill, and summary — so an argument rewrite or
Block still holds after approval and approved output is screened. This
also covers tools that defer themselves; previously an approved re-run
skipped every guard.

**Policy package.** `package permission` adds `Policy`, `Rule`, and
`Decision` (`Ask` zero, `Allow`, `Deny`). Rules match a `path.Match`
tool pattern and an optional argument predicate; among matches Deny
beats Ask beats Allow regardless of order, and the zero `Default` asks.
`Policy.Guard` validates and returns a `guard.ToolGuard`; `Evaluate`
exposes the decision for previews and tests.

**Unattended denial.** `golem.DenyUnanswered(pending, reason)` builds
`DeferredResults` that deny each approval and answer each external call
with a "no one is attending" result.

## Consequences

- Operators set tool permissions in one place; tools keep their own gates.
- The change is additive: a new constant after `ActionRetry`, a new
  package, and a new function. `apidiff` stays compatible.
- The default fails toward asking. A policy is a checkpoint, not
  isolation; the threat model's tool-authorization guidance is unchanged.

## Alternatives considered

- **Remembered approvals in the policy.** Rejected: it would add mutable
  state with its own lifecycle. The application swaps the policy or adds
  an Allow rule.
- **Permission modes (accept-edits, plan, bypass).** Rejected for v1: an
  application swaps `Default` or the rule list, which says the same
  thing without a mode vocabulary Golem would have to maintain.
- **An LLM approver or judge in the policy.** Deferred: a model's yes is
  a security-relevant decision the application should wire explicitly,
  as a guard it owns.
- **A separate pause mechanism for the policy.** Rejected: reusing the
  deferral keeps one resume contract.
