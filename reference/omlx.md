# oMLX (self-hosted models)

[oMLX](https://github.com/jundot/omlx) serves MLX models on a Mac over an
OpenAI-compatible API. Checked against oMLX 0.8.9.

```json
{
  "name": "omlx",
  "type": "openai",
  "base_url": "http://studio.local:8000/v1",
  "api_key": "${OMLX_API_KEY}",
  "model": "GLM-5.3-Flash-oQ4e-mtp",
  "context_window": 200000,
  "timeout_seconds": 600,
  "thinking": { "style": "omlx", "effort": "high" }
}
```

Set `context_window` yourself. The built-in sizes are matched by lower-case
name prefix, so oMLX's model names and aliases usually miss them.

## Thinking between tool calls

A model thinks, calls a tool, gets the result and goes on. Conduit returns the
thinking with the call, in the field the server used (`reasoning_content` or
`reasoning`), and the call's arguments exactly as the model wrote them. This
needs no setting and does not depend on the model: oMLX puts the text where the
model's own template expects it.

Without it, GLM's template writes an empty think block into the history. The
model then no longer sees why it made the call. The prompt also stops matching
oMLX's cached copy of the reply, so the call is read again; that part is small.

- Only the provider that produced the thinking gets it back.
- It lasts for the turn. It is not stored, shown or sent in later turns.
- It counts toward the context window.
- `"thinking": { "send_back": false }` switches it off, for a server that
  rejects the field.

## Thinking control

oMLX ignores z.ai's `thinking` object, so set `"style": "omlx"`:

| Key | Sent as |
|-----|---------|
| `"type": "disabled"` | `chat_template_kwargs.enable_thinking: false` and `thinking_budget: 0` (GLM's template has no off switch; the zero budget closes the block at once) |
| `"type": "enabled"`, `"budget_tokens": N` | `enable_thinking: true`, `thinking_budget: N`, and `max_tokens` raised by N |
| `"effort"` | `reasoning_effort`; GLM takes `low` and `high`, anything else means `max` |

Leave `type` out to keep the model's setting in oMLX.
