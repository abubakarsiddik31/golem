# ADR 0060: MCP tool descriptor pinning

Date: 2026-12-17
Status: Accepted

## Context

`mcp.AsTools` passes a server's tool names, descriptions, and schemas to
the model verbatim, and the list is whatever the server says at
discovery time. A malicious or compromised server can hide instructions
in a description, or advertise a harmless tool during review and change
it later (a "rug pull"). OWASP's agentic and MCP lists both name tool
poisoning as a top risk, and published measurements show high attack
success rates against current models. Tool results already pass through
guards; tool definitions do not.

## Decision

`mcp.AsToolsWithPolicy` applies a `mcp.ToolPolicy` to the discovered
descriptors before any tool is bridged:

- `Allow` (path.Match over tool names) drops unlisted tools without
  checking them, so a server cannot add tools to the agent.
- `Pins` (`mcp.Pins`, name to fingerprint) requires every exposed tool to
  match. `ToolInfo.Fingerprint` is SHA-256 over name, title, description,
  both schemas, and annotations, with JSON canonicalized. Non-nil `Pins`
  rejects unpinned tools, so an empty baseline fails closed.
- `Inspect` is an application function that may reject a descriptor, for
  example by running `memory.NewScanner` over its text. The `mcp`
  package does not import `memory`; the application connects them.

Any violation fails the whole call with every offending tool joined as
`*mcp.PinError` or `*mcp.InspectError` and returns no tools. `AsTools`
becomes the zero policy, unchanged in behavior. `Client.PinTools` and
`mcp.PinTools` record a baseline.

## Consequences

- Additive: a new function, types, and a `ToolInfo` method.
- Pins detect change, not initial maliciousness; the guide says so and
  points to `Inspect` and review.
- Checking happens at discovery. The bridged tool set is a snapshot, so a
  server that changes mid-run is caught on the next discovery.

## Alternatives considered

- **Verify on every call.** Rejected: it adds a `tools/list` round trip
  per call, and the model only ever saw the snapshot.
- **Trust on first use inside the client.** Rejected: silent baselining
  hides the review step; the application records pins deliberately.
- **Importing the memory scanner into `mcp`.** Rejected: it couples two
  packages and fixes one heuristic; an `Inspect` function takes any.
- **Signed descriptors.** Deferred: the protocol has no signature
  mechanism to build on.
