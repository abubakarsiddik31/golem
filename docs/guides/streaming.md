# Streaming

## Purpose

Show progress as the model generates: every fragment forwarded the moment
it arrives, across tool turns and correction rounds, while the run still
produces its canonical `Result`.

## When to use

Chat UIs, long generations, anything where silence looks like a hang. Not
when retry resilience matters more than progress — streamed turns are
single-attempt.

## How it works

The port is an optional capability: models that can stream implement
`model.StreamingModel`; `Model` itself is unchanged, so fakes and simple
adapters are unaffected. `GenerateStream` delivers each fragment through
a synchronous callback on the caller's goroutine — no goroutines, no
buffers, no backpressure policy — and returns the fully assembled
`model.Response`, the same shape and normalization `Generate` would
produce.

Agents stream whole runs: `RunStream` (and `RunStreamWithHistory`)
forward every delta — text, tool-call arguments, re-streamed correction
rounds — in arrival order and return the identical `Result`.

## Example

Run `examples/streaming`:

```bash
OPENAI_API_KEY=sk-... go run ./examples/streaming
```

```go
result, err := agent.RunStream(ctx, runCtx, "summarize the match",
    func(d model.Delta) error {
        fmt.Print(d.Content)
        return nil // a non-nil return stops the run
    })
```

## Serving over HTTP

Run [the HTTP example](../../examples/http-server/main.go) with
`go run ./examples/http-server`. It uses an offline `testmodel` fake unless
`OPENAI_API_KEY` is set. Try both endpoints with the same conversation ID.

```sh
curl -s http://127.0.0.1:8080/chat -H 'Content-Type: application/json' \
  -d '{"conversation_id":"demo","message":"Hello"}'
curl -N http://127.0.0.1:8080/chat/stream -H 'Content-Type: application/json' \
  -d '{"conversation_id":"demo","message":"Again"}'
```

The first response includes the answer, token counts and estimated cost.
The second flushes a JSON string in each `delta` event, then a `done` event
with the full result or an `error` event if the run fails. Passing
`r.Context()` to both runs cancels generation when the client disconnects.

The example keeps [sessions](sessions.md) in memory and applies [usage
limits](usage-limits.md) per run. Prices are illustrative. For a deployed
service, authenticate clients, scope IDs to their owners, expire old
sessions and serialize turns for the same ID.

## API surface

- `model.StreamingModel` — `GenerateStream(ctx, request, onDelta func(model.Delta) error) (Response, error)`
- `model.Delta{Content string, ToolCalls []ToolCallDelta}`
- `(*Agent).RunStream(ctx, runCtx, prompt, onDelta)`
- `(*Agent).RunStreamWithHistory(ctx, runCtx, history, prompt, onDelta)`

## Gotchas

- The model must implement `model.StreamingModel`; otherwise `RunStream`
  fails up front — no silent fallback to non-streaming generation.
- Streamed turns are single-attempt: a retryable failure ends the run at
  the model stage instead of replaying fragments the caller already saw.
  A `model.Fallback` honors the same rule between its members — see
  [Retries](retries.md).
- An error returned from `onDelta` stops the run and comes back at the
  model stage with the original error reachable via `errors.Is`.
- Failures carry the run's partial evidence on `RunError.Partial`,
  exactly like unstreamed runs; the Gemini adapter also fails a stream
  that ends without its terminal finishReason chunk instead of passing a
  network truncation off as a short complete answer.
- Deltas are in-flight progress, not a persistence contract.
- Decisions live in `docs/adr/0008-streaming-port.md` and
  `docs/adr/0009-agent-streaming-runs.md`.
