# Vecgo (Semantic Vector Search)

Vecgo adds semantic search to Conduit's MemorySearch tool. While FTS5 finds exact keyword matches, vecgo finds conceptually related content — a search for "power setup" returns results mentioning "solar inverter" even without shared keywords.

## Quick Start (Batteries-Included)

If Ollama is running on localhost, vecgo enables automatically. No config changes needed.

```bash
# 1. Install Ollama (https://ollama.com). Review the script before piping it
#    to sh, or install Ollama from your package manager instead.
curl -fsSL https://ollama.com/install.sh | sh

# 2. Pull the embedding model
ollama pull nomic-embed-text

# 3. Start Conduit — vecgo auto-detects Ollama and enables itself
make run
```

That's it. The gateway probes `http://localhost:11434` at startup. If Ollama responds, vecgo enables with `nomic-embed-text` embeddings (768 dimensions). Workspace `.md` files are indexed automatically.

You'll see this in the startup logs:

```
INFO auto-detected Ollama at localhost host=http://localhost:11434 model=nomic-embed-text
INFO vector search initialized provider=ollama dims=768 path=gateway.vector.db
```

## How It Works

### Search Flow

MemorySearch uses **hybrid mode** by default when vecgo is available:

```
Query: "power setup"
  ├─ FTS5 (keyword): BM25 ranking over workspace .md files
  ├─ Vecgo (semantic): cosine similarity over embedding vectors
  └─ Reciprocal Rank Fusion: merges both lists, normalizes scores to 0-1
```

Results from both searches are deduplicated and merged using RRF. Items appearing in both keyword and semantic results get boosted scores.

The `Find` tool with `semantic: true` merges its document hits the same way, with the same weights. Messages and beads have no vector index, so with `semantic` the sources take turns by rank (best document, best message or issue, second document, ...): the documents always have nearest neighbours and would otherwise fill the list. Without `semantic` Find is a keyword search and orders by BM25 as before.

### What Gets Indexed

Vecgo indexes all `.md` files in the workspace directory at startup:

- `MEMORY.md` and `memory/*.md` files
- Any other `.md` files in the workspace

Not indexed: files listed in `.vectorignore` and `.conduit-quarantine/`.

Files are cut by the same code as for the keyword search (`fts.ChunkMarkdown`): at Markdown headings (never inside a code block), then at paragraphs, lines, sentences and words, so that no chunk is over `chunk_size`. Each chunk is embedded with all the headings above it in front (`# Notes > ## Pump`). A passage that both searches find is therefore known to be the same: it is one result, and its two ranks add up.

Tokens are estimated: one per word, or one per 10 bytes for text with few spaces. Chunks are embedded and stored in an HNSW (Hierarchical Navigable Small World) index backed by SQLite.

The index is incremental — files are SHA-256 hashed and only re-indexed when the content, `chunk_size` or the way files are cut (`chunkVersion` in internal/fts/chunker.go) changes. After such an upgrade every file is embedded once more in the background; the old entries stay searchable until theirs is replaced.

### Search Modes

The MemorySearch tool supports these modes via the `searchMode` parameter:

| Mode | Behavior |
|------|----------|
| `auto` (default) | Hybrid when vecgo available, FTS5 otherwise |
| `hybrid` | Both vector + FTS5 with RRF merge |
| `vector` | Semantic only |
| `fts5` | Keyword only |

### Score Filtering

The `minScore` parameter (default `0.3`) filters low-relevance results. With real embeddings:

- **0.5-0.85**: Strongly related content
- **0.3-0.5**: Tangentially related
- **< 0.3**: Noise (filtered by default)

### Hybrid Search Weights

By default, vector (semantic) results receive 1.5x weight compared to FTS5 (keyword) results in the Reciprocal Rank Fusion merge. This means:

- A document found **only** by vector search scores up to **0.60**
- A document found **only** by FTS5 scores up to **0.40**
- A document found by **both** scores up to **1.00**

To adjust the balance, set `fts_weight` and `vector_weight` in the `vector` config:

```json
{
  "vector": {
    "fts_weight": 1.0,
    "vector_weight": 2.0
  }
}
```

Equal weights (`1.0` / `1.0`) restore the original behavior where both search methods contribute equally.

## Auto-Detection Priority

When `embed_provider` is not set (or set to `"auto"`), the gateway resolves embedders in this order:

1. **`openai.base_url`**, then **`ollama.host`** in the config — that server, whether or not it answers now
2. **`OLLAMA_HOST` env var** — use that Ollama instance
3. **Ollama at localhost:11434** — probe with HTTP GET `/api/version`
4. **`OPENAI_API_KEY` env var** — use OpenAI `text-embedding-3-small`
5. **None available** — with `vector.enabled: true`, Ollama at localhost is asked until it answers; otherwise vecgo is disabled and MemorySearch uses FTS5 only

A server that is down at the start or goes away later is asked again every 30 seconds. Meanwhile MemorySearch uses FTS5 only; after a failed query, searches do not wait for the server for 30 seconds. The log has one line when it goes away and one when it is back.

Even without `vector.enabled: true` in config, the gateway will auto-enable vecgo if any embedder is detected. To force-disable vecgo, set `vector.enabled: false` explicitly.

## Configuration

### Zero-Config (Recommended)

Just run Ollama on localhost. No config.json changes needed.

### Explicit Ollama

```json
{
  "vector": {
    "enabled": true,
    "embed_provider": "ollama",
    "ollama": {
      "host": "http://gpu-server:11434",
      "model": "nomic-embed-text"
    }
  }
}
```

### Explicit OpenAI

```json
{
  "vector": {
    "enabled": true,
    "embed_provider": "openai",
    "openai": {
      "api_key": "${OPENAI_API_KEY}",
      "model": "text-embedding-3-small"
    }
  }
}
```

### Full Reference

```json
{
  "vector": {
    "enabled": true,
    "path": "",
    "chunk_size": 500,
    "embed_dims": 0,
    "embed_provider": "auto",
    "ollama": {
      "host": "http://localhost:11434",
      "model": "nomic-embed-text"
    },
    "fts_weight": 1.0,
    "vector_weight": 1.5,
    "openai": {
      "api_key": "${OPENAI_API_KEY}",
      "model": "text-embedding-3-small"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | auto | Explicit enable/disable. Omit to auto-detect |
| `path` | string | `""` | Vector DB path. Empty = derived from gateway DB (e.g., `gateway.vector.db`) |
| `chunk_size` | int | `500` | Max tokens per chunk. The keyword search always uses 500; with another value the two searches cut long sections differently and merge less exactly |
| `embed_dims` | int | `0` | Embedding dimensions. 0 = use embedder default (768 Ollama, 1536 OpenAI) |
| `embed_provider` | string | `"auto"` | `"auto"`, `"ollama"`, `"openai"` |
| `fts_weight` | float | `1.0` | RRF weight for FTS5 (keyword) results. Higher values boost keyword matches |
| `vector_weight` | float | `1.5` | RRF weight for vector (semantic) results. Higher values boost semantic matches |
| `ollama.host` | string | `$OLLAMA_HOST` or `http://localhost:11434` | Ollama API endpoint |
| `ollama.model` | string | `nomic-embed-text` | Ollama embedding model |
| `query_prefix` | string | by model | Text in front of a search query, for models trained with one. Known by name: Qwen3-Embedding and Harrier. `"none"` = nothing. Indexed texts never get one, so changing it needs no re-index |
| `openai.base_url` | string | — | An OpenAI-compatible server of your own ([setup](../docs/vecgo-setup.md)); needs `embed_dims` |
| `openai.api_key` | string | `$OPENAI_API_KEY` | OpenAI API key |
| `openai.model` | string | `text-embedding-3-small` | OpenAI embedding model |

## Supported Embedding Models

### Ollama (Local)

| Model | Dimensions | Notes |
|-------|-----------|-------|
| `nomic-embed-text` | 768 | Default. Good quality, fast. ~274MB |
| `mxbai-embed-large` | 1024 | Higher quality, slightly slower. ~670MB |
| `all-minilm` | 384 | Smallest/fastest. Lower quality. ~45MB |

Pull models with `ollama pull <model>`.

### OpenAI (Cloud)

| Model | Dimensions | Notes |
|-------|-----------|-------|
| `text-embedding-3-small` | 1536 | Default. Best cost/quality ratio |
| `text-embedding-3-large` | 3072 | Highest quality. 2x cost |

## Environment Variables

| Variable | Description |
|----------|-------------|
| `OLLAMA_HOST` | Ollama API endpoint (e.g., `http://gpu-server:11434`) |
| `OPENAI_API_KEY` | OpenAI API key for cloud embeddings |

## Storage

Vecgo stores its data in a separate SQLite database:

- **Path**: Derived from gateway DB (e.g., `gateway.db` -> `gateway.vector.db`)
- **Contents**: Document chunks, embedding vectors, HNSW graph state
- **Size**: Typically 5-50MB depending on workspace size and embedding dimensions

The vector DB is independent from the main gateway DB and search DB. Deleting it triggers a full re-index on next startup.

The file records which model made its embeddings. When that is not the configured one (or the file is from a version that did not store the chunks' text), it is emptied at the start and every file is embedded again in the background. A saved change writes only the chunks that changed, plus the graph (links only).

Going back to an older Conduit: delete the file first. The older version cannot read the graph and would leave search by meaning empty.

## Troubleshooting

### Vecgo not enabling

Check startup logs for:
- `vector search disabled: no embedding provider available` — nothing usable configured (an earlier line says what is missing)
- `the embedding server is not available, indexing waits for it` — the server does not answer; the line says why
- `failed to initialize vector search` — embedder found but service failed to start

Verify Ollama is running:
```bash
curl http://localhost:11434/api/version
```

Verify the embedding model is pulled:
```bash
ollama list | grep nomic-embed-text
```

### Poor search quality

- Check that files are being indexed: startup log shows `vector search initialized`
- Try `searchMode: "vector"` to see raw semantic results without FTS5 blending
- Lower `minScore` to `0.1` temporarily to see all results with their scores
- The `[vecgo] MemorySearch:` log line shows score distributions for calibration

### Switching embedding models

Change the config and restart. The index is emptied and filled again by itself (see Storage).

## See Also

- [Configuration Reference](configuration.md) — Full config reference
- [Brain & REM Sleep](brain.md) — Cognitive memory system
- [Advanced Features](advanced-features.md) — FTS5 search infrastructure
- [Tools Reference](tools-reference.md) — MemorySearch tool documentation
