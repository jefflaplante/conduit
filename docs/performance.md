# Performance metrics and turn tracing

The gateway measures its own hot paths and gives every turn a trace id.
Nothing here leaves the host: there is no exporter, no new dependency and
no configuration. The numbers are read from the two diagnostics endpoints
the gateway already had, and the trace id is read from the logs.

- `GET /prometheus`: Prometheus text format. Histograms are
  `<name>_bucket{le="..."}`, `<name>_sum`, `<name>_count`.
- `GET /metrics`: JSON. The same metrics are under `performance`, in a
  compact form: a counter is a number, a histogram is
  `{count, sum, p50, p95, p99}` (quantiles estimated from the buckets), a
  labelled family is an object keyed by label value. Metrics that have
  recorded nothing are left out.

Both are gated as before: with `"diagnostics": {"require_auth": true}`
they need a token, and a member token is always refused (403); owner and
automation tokens read them. Write the key out: a config file that has no
`diagnostics` block serves `/metrics` and `/prometheus` without a token.
Counters and histograms start at zero when the gateway starts.

```bash
curl -s -H "Authorization: Bearer $TOKEN" http://localhost:19999/prometheus | grep '^conduit_ws_'
curl -s -H "Authorization: Bearer $TOKEN" http://localhost:19999/metrics | jq .performance
```

## Which metric answers which question

Durations are in seconds. `outcome` is `ok`, `error` or `cancelled`.

| Question | Metric | Labels |
|---|---|---|
| How long until the user sees the first words? | `conduit_ws_turn_first_delta_seconds` (from `stream_start` to the first delta) | `outcome` |
| How long does a streamed reply take? | `conduit_ws_turn_duration_seconds` (from `stream_start` to the end of the turn) | `outcome` |
| How many deltas does a reply send? | `conduit_ws_turn_deltas` | `outcome` |
| Is the time in the model? | `conduit_provider_call_duration_seconds`, `conduit_provider_ttft_seconds` (streaming calls) | `outcome` |
| Is the time in tools? | `conduit_tool_round_duration_seconds` (all calls of one round), `conduit_tool_call_duration_seconds` (one call) | `outcome` |
| What does the gateway send and receive? | `conduit_ws_frames_sent_total`, `conduit_ws_frame_sent_bytes_total`, `conduit_ws_frames_received_total`, `conduit_ws_frame_received_bytes_total` | `type` |
| Are clients keeping up? | `conduit_ws_send_buffer_depth` (frames waiting, sampled at each enqueue; a full buffer is above the last bucket), `conduit_ws_dropped_deltas_total`, `conduit_ws_slow_client_closes_total` | none |
| How long does connecting take? | `conduit_ws_handshake_duration_seconds` (authentication, upgrade, first `gateway_info`) | `outcome` |
| What does mirroring a turn cost? | `conduit_live_mirror_recipients` (mirrors per frame), `conduit_live_mirror_frames_total`, `conduit_live_catchups_total`, `conduit_live_catchup_buffer_bytes` (largest per turn), `conduit_live_catchup_truncations_total` | none |
| How expensive is the thread list? | `conduit_thread_snapshot_build_seconds`, `conduit_thread_snapshot_threads` | `outcome` on the first |
| How expensive is a history page? | `conduit_thread_history_query_seconds`, `conduit_thread_history_rows`, `conduit_thread_history_bytes` | `outcome` on the first |
| What does the home device pusher cost? | `conduit_entity_push_tick_seconds`, `conduit_entity_push_frames_total`, `conduit_entity_push_bytes_total`, `conduit_entity_push_skipped_clients_total` (clients skipped because their buffer was over half full) | `kind` (`snapshot`, `delta`) on frames and bytes |
| How long do pictures take? | `conduit_media_get_duration_seconds`, `conduit_media_get_bytes_total`, `conduit_camera_snapshot_duration_seconds` | `outcome` on the durations |

Where each is recorded: frames in `queueFrame` and the read loop
(`internal/gateway/ws_frames.go`, `ws_client.go`); the streamed reply in
the WebSocket turn sink (`ws_chat_sink_perf.go`); provider calls in the
router's `meterCall` (`internal/ai/route_call_perf.go`); tools in the
execution engine (`internal/tools/execution_perf.go`); the rest at the
handler that does the work. The turn metrics are those of the WebSocket
sink: a Telegram or cron turn shows up in the provider and tool metrics
only.

### Labels

A label is one key with a fixed set of values, declared in
`internal/monitoring/perf_metrics.go`; a family is an array indexed by the
value, so a value outside the set cannot be recorded. There are three:
`outcome`, `kind`, and `type` (the protocol's frame types, plus `system`
and `other` for anything else, a client's made-up type included). Session
keys, principals, user and device names, client names, thread ids, topics,
entity ids, tool names, providers and models are never labels: providers
and models are the operator's own text and change with the configuration,
so they are in the log lines and the call log instead, next to the trace
id. Tests hold this (`TestPerfLabelHygiene`,
`TestPerf_PrometheusLabelHygiene`).

Frame-type counters write only the types that have been seen; the small
families always write every series.

## Following one turn

Every turn gets a trace id when the turn runner takes it: 32 hex digits,
random, meaning nothing. It rides the turn's context and is on:

- the turn's log lines, as `trace_id`:
  `turn started` (session, kind, time spent queued), `router route`
  (provider, model), `provider call` (provider, model, outcome, error
  class, latency, time to first token), `tool round` (depth, calls,
  failed, duration), `ws stream finished` (outcome, deltas, duration, time
  to first delta), `turn finished` (outcome, duration);
- every record of the turn in the LLM call log
  (`<data_dir>/logs/llm-calls.jsonl`), as `trace_id`, next to the
  `turn_id` it already had;
- `stream_start` on the WebSocket, as `trace_id`, so a client can show or
  log it.

```bash
grep 0123456789abcdef0123456789abcdef gateway.log
jq 'select(.trace_id == "0123456789abcdef0123456789abcdef")' ~/.conduit/logs/llm-calls.jsonl
```

## Correlating with a client

`stream_start`, every `stream_delta` and `stream_end` carry `t_ms`: the
gateway's monotonic clock in milliseconds since it started, read as the
frame is handed to the connection's send buffer. A client that notes its
own monotonic time as each frame arrives can compare intervals:

- gateway interval between two frames = difference of their `t_ms`;
- client interval = difference of its own arrival times;
- client interval minus gateway interval = what the network and the
  client's own receive path added between those two frames.

Only differences mean anything: the two clocks have different origins,
and `t_ms` starts again when the gateway restarts. Mirrored frames carry
the same `t_ms` and `trace_id` as the starter's. A catch-up replays
`stream_start` with the time it was first sent, and a merged catch-up
`stream_delta` carries the `t_ms` of the last delta merged into it. The
fields are described in
docs/rich-client.md ("Trace id and frame times").

## Cost

Recording is a few atomic adds and no allocation. On the path of one
stream delta (`go test ./internal/gateway/ -run '^$' -bench
BenchmarkStreamDelta -benchmem`, an arm64 laptop):

| Path | ns/op | allocs/op |
|---|---|---|
| Encode and hand over, no instrumentation | 459 | 1 |
| The gateway's send path (type, two counters, depth sample) | 440 | 1 |
| The same with `t_ms` stamped and encoded | 510 | 1 |
| Instrumentation and stamp alone, no encoding | 50 | 0 |
| Hand-over alone | 21 | 0 |

The difference between the first two rows is within the noise of the
run; the stamp costs about 30 ns for the clock and the rest for encoding
13 more bytes. That is why there is no switch for any of it.

## Not built: OpenTelemetry

Spans and an OTLP exporter are deliberately not here: they would add a
dependency and a network destination. If they are wanted later, the
pieces line up:

- the trace id is already 16 random bytes, the size of a W3C trace id;
- the places that log `turn started`, `provider call`, `tool round` and
  `ws stream finished` are where spans would start and end, and the
  context already carries the id between them;
- the histograms map onto OTel histograms with explicit bounds, the
  label sets onto attributes;
- the exporter would be off by default behind its own config key, with
  its endpoint restricted to loopback unless the operator says otherwise.
