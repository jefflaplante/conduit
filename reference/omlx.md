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
  "thinking": { "effort": "high" }
}
```

Set `context_window` yourself. The built-in sizes are matched by lower-case
name prefix, so oMLX's model names and aliases usually miss them.

## Thinking between tool calls

A model thinks, calls a tool, gets the result and goes on. Conduit returns the
thinking with the call, in the form the server used (`reasoning_content`,
`reasoning`, Mistral's list of parts, or `<think>` text left at the start of the
answer, which is never shown), and the call's arguments exactly as the model wrote them. This
needs no setting and does not depend on the model: oMLX puts the text where the
model's own template expects it.

Without it, GLM's template writes an empty think block into the history. The
model then no longer sees why it made the call. The prompt also stops matching
oMLX's cached copy of the reply, so the call is read again; that part is small.

- Only the provider and model that produced the thinking get it back.
- It lasts for the turn. It is not stored, shown or sent in later turns.
- DeepSeek's own API wants the thinking of earlier turns too once tools were
  used. Conduit does not keep it, so that API may refuse a follow-up message.
- It counts toward the context window.
- `"thinking": { "send_back": false }` switches it off, for a server that
  rejects the field.

## Thinking control

oMLX ignores z.ai's `thinking` object. Conduit uses the fields below when
`base_url` is on this machine, the local network or a tailnet; set
`"style": "omlx"` for a server elsewhere (or `"zai"` for a local proxy to z.ai).

| Key | Sent as |
|-----|---------|
| `"type": "disabled"` | `chat_template_kwargs.enable_thinking: false` and `thinking_budget: 0` (GLM's template has no off switch; the zero budget closes the block at once) |
| `"type": "enabled"`, `"budget_tokens": N` | `enable_thinking: true`, `thinking_budget: N`, and `max_tokens` raised by N |
| `"effort"` | `reasoning_effort`; GLM takes `low` and `high`, anything else means `max` |

Leave `type` out to keep the model's setting in oMLX.

## Embeddings

oMLX serves embedding models at `/v1/embeddings`, which Conduit's vector search
can use: see [docs/vecgo-setup.md](../docs/vecgo-setup.md). Conduit puts the
query instruction of Qwen3-Embedding and Harrier into the text itself, so no
oMLX setting is needed for it.
