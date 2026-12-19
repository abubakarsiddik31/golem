# Contributing to Golem

Thanks for improving Golem. This guide covers the practical steps;
[AGENTS.md](AGENTS.md) holds the full coding rules and
[docs/foundation.md](docs/foundation.md) explains the architecture and package
boundaries your change must preserve.

## Getting set up

Golem targets Go 1.26.5 or newer and has no dependencies beyond the standard
library, so a normal checkout is all you need:

```bash
git clone https://github.com/abubakarsiddik31/golem.git
cd golem
go build ./...
go test ./...
```

The full suite is offline: provider calls are faked in unit tests, and no test
reads credentials or touches the network. Keep it that way — new tests must
not call a live provider either.

## Making a change

1. Run the required checks before every commit and fix anything they report:

   ```bash
   gofmt -w <changed-go-files>
   go build ./...
   go test ./...
   go vet ./...
   staticcheck ./...
   scripts/coverage.sh
   scripts/apidiff.sh
   ```

   `staticcheck` and `apidiff` are CI-only tools, not module dependencies:
   install them with `go install honnef.co/go/tools/cmd/staticcheck@2026.1`
   and `go install golang.org/x/exp/cmd/apidiff@latest`. The coverage script
   enforces the statement-coverage floor; raise the floor when coverage
   rises rather than lowering it to land a change.

   Benchmarks are not part of the gate — absolute numbers vary by machine.
   If your change touches the runner loop, PDF extraction, or document
   extraction, run `scripts/bench.sh` before and after and compare the two
   with `benchstat`. The recorded baseline and what each number means are in
   [docs/benchmarks.md](docs/benchmarks.md).

2. Add or extend tests alongside the behavior change. Cover the primary
   failure path with `errors.Is` or `errors.As` so causal errors stay
   inspectable, and avoid assertions that depend on sleeps or scheduling luck.

3. Keep user-facing behavior documented in the same change: update the guide
   in [docs/guides/](docs/guides/) that owns the behavior, keep the matching
   runnable example in [examples/](examples/) in sync, and update the README
   index when adding either. A change is complete only when all three agree.

4. Write Conventional Commit subjects, for example
   `feat(core): add typed agent configuration`, and commit one coherent,
   verified change at a time.

## Releases

Golem follows SemVer ([ADR 0041](docs/adr/0041-the-v1-freeze.md)):

- **Patch** (`v1.3.1`): bug fixes and documentation corrections, with no
  new exported API. Release one as soon as a fix merges instead of
  holding it for the next features.
- **Minor** (`v1.4.0`): new features and exported API.

To release, move the changelog's Unreleased entries under the new
version and date, update [docs/ROADMAP.md](docs/ROADMAP.md) for a minor,
and run `scripts/apidiff.sh <previous-tag>`. After that change merges,
create an annotated tag on `main` and a GitHub release from the
changelog entry.

## Design changes

New public API, package boundaries, and concurrency behavior follow the
conventions in
[.agents/skills/golem-api-design/SKILL.md](.agents/skills/golem-api-design/SKILL.md):
write the caller's intended code first, prefer concrete types and options over
interfaces, and keep provider-specific types behind the `model` package.
Decisions that shape public contracts are recorded as ADRs in
[docs/adr/](docs/adr/); expect a short ADR for anything difficult to reverse.

## Community standards

Participation in the Golem community is governed by our [Code of Conduct](CODE_OF_CONDUCT.md). All participants, contributors, and maintainers are expected to adhere to its standards to maintain a welcoming, inclusive, and constructive environment.

## Reporting issues

Open a GitHub issue with the Golem version, the provider and model if
applicable, and a minimal reproduction — a scripted `testmodel` fake is
preferred when the bug is in the execution loop. Security reports go through
[SECURITY.md](SECURITY.md), never a public issue.
