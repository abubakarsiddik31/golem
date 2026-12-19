# ADR 0061: Scan skills before they enter the catalog

Date: 2026-12-17
Status: Accepted

## Context

A skill is Markdown the model is told to follow. Skills are often copied
from third parties, so a poisoned one is a prompt injection with the
standing authority of an instruction, loaded on demand and hard to spot
in a catalog. The memory package already ships an artifact scanner for
untrusted text; skills did not use it.

## Decision

`skills.Config` gains two optional fields:

- `Scanner memory.ArtifactScanner` checks each discovered skill's name,
  description, and full body (before truncation). A skill with any
  finding is left out of the catalog, so the model neither sees it listed
  nor can load it; asking for it is an unknown-skill retry.
- `OnRejected func(Rejection)` is called synchronously from `New` once per
  skipped skill with its findings, so the application can log or surface
  it. Findings name a threat and rule, never the matched text.

If the scanner rejects every skill, `New` fails. A nil `Scanner` keeps
today's behavior.

## Consequences

- Additive and opt-in; `skills` now imports `memory`, which depends only
  on `model` and `tool`, so no cycle or provider dependency appears.
- Files under `scripts/` and `references/` are not scanned; the guide
  says so. The scanner is pattern matching, not a trust boundary.
- A rejected skill is silent unless the application sets `OnRejected`.

## Alternatives considered

- **Fail `New` on the first flagged skill.** Rejected: one bad skill in a
  shared pack should not take down the rest; the callback keeps it
  visible.
- **Define a scanner interface in `skills`.** Rejected: it would repeat
  `memory.ArtifactScanner` and its `Finding` type.
- **Scan on load instead of at construction.** Rejected: a flagged skill
  would still be advertised in the catalog.
