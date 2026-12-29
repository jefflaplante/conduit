# Performance metrics and turn tracing

The gateway measures its own hot paths and gives every turn a trace id.
Nothing here leaves the host: there is no exporter, no new dependency and
no configuration. The numbers are read from the two diagnostics endpoints
the gateway already had, and the trace id is read from the logs.

- `GET /prometheus`: Prometheus text format. Histograms are
  `<name>_bucket{le="..."}`, `<name>_sum`, `<name>_count`.
- `GET /metrics`: JSON. The same metrics are under `performance`, in a
  compact form: a counter is a number, a histogram is
  `{count, sum, mean, max, p50, p95, p99}` (see "Reading a histogram"), a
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
| Do calls wait for the model server? | `conduit_provider_queue_wait_seconds` (calls on a provider with a limit; 0 when a slot was free), `conduit_provider_queue_abandoned_total` (waits that ended without a slot) | `class` (`live`: a person waits, `background`: a job) |
| Is the time in tools? | `conduit_tool_round_duration_seconds` (all calls of one round), `conduit_tool_call_duration_seconds` (one call) | `outcome` |
| What does the gateway send and receive? | `conduit_ws_frames_sent_total`, `conduit_ws_frame_sent_bytes_total`, `conduit_ws_frames_received_total`, `conduit_ws_frame_received_bytes_total` | `type` |
| Are clients keeping up? | `conduit_ws_send_buffer_depth` (frames waiting, sampled at each enqueue; a full buffer is above the last bucket), `conduit_ws_dropped_deltas_total`, `conduit_ws_slow_client_closes_total` | none |
| How long does connecting take? | `conduit_ws_handshake_duration_seconds` (authentication, upgrade, first `gateway_info`) | `outcome` |
| What does mirroring a turn cost? | `conduit_live_mirror_recipients` (mirrors per frame), `conduit_live_mirror_frames_total`, `conduit_live_catchups_total`, `conduit_live_catchup_buffer_bytes` (largest per turn), `conduit_live_catchup_truncations_total` | none |
| How expensive is the thread list? | `conduit_thread_snapshot_build_seconds`, `conduit_thread_snapshot_threads` | `outcome` on the first |
| How expensive is a history page? | `conduit_thread_history_query_seconds`, `conduit_thread_history_rows`, `conduit_thread_history_bytes` | `outcome` on the first |
| What does the home device pusher cost? | `conduit_entity_push_tick_seconds`, `conduit_entity_push_frames_total`, `conduit_entity_push_bytes_total`, `conduit_entity_push_skipped_clients_total` (clients skipped because their buffer was over half full) | `kind` (`snapshot`, `delta`) on frames and bytes |
| What do devices upload to plugins (ingest and device tools)? | `conduit_plugin_ingest_total`, `conduit_plugin_ingest_bytes_total` (accepted bodies only) | `result` (`ok`, `invalid`, `not_allowed`, `too_large`, `rate_limited`, `plugin_failed`, `draining`) on the count |
| What do devices ask plugins? | `conduit_plugin_query_total` (a query the device abandoned is not counted) | `result` (the same values as `conduit_plugin_ingest_total`) |
| What do plugins read of each other? | `conduit_plugin_peer_total` | `peer_result`: ok, cached, not_allowed, not_found, timeout, too_large, failed |
| How long do pictures take? | `conduit_media_get_duration_seconds`, `conduit_media_get_bytes_total`, `conduit_camera_snapshot_duration_seconds` | `outcome` on the durations |
| Why does a camera show no picture? | `conduit_camera_snapshots_total` | `cause`: `ok`, `rate_limited`, `timeout`, `auth`, `offline`, `server_error`, `bad_picture`, `other`. One count per request to the camera system |

Is a slow history page the gateway or the path to the client? Compare the
client's own time for the page (request sent to page shown) with
`conduit_thread_history_query_seconds`, which is the store read alone, and
with `conduit_thread_history_bytes` and `conduit_thread_history_rows`,
which say how much was sent. A query mean of a fraction of a millisecond
under a client time of hundreds means the time is in the network or in
the client's queue, not in the gateway; large pages point at transfer and
decoding.

Where each is recorded: frames in `queueFrame` and the read loop
(`internal/gateway/ws_frames.go`, `ws_client.go`); the streamed reply in
the WebSocket turn sink (`ws_chat_sink_perf.go`); provider calls in the
router's `meterCall` (`internal/ai/route_call_perf.go`); tools in the
execution engine (`internal/tools/execution_perf.go`); the rest at the
handler that does the work. The turn metrics are those of the WebSocket
sink: a Telegram or cron turn shows up in the provider and tool metrics
only.

### Reading a histogram

A histogram counts observations into fixed buckets and keeps their exact
count, sum and largest value. In the JSON form:

- `count`, `sum`, `mean` (`sum / count`) and `max` are exact. Use `mean`,
  or `_sum / _count` on `/prometheus` (`rate()` of each for a window), when
  an average is wanted.
- `p50`, `p95` and `p99` are estimates: the bucket holding that rank is
  found and the value is interpolated in a straight line across it, as
  Prometheus' `histogram_quantile` does. The estimate is in the right
  bucket and can be off by up to that bucket's width. Four turns of
  9.99 s all fall in the 7.5 to 10 s bucket and read p50 8.75, p95 9.875.
- An estimate is never above `max`.
- Counts and sizes are whole numbers, so a bucket from `a` to `b` is read
  as holding `a+1` to `b`. The counts have a bucket for each of 0, 1, 2
  and 3, which makes those exact: pages of one row read p50 1.
- Observations above the last bucket read as the last bound; `max` and
  `mean` still show them.

`max` is since the gateway started and is not on `/prometheus`.

The buckets (upper bounds; durations in seconds):

| Metrics | Buckets |
|---|---|
| `ws_handshake_duration_seconds`, `thread_snapshot_build_seconds`, `thread_history_query_seconds`, `media_get_duration_seconds`, `camera_snapshot_duration_seconds` | 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10 |
| `ws_turn_first_delta_seconds`, `provider_ttft_seconds`, `provider_queue_wait_seconds`, `tool_call_duration_seconds`, `tool_round_duration_seconds` | 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300 |
| `ws_turn_duration_seconds`, `provider_call_duration_seconds` | 0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300, 600 |
| `entity_push_tick_seconds` | 0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5 |
| `ws_send_buffer_depth` | 0, 1, 2, 3, 4, 8, 16, 32, 64, 128, 192, 255 |
| `ws_turn_deltas` | 0, 1, 2, 3, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000 |
| `live_mirror_recipients` | 0, 1, 2, 3, 4, 5, 6, 8, 12, 16, 32 |
| `thread_history_rows`, `thread_snapshot_threads` | 0, 1, 2, 3, 4, 5, 10, 15, 20, 25, 50, 75, 100, 150, 200, 300, 500 |
| `thread_history_bytes`, `live_catchup_buffer_bytes` | 256, 1 KiB, 4 KiB, 16 KiB, 64 KiB, 128 KiB, 256 KiB, 512 KiB, 1 MiB, 2 MiB, 4 MiB |

### Labels

A label is one key with a fixed set of values, declared in
`internal/monitoring/perf_metrics.go`; a family is an array indexed by the
value, so a value outside the set cannot be recorded. Among them are
`outcome`, `kind`, `class`, and `type` (the protocol's frame types, plus `system`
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

Recording is a few atomic adds and no allocation; a histogram also
compares the value with its largest so far, and swaps it in when it is
larger. On the path of one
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
