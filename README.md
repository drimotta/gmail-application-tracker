# Application Tracker

A single-user, self-hosted job application tracker built with **Go**, **SQLite** (pure Go, no CGO), **Vue 3**, and **Tailwind CSS**.

Designed to deploy as a single static binary behind `nginx` over a Unix domain socket, with built-in constant-time HTTP Basic Authentication, optional **Gmail OAuth2 sync**, and an optional **vendor-independent LLM pass** for cross-thread deduplication and status extraction.

## Features

- **Single-Binary Deployment**: Embedded Vue 3 + Tailwind CSS single-page UI (`go:embed`) and pure-Go SQLite (`modernc.org/sqlite`) in WAL mode—cross-compiles cleanly with `CGO_ENABLED=0`.
- **Active Hunt & Historical Archive**: Filter active applications by status, language, ATS/channel, or free-text search, merge duplicate entries, and browse historical job-search periods.
- **Built-In HTTP Basic Auth**: Constant-time credential verification (`crypto/subtle.ConstantTimeCompare`) handled directly by the Go server, with `/health` left open for service probes.
- **Deterministic Gmail Sync**:
  - Normalizes 64-bit Gmail REST API hexadecimal thread IDs and Gmail Web UI `thread-f:<decimal>` URLs to a canonical key so threads never duplicate across imports and syncs.
  - Inspects `From`, `To`, `Reply-To`, and `Subject` across the entire thread while excluding the candidate's own configured/authenticated email addresses so outbound applications and replies are attributed to the target company rather than the sender.
- **Vendor-Independent LLM Reconciliation (Optional)**:
  - Pluggable `llm.Reconciler` interface using only the Go standard library (`net/http`).
  - Supports **OpenAI-compatible** endpoints (OpenAI, self-hosted **Ollama**, **vLLM**, **llama.cpp**, **OpenRouter**, **Groq**, **Mistral**, **DeepSeek**), **Anthropic**, and **Google Gemini**.
  - Matches follow-up threads (e.g. rejections, interview invites, or coding assessments arriving on a separate thread) to existing applications and extracts company, role, status, ATS, and notes.
- **External JSON Seeding**: Accepts `--seed <path>` or `SEED_FILE` to populate an empty database from an external, untracked JSON file at deploy/startup time.

## Quick Start

```bash
# Run with sample fictional seed data on http://localhost:8080
APP_AUTH_USER=demo APP_AUTH_PASS=secret \
  go run . --seed ./examples/seed.example.json
```

Run the test suite:

```bash
go test -v ./...
```

Cross-compile a static Linux binary (`amd64`):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o application-tracker .
```

## Configuration

All configuration is supplied via environment variables (and optional `--seed` CLI flag):

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | TCP port when `SOCKET_PATH` is unset |
| `SOCKET_PATH` | *(unset)* | Unix domain socket path (e.g. `/run/application-tracker/app.sock`); overrides `PORT` |
| `DB_PATH` | `./data/applications.db` | Path to the SQLite database file |
| `SEED_FILE` | *(unset)* | Path to an untracked JSON seed file loaded only when tables are empty |
| `APP_AUTH_USER` | `admin` | HTTP Basic Auth username |
| `APP_AUTH_PASS` | `changeme` | HTTP Basic Auth password |
| `USER_NAME` | *(unset)* | Candidate display name (excluded from company extraction on sent emails) |
| `USER_EMAILS` | *(unset)* | Comma-separated candidate email addresses |
| `APP_TZ_OFFSET_HOURS` | `0` | Integer UTC offset (in hours) for email date bucketing |
| `GOOGLE_CLIENT_ID` | *(unset)* | Google OAuth2 Client ID (`gmail.readonly` scope) |
| `GOOGLE_CLIENT_SECRET` | *(unset)* | Google OAuth2 Client Secret |
| `GOOGLE_REDIRECT_URL` | *(auto)* | OAuth2 callback URL (derived from request `Host` if omitted) |
| `GMAIL_SYNC_QUERY` | `label:job-hunt newer_than:60d` | Default Gmail search query used by `POST /api/gmail/sync` |
| `LLM_PROVIDER` | `openai` | `openai` (OpenAI / Ollama / OpenRouter / Groq / vLLM), `anthropic`, or `gemini` |
| `LLM_BASE_URL` | *(provider default)* | Custom endpoint URL (e.g. `http://127.0.0.1:11434/v1` for local Ollama) |
| `LLM_API_KEY` | *(unset)* | API key for hosted LLM providers (optional for local Ollama/vLLM) |
| `LLM_MODEL` | *(provider default)* | Model ID (e.g. `qwen2.5:14b`, `gpt-4o-mini`, `claude-3-5-haiku-latest`, `gemini-2.5-flash`) |

## Seed File Format

See [`examples/seed.example.json`](./examples/seed.example.json) for the JSON schema (`applications` and `history_events` arrays). Tables are seeded idempotently only when empty.

## License

Licensed under the [GNU Affero General Public License v3.0](./LICENSE) (`AGPL-3.0`).
