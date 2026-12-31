# Search by meaning: setup

Conduit's vector search (`vecgo/`, `internal/vecgo/`) embeds the workspace's
`.md` files and lets MemorySearch and Find match by meaning next to the search
by words. It needs a server that runs an embedding model. How it works, every
key and troubleshooting: [reference/vecgo.md](../reference/vecgo.md).

## A server of your own that speaks OpenAI's API

oMLX, LM Studio, llama.cpp and others:

```json
{
  "vector": {
    "enabled": true,
    "embed_provider": "openai",
    "embed_dims": 2560,
    "openai": {
      "base_url": "http://127.0.0.1:8000/v1",
      "model": "Qwen3-Embedding-4B-4bit-DWQ",
      "api_key": "${EMBED_KEY}",
      "free": true
    }
  }
}
```

`embed_dims` is the length of the model's vectors; a wrong one is reported in
the log with the right number. Leave `api_key` out if the server asks for none;
`OPENAI_API_KEY` is never sent to it. `free` lets household members' search use
it, and only while its address is on this machine or a private network
(Tailscale included).

Pin the model on the server, so that it stays loaded. A search waits at most
10 seconds for the embedding of its query, then goes by words alone.

### Which model

Measured with oMLX 0.8.9 on an Apple silicon Mac: 250 queries over 2,000
documents each of SciFact (science) and FiQA (finance questions), nDCG@10,
higher is better, queries with the model's own instruction.

| Model | Vector length | SciFact | FiQA | Documents/s |
|---|---|---|---|---|
| Qwen3-Embedding-4B (4 bit DWQ) | 2560 | 0.841 | 0.824 | 15 |
| Harrier 0.6B | 1024 | 0.837 | 0.747 | 85-180 |
| EmbeddingGemma 2 (bf16) | 768 | 0.899 | 0.622 | 85-180 |
| Qwen3-Embedding-0.6B (8 bit) | 1024 | 0.776 | 0.749 | 85-180 |

A query takes under 10 ms with each of them. Qwen3-Embedding and Harrier want
an instruction in front of a query, which Conduit adds by the model's name
(`vector.query_prefix`). EmbeddingGemma wants its own; set it:
`"query_prefix": "task: search result | query: "`.

## Ollama

```bash
ollama pull nomic-embed-text
```

On the same machine nothing needs to be configured. On another one:

```json
{ "vector": { "enabled": true, "ollama": { "host": "http://gpu-server:11434", "model": "nomic-embed-text" } } }
```

## OpenAI

Set `OPENAI_API_KEY` and `"vector": { "enabled": true, "embed_provider": "openai" }`.
The text of the workspace's files is sent to OpenAI. Household members' search
stays by words.

## Check it

```bash
journalctl -u conduit | grep -i vec
```

- `vector search initialized provider=… dims=…`: on.
- `vecgo indexer: startup scan complete: 212 indexed, …`: the files are in.
- `the embedding server is not available, indexing waits for it`: see below.

`conduit top` shows the same under Services, "search".

## When the server is down

At the start or later, Conduit keeps going: searches use words alone, and the
server is asked again every 30 seconds. No restart is needed. A server named in
the config is never replaced by another one that happens to answer.

## Changing the model

Change the config and restart. Embeddings of different models cannot be
compared, so the index is emptied and every file is embedded again in the
background.
