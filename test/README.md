# Test files

```
test/
├── configs/        # scratch configs for manual runs (not tracked)
├── databases/      # scratch SQLite files for manual runs (not tracked)
├── fixtures/       # input files used by package tests (heartbeat)
├── integration/    # end-to-end tests; run by `go test ./...`
└── scripts/        # manual helpers (build tag `manual`)
```

## Running

```bash
make test          # every package, including test/integration
make test-race     # the same under the race detector (what CI runs)
go test -v -run TestName ./internal/<package>/...
```

Package tests create what they need under `t.TempDir()`; nothing here has
to exist first.

## Manual runs against a scratch gateway

Put a config in `test/configs/` and point its `database.path` at
`test/databases/`. Use a port other than the live one and never a real
token: this repository is public. Both directories are ignored by git
apart from their `.gitkeep`.
