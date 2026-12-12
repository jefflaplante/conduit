# Configuration Files

This directory contains configuration files for different purposes.

## Structure

```
configs/
├── container/
│   └── conduit.json            # Container image default (/etc/conduit/config.json)
├── examples/          # Template and example configurations
│   ├── config.example.json     # Full example config with comments
│   └── config-minimal.json     # Minimal working config
├── config-oauth-test.json     # OAuth testing configuration
├── config.skills.json        # Skills system configuration
├── config.telegram.json      # Telegram channel configuration
└── config.tools.json         # Tools-only configuration
```

## Active Configuration

The **active configuration** is `config.live.json` in the project root. This is what the running gateway uses.

## Usage

### Development
Copy from examples and modify:
```bash
cp configs/examples/config.example.json config.dev.json
# Edit config.dev.json for your needs
./bin/conduit server --config config.dev.json
```

### Component Testing
- `config.skills.json` - Test skills system in isolation
- `config.telegram.json` - Test Telegram integration only
- `config.tools.json` - Test tool execution without channels

## Container

`container/conduit.json` is baked into the image as `/etc/conduit/config.json`:
port 18789, `data_dir` and the database under the `/data` volume, workspace
and sandbox at `/workspace`, and the API key from `${ANTHROPIC_API_KEY}`. It
is named `conduit.json` because `.gitignore` ignores every `config.json`. See
DEPLOYMENT.md, "Container".

## Configuration Schema

See [CONFIG.md](../CONFIG.md) and [reference/configuration.md](../reference/configuration.md) for every option, and `internal/config/config.go` for the structure and validation rules.

## Checking and formatting a config

```bash
conduit --config /path/to/config.json config lint            # errors, unknown/deprecated/dead keys; changes nothing
conduit --config /path/to/config.json config lint --strict   # warnings fail too (CI)
conduit --config /path/to/config.json config fmt --check     # exit 1 when not in the canonical layout
conduit --config /path/to/config.json config fmt --write     # reformat in place, then `conduit config accept`
```

`lint` exits 1 on anything that stops the gateway loading the file (invalid JSON, a duplicate key, a wrong type, a validation error) and warns about keys that have no effect: unknown keys (ignored at load), deprecated keys, keys no code reads any more, and `${VAR}` references that are unset or sit in a key that is never expanded. Findings name the key and line, never the value. `fmt` changes whitespace only; because the gateway compares the file with its approved snapshot byte for byte, a reformatted file has to be approved again.
