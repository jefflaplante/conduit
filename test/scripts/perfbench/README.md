# perfbench

A local performance baseline for the gateway. It starts a whole gateway in
process (`gateway.New` + `Start`, real HTTP and WebSocket listeners, a fresh
SQLite database in a temp directory) and drives it with WebSocket clients
that speak the client protocol. The only thing mocked is the outside world:

- **Model**: `fake_anthropic.go`, an HTTP server that speaks the Anthropic
  Messages API (SSE streaming and plain JSON). The real Anthropic provider
  talks to it through `base_url`, so request building, SSE parsing, the tool
  loop, usage accounting and transcript writes all run as in production.
- **Tools**: `Read` on a synthetic temp workspace.
- Nothing leaves the machine and no credentials are needed.

## Run

```bash
go run -tags manual ./test/scripts/perfbench                      # all scenarios, about 1 minute
go run -tags manual ./test/scripts/perfbench -scenario stream,fanout
go run -tags manual ./test/scripts/perfbench -profiles /tmp/prof  # CPU + allocation profiles per scenario
go run -tags manual ./test/scripts/perfbench -json out.json       # machine-readable results
go run -tags manual ./test/scripts/perfbench -logs discard        # take log writing out of the numbers
go run -tags manual ./test/scripts/perfbench -scale 0.2           # fewer turns, quick check
```

Micro-benchmarks for the per-delta path live beside the code:

```bash
go test ./internal/gateway -run '^$' -bench Perf -benchmem
go test ./internal/ai      -run '^$' -bench Perf -benchmem
```

## Scenarios

| name | what it drives |
|---|---|
| `idle` | 10 s with one connected client and no turns: CPU of the gateway's own timers |
| `stream` | 1 client, 200 deltas of 24 B sent as fast as the model can |
| `stream-paced` | 1 client, 60 deltas 5 ms apart: time to first token and relay delay at a realistic token rate |
| `stream-long` | 1 client, 4000 deltas (a ~96 KB reply) |
| `tools` | 3 tool rounds (`Read`) then a reply. Rounds after the first are not streamed by the gateway, so this scenario reports no deltas |
| `concurrent` | 16 clients, each in its own session |
| `fanout` | 1 session mirrored to 8 other `threads.live.v1` connections |
| `session-growth` | 1500 short turns in one session: first tenth against last tenth |

A turn's shape is a directive in the user message
(`bench{deltas=200 bytes=24 delay=5ms tools=3}`) that the fake model reads.

## What the columns mean

- **turn**: chat frame sent to `stream_end` read, at the client.
- **TTFT**: chat frame sent to the first `stream_delta` read.
- **relay**: each delta carries the time the fake model wrote it; relay is
  how much later the client read it. It is the gateway's own per-delta
  delay (SSE parse, live-turn bookkeeping, JSON, WebSocket write).
- **CPU ms/turn, allocs/turn, KB/turn**: whole process (rusage,
  `runtime.MemStats`), so they include the fake model and the clients. Use
  `-profiles` to see the gateway's share by function.
- **log B/turn**: bytes the gateway logged per turn.
- **calls/turn, req KB/call**: model calls per turn and the request size.

Numbers are only comparable on the same machine. Record the machine with
the result (the JSON output does).

## Baseline

`baseline/` holds recorded runs, named by date and commit. The first one
(`2026-12-14-main-a8cdad3.json`) is from a 4-vCPU cloud container
(Xeon 2.1 GHz, Go 1.27.5), logs to a file:

| scenario | turns/s | turn p50 / p95 / p99 ms | TTFT p50 ms | relay p50 / p99 ms | CPU ms/turn | KB/turn |
|---|---|---|---|---|---|---|
| stream | 101 | 9.1 / 15.8 / 19.9 | 4.1 | 1.39 / 4.37 | 16.2 | 2,540 |
| stream-paced | 2.8 | 351 / 368 / 369 | 9.1 | 0.28 / 1.54 | 41.7 | 1,076 |
| stream-long | 4.9 | 207 / 235 / 258 | 10.5 | 52.2 / 158 | 430 | 218,477 |
| tools | 61 | 15.6 / 22.8 / 27.2 | n/a | n/a | 25.2 | 5,014 |
| concurrent (16) | 194 | 74.1 / 130 / 175 | 36.8 | 3.84 / 15.7 | 14.1 | 2,377 |
| fanout (1+8) | 67 | 14.3 / 20.4 / 28.6 | 4.7 | 3.33 / 9.67 | 33.6 | 4,461 |
| session-growth | 203 | 4.3 / 8.5 / 14.5 | 3.3 | 0.51 / 1.74 | 7.0 | 752 |

Idle: 0.38 ms of CPU per second.

Micro-benchmarks on the same machine:

| benchmark | result |
|---|---|
| live turn, 200 deltas | 4.4 µs/delta, 0.63 MB per reply |
| live turn, 1000 deltas | 8.7 µs/delta, 13 MB per reply |
| live turn, 4000 deltas | 28.7 µs/delta, 207 MB per reply |
| live turn, 4000 deltas, 8 watchers | 58.9 µs/delta, 222 MB per reply |
| one frame to one connection | 3.6 µs, 257 B |
| SSE parse | 5.1 µs and 22 allocations per delta, 26 MB/s |

## After the first fixes

`baseline/2026-12-14-fixes-70ccd6c1.json`, same machine, same day. The fixes:
history defaults for unset fields, a linear live catch-up buffer, mirror
frames encoded once, reply deltas coalesced (25 ms), and streamed rounds
after a tool call.

| scenario | turn p50 ms (before → after) | CPU ms/turn | KB/turn | note |
|---|---|---|---|---|
| stream | 9.1 → 9.3 | 16.2 → 14.1 | 2,540 → 1,840 | |
| stream-paced | 351 → 340 | | | relay p50 0.28 → 22 ms: text is held up to 25 ms |
| stream-long | 207 → 81 | 430 → 114 | 218,477 → 14,438 | the quadratic buffer |
| tools | 15.6 → 16.0 | | | first text 13 ms into the turn; before, none until the end |
| concurrent (16) | 74.1 → 71.6 | | | 194 → 206 turns/s |
| fanout (8 mirrors) | 14.3 → 9.3 | 33.6 → 15.4 | | 200 back-to-back deltas reach a watcher as 2 frames |

Numbers from one run each on a shared 4-vCPU machine: differences of
10% or less are noise.

## After the cleanup (findings 6 to 9)

`baseline/2026-12-14-fixes-abf3f900.json`: the reply and the turn's accounting
in one transaction, no session read at stream end, a one-pass decode of
text delta events.

| scenario | turn p50 ms (previous → now) | CPU ms/turn | allocs/turn |
|---|---|---|---|
| stream | 9.3 → 7.2 | 14.1 → 11.6 | 8,611 → 6,938 |
| stream-long | 81 → 61 | 114 → 89 | 114,780 → 82,588 |
| tools | 16.0 → 12.8 | 26.3 → 22.2 | 9,054 → 8,632 |
| fanout (8 mirrors) | 9.3 → 7.1 | 15.4 → 12.2 | 8,793 → 7,111 |

`BenchmarkPerfParseSSEStream`: 5.1 → 3.7 µs and 22 → 14 allocations per delta.
