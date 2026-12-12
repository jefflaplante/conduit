# Brain Source Provenance & Consolidation — Design Spec

**Date:** 2026-04-05
**Status:** Draft
**Author:** Jeff LaPlante + Claude

## Context

Brain LTM entries carry a `source` column (added in migration v1) and `source_hash` (migration v2), but the source ecosystem is incomplete:

- **No format convention** — Source values are ad-hoc strings (`"tool"`, `"skill:X"`, `"file:X"`, `"user:manual"`). No registry, no validation, no documentation of what prefixes mean.
- **No source-based querying** — `List()` only filters by key prefix. Agents can't ask "show me everything from MEMORY.md" or "all skill-produced entries."
- **Grooming is file-only** — REM grooming detects changes in `file:` sources via hash comparison but ignores all other source types. No staleness tracking.
- **Consolidation is a stub** — REM Phase 2 (promote, merge, decay) is unimplemented.

This spec closes all four gaps.

## 1. Source Format Convention

### Source Prefixes

Define known prefixes as Go constants in `internal/brain/source.go`:

| Prefix | Meaning | Example |
|--------|---------|---------|
| `file:` | Extracted from a file | `file:MEMORY.md#About Jeff` |
| `skill:` | Stored by a skill | `skill:brain-seed-memory` |
| `tool` | Default via Brain tool (no colon) | `tool` |
| `user:` | User-originated | `user:manual` |
| `llm:` | LLM-generated/inferred | `llm:generated` |
| `sub-agent:` | Stored by a sub-agent | `sub-agent:research` |

### Helpers

- `ParseSource(s string) (prefix, detail string)` — Splits on first `:`. Returns `("tool", "")` for bare `"tool"`, `("file", "MEMORY.md#L3")` for `"file:MEMORY.md#L3"`.
- `ValidateSource(s string) error` — Returns nil for known prefixes. Logs a warning for unknown prefixes but does not fail (backwards compatible).

### Backwards Compatibility

- Empty string and `NULL` continue to work (legacy entries).
- Unknown prefixes store successfully with a log warning.
- Tool handler default remains `"tool"`.

## 2. List Source Filter

### Interface Change

Add `sourcePrefix string` parameter to `BrainService.List`:

```go
List(ctx context.Context, prefix string, sourcePrefix string) ([]*BrainEntry, error)
```

Empty string means no filter. Simple string parameter avoids circular import issues that functional options would introduce (brain package can't import types package).

### Implementation

- LTM query adds `AND source LIKE ?` (with `sourcePrefix + "%"`) when non-empty.
- Working memory filtering adds `strings.HasPrefix(entry.Source, sourcePrefix)`.
- Tool handler extracts `source_prefix` from args and passes it directly.
- Tool `Parameters()` schema adds `source_prefix` field (optional, for `list` action).

### Files Modified

- `internal/tools/types/types.go` — Update `BrainService` interface
- `internal/brain/brain.go` — Update `List()` implementation
- `internal/tools/core/brain.go` — Update tool handler + parameters schema

## 3. Grooming Improvements

### Extend Beyond file: Sources

Remove `LIKE 'file:%'` filter in groom query. Group entries by source prefix and apply type-appropriate staleness detection:

| Source Prefix | Staleness Detection |
|---------------|-------------------|
| `file:` | Hash-based (existing logic) |
| `skill:` | Age-based (configurable threshold, default 30 days) |
| `user:` | Never stale (user-provided facts are authoritative) |
| `llm:` | Age-based (default 14 days — LLM inferences decay faster) |
| `sub-agent:` | Age-based (default 30 days) |
| `tool` / empty | Age-based (default 30 days) |

### Staleness Column

Migration v3:

```sql
ALTER TABLE brain_ltm ADD COLUMN stale INTEGER DEFAULT 0;
CREATE INDEX idx_brain_ltm_source ON brain_ltm(source);
CREATE INDEX idx_brain_ltm_source_hash ON brain_ltm(source_hash);
```

Add `Stale bool` field to `BrainEntry` struct (JSON: `"stale,omitempty"`).

When groom detects a change (file hash mismatch or age threshold exceeded), set `stale = 1`. Stale entries remain accessible but consumers can filter or deprioritize them.

### No LLM Re-extraction

Groom flags entries as stale but does not call AI providers. The agent can re-extract on next interaction when it encounters stale entries.

### Files Modified

- `internal/brain/migrations.go` — Add migration v3
- `internal/brain/rem/groom.go` — Extend to all source types, set stale flag
- `internal/brain/source.go` — Staleness threshold config per prefix
- `internal/tools/types/types.go` — Add `Stale` to `BrainEntry`
- `internal/brain/brain.go` — Include `stale` in all SELECT/SCAN queries

## 4. Consolidation Phase (REM Phase 2) — WM Promotion

Salience decay, boost, and duplicate merging are already implemented and tested in `rem/consolidate.go`. The only stub is `promoteHighSalienceEntries`, which currently no-ops because it can't access Brain's in-memory WM map.

### Fix: Add WM Entry Accessor to Brain

Add a `WorkingMemoryEntries(userID string) []*Entry` method to Brain that returns a snapshot of a user's WM entries. The REM cycle can then iterate, check salience thresholds, and call `Promote()` for qualifying entries.

### Implementation

- Add `WorkingMemoryEntries` method to `Brain` struct
- Add `WorkingMemoryEntries` to `BrainService` interface (as `WorkingMemoryEntries(ctx context.Context) []*BrainEntry`)
- Implement `promoteHighSalienceEntries` using this accessor
- Configurable threshold (reuse existing `ConsolidateThreshold` from config, default 0.6)

### Files Modified

- `internal/brain/brain.go` — Add `WorkingMemoryEntries` method
- `internal/tools/types/types.go` — Add to `BrainService` interface
- `internal/brain/rem/consolidate.go` — Implement `promoteHighSalienceEntries`

## 5. Test Plan

### Source Convention

- `ParseSource` correctly splits known and unknown prefixes
- `ValidateSource` returns nil for known, non-nil for unknown
- Store with each prefix type, verify Get returns correct source

### List Source Filter

- `List(ctx, "jeff.", WithSourcePrefix("file:"))` returns only file-sourced entries
- `List(ctx, "jeff.")` without option returns all entries (backwards compatible)
- Working memory entries also filtered by source prefix

### Grooming

- Groom detects file hash changes and sets `stale = 1`
- Groom detects age-based staleness for skill/llm/tool sources
- Groom skips `user:` sources (never stale)
- Stale flag appears in Get/Recall/List responses
- Dry run mode doesn't modify data

### Consolidation

- WM entries above threshold promoted to LTM
- Duplicate keys with identical values merged (higher salience kept)
- Salience decays for unaccessed entries
- Salience boosts for accessed entries
- Minimum salience floor respected
- Full REM cycle runs all phases in order without error

### Integration

- Full REM cycle with all phases: triage → consolidation → pruning → integration → grooming
- Existing tests continue to pass
- Migration v3 applies cleanly on existing databases

## Verification

```bash
# Run all brain tests
go test -v ./internal/brain/...

# Run REM-specific tests
go test -v ./internal/brain/rem/...

# Run tool handler tests
go test -v ./internal/tools/core/... -run TestBrain

# Run full test suite
make test
```
