# Onyx Ingestor

A small Go CLI that pulls content from external sources and ingests it into
[Onyx](https://www.onyx.app/) through the Onyx ingestion API. The first
supported source is **Confluence** (Cloud and Data Center); the CLI is
structured so additional sources can be added as new `sync <source>` commands.

## Quick start

```sh
make build          # produces bin/onyx-ingestor
bin/onyx-ingestor sync confluence --dry-run
```

## Usage

```text
onyx-ingestor sync confluence [--cql CQL] [--page-size N] [--max-pages N] [--dry-run]
                              [--incremental] [--state-file PATH] [--sync-lookback D]
onyx-ingestor version
```

Each run searches Confluence with [CQL](https://developer.atlassian.com/cloud/confluence/advanced-searching-using-cql/),
maps every page to an Onyx ingestion document (title, plain-text body,
deep link, last-modified timestamp), and pushes it to the configured Onyx
connector/credential pair. Search citations link back to the original
page: every section carries the page URL, and the same URL is also
indexed as the `confluence_url` metadata tag (alongside `confluence_id`).
Pages and attachments also carry a `space` tag with the Confluence space key
(e.g. `DOCS`), so multi-space runs can be filtered per space in Onyx. The tag is written
when a document is emitted, so unchanged pages skipped by `--incremental`
are not retagged: run one full (non-incremental) sync with no saved resume
cursor to backfill documents ingested before this tag existed.
Pages are pre-split into multiple `sections`:

- On Confluence Cloud, the **Atlas Document Format** (`body.atlas_doc_format`)
  JSON tree is preferred: sections split at heading nodes of level 1-2, with
  paragraphs, lists, tables, code blocks, and expands rendered as plain text.
- If ADF is missing (legacy pages or Data Center), the storage-format HTML
  splitter is used as a fallback (splits at h1/h2 tags).

Output is capped at 64 sections per page so Onyx indexes coherent chunks.

**Attachments**: after the page stream, the ingestor scans attachments
matching the same CQL scope (every `type=page` is rewritten to
`type=attachment`) and ingests each one as its own document, linked to its
parent page via `parent_page_id`/`parent_page_title` metadata. Attachments on
non-page containers (e.g. whiteboards, databases) carry `parent_id`,
`parent_title` and `parent_type` instead, so a non-page id is never presented
as a page id; blog posts keep `parent_page_*`. Files are
downloaded (capped at `CONFLUENCE_ATTACHMENT_MAX_BYTES`, default 25 MiB),
converted to text, and truncated at `CONFLUENCE_ATTACHMENT_MAX_CHARS`
(default 100k runes) before ingestion. Conversion is handled by
`internal/extract`: office formats (pdf, docx, pptx, xlsx, …) go through
the pure-Go [anymd](https://github.com/muthuishere/anymd) library, while
drawio diagrams and text-ish formats use small standard-library paths.
Images are deliberately skipped — without a vision model they carry no
text. Anything that cannot yield text (scanned PDFs, corrupt files,
oversize files, unsupported types) is logged and skipped; it never aborts
the run. Download errors are handled by kind: 404/410 (file gone) is
skipped; 401/403 aborts the run immediately; transport errors, 429 and 5xx
are retried with backoff and, if still failing, count against
`--max-failures` and block the incremental checkpoint so the file is
retried next run. `--max-pages` also caps the attachment search requests.
If the CQL has no `type=page` clause (e.g. `type in (page, blogpost)`),
attachments are skipped with a warning. Attachments of pages deleted in
Confluence are not removed from Onyx. Scoped API tokens additionally need
the `read:attachment:confluence` scope for downloads. Disable the whole stream
with `CONFLUENCE_ATTACHMENTS=off`, or narrow the allow-list with
`CONFLUENCE_ATTACHMENT_TYPES` (default: `pdf docx pptx xlsx csv md txt
log json yaml yml drawio`). The incremental cutoff applies to each
attachment's own version timestamp, so steady-state runs only download
what changed.

The run stops on the first **page** or exceeded failure budget and prints
stats (`seen`/`ingested`/`skipped`/`failed`) on exit.

## Incremental syncs

`--incremental` syncs only pages modified since the last **successful**
run, using a checkpoint file (`--state-file`, default
`.onyx-ingestor-state.json` in the working directory):

```sh
bin/onyx-ingestor sync confluence --incremental
```

How it works:

- The first run has no checkpoint and performs a full sync, then records
  the run start time. Later runs only stream pages whose
  `version.when` is newer than `last_sync - --sync-lookback` (default 2m;
  the overlap cheaply absorbs Confluence index lag and timestamp ties;
  unchanged pages are skipped by Onyx via `doc_updated_at` anyway).
- Filtering is exact and client-side: CQL is reordered to
  `(CQL) order by lastmodified desc` and pagination stops early once it
  passes the cutoff. Server-side CQL date literals are deliberately not
  used — Confluence parses them in an undocumented tenant/timezone, which
  would silently drop pages.
- Pagination follows the `_links.next` cursor verbatim. Atlassian's
  scoped-token gateway (`CONFLUENCE_AUTH_TYPE=scoped`) ignores the `start`
  offset in CQL search, so offsets are never computed client-side.
- Confluence API calls retry up to 5 times: `Retry-After` is honored on
  429, exponential backoff covers 5xx and transport errors, and on a
  server error the page size is halved (floor 5) before retrying.
- The checkpoint advances only when the whole run succeeds, so a failed
  page or network error triggers a larger (but still correct) re-scan next
  time. `--dry-run` never touches the checkpoint.
- Individual documents that fail to ingest (default budget: 10, tune with
  `--max-failures`, 0 disables) are logged and skipped without aborting
  the run; any failure leaves the checkpoint unchanged so the next
  incremental run re-scans them.
- Interruption resilience: the state file also holds a resume cursor
  refreshed after every fetched batch. A run cut short (crash, signal,
  API outage) continues from that cursor on the next invocation when the
  CQL and incremental window still match; a stale/rejected cursor falls
  back to a full rescan, and a clean completion clears the cursor.
  `--max-pages` runs are treated as intentionally truncated: the cursor
  survives so a follow-up run resumes, and no checkpoint advances.
- If your `--cql` already contains `ORDER BY`, ordering is left untouched
  and early stop is disabled (filtering still applies).

Daily cron example (adjust paths; `godotenv` loads `.env` from the
working directory, so `cd` first):

```cron
0 6 * * * cd /opt/onyx-ingestor && ./bin/onyx-ingestor sync confluence --incremental >> ingest.log 2>&1
```

For rotation keep the checkpoint next to the binary; on Kubernetes run the
same command as a CronJob with a `PersistentVolumeClaim` mounted at the
state-file path.

## Configuration

Configuration comes from environment variables — no secrets are stored
in the repository. If a `.env` file exists in the working directory it is
loaded automatically ([godotenv](https://github.com/joho/godotenv));
variables already set in the real environment take precedence.

| Variable               | Required | Description |
| ---------------------- | -------- | ----------- |
| `CONFLUENCE_BASE_URL`  | yes      | Confluence URL including context path, e.g. `https://example.atlassian.net/wiki` (Cloud) or `https://confluence.example.com` (Data Center). |
| `CONFLUENCE_AUTH_TYPE` | no       | `auto` (default), `basic`, `bearer`, or `scoped`. See "Confluence authentication" below. |
| `CONFLUENCE_CLOUD_ID`  | scoped   | Atlassian cloud ID; required when using a scoped API token. |
| `CONFLUENCE_USERNAME`  | basic    | Auth username (Cloud = account email). Required for basic auth. |
| `CONFLUENCE_TOKEN`     | yes      | Confluence classic API token, scoped API token, or Data Center PAT. |
| `CONFLUENCE_CQL`       | yes*     | CQL query selecting the pages to sync, e.g. `type=page AND space=ENG AND lastModified >= now("-7d")`. Overridden by `--cql`. |
| `ONYX_BASE_URL`        | yes      | Onyx server URL, e.g. `https://onyx.example.com`. |
| `ONYX_API_KEY`         | yes      | Onyx API key (sent as `Authorization: Bearer ...`). |
| `ONYX_CC_PAIR_ID`      | yes      | Integer ID of the Onyx connector/credential pair to ingest into. |
| `ONYX_INGESTION_PATH`  | no       | Ingestion endpoint path (default `/onyx-api/ingestion`). Set to your deployment's mount path when it differs, e.g. `/api/ingestion` behind the chart nginx (it only forwards `/api/*`). |
| `CONFLUENCE_ATTACHMENTS` | no     | `on` (default) or `off`: ingest file attachments as separate documents. |
| `CONFLUENCE_ATTACHMENT_TYPES` | no | CSV allow-list of extensions (default `pdf,docx,pptx,xlsx,csv,md,txt,log,json,yaml,yml,drawio`). |
| `CONFLUENCE_ATTACHMENT_MAX_BYTES` | no | Download cap per attachment in bytes (default `26214400` = 25 MiB). |
| `CONFLUENCE_ATTACHMENT_MAX_CHARS` | no | Converted-text cap per attachment in characters (default `100000`). |
| `HTTP_TIMEOUT`         | no       | HTTP timeout for Confluence fetches, as a Go duration (default `30s`). |
| `ONYX_HTTP_TIMEOUT`    | no       | HTTP timeout per ingestion POST (default `2m`); ingestion does server-side extraction/chunking/embedding and can be slow on a loaded Onyx. If `HTTP_TIMEOUT` is set explicitly and this is not, ingestion inherits `HTTP_TIMEOUT` (previous behavior). |

Copy `.env.example` to `.env` for a local template; `.env` is git-ignored
and picked up automatically, so `source .env` is not needed.

## Confluence authentication

Three auth modes are supported; `CONFLUENCE_AUTH_TYPE=auto` picks one from
the values you set:

| Mode     | `CONFLUENCE_AUTH_TYPE` | Credential setup | Requests go to |
| -------- | ---------------------- | ---------------- | -------------- |
| Classic API token | `basic`  | `CONFLUENCE_USERNAME` (account email) + `CONFLUENCE_TOKEN` | Site URL with HTTP basic auth |
| Data Center PAT   | `bearer` | `CONFLUENCE_TOKEN` only | Site URL with `Authorization: Bearer` |
| Scoped API token  | `scoped` | `CONFLUENCE_TOKEN` + `CONFLUENCE_CLOUD_ID` | Atlassian gateway `https://api.atlassian.com/ex/confluence/{cloudID}/...` with `Authorization: Bearer` |

Auto resolution: cloud ID set → `scoped`; username set → `basic`; otherwise
`bearer`. Set `CONFLUENCE_AUTH_TYPE` explicitly to force a mode. Only scoped
tokens need the cloud ID — find it via
`curl https://<site>.atlassian.net/_edge/tenant_info` (field `cloudId`).

## Onyx API notes

Documents are pushed to `POST <ONYX_BASE_URL>/onyx-api/ingestion` with a
payload of `{ "document": {...}, "cc_pair_id": N }`. This matches the Onyx
ingestion API; if your deployment reports an unexpected 404/422, verify the
endpoint path and schema against your Onyx version and adjust
`internal/onyx/client.go` accordingly (`TODO(onyx-ingestor)`).

## Layout

```text
cmd/onyx-ingestor/      CLI entry point; registers each `sync <source>` command
internal/config/        validated env-based configuration
internal/ingest/        source-agnostic pipeline: Source/Sink interfaces, stats, dry-run,
                        incremental sync checkpoints (state.go)
internal/onyx/          Onyx ingestion API client (implements ingest.Sink)
internal/confluence/
  client.go             Confluence REST client (CQL search, auth modes, pagination)
  source.go             ingest.Source implementation: CQL pagination + page mapping
  adf.go                Atlas Document Format (JSON) parsing, section splitting, text render
  attachments.go        attachment list -> trailing text section with download links
  sections.go           storage HTML -> section splitting at h1/h2 boundaries (fallback)
  html.go               rough storage-format HTML -> text converter (fallback)
```

## Adding a source

The pipeline is source-agnostic. Before designing a new ingestor, read
[DESIGN_GUIDANCE.md](DESIGN_GUIDANCE.md) — it covers sync modes, retries,
error handling, and mapping requirements learned from production. To add
e.g. Google Drive ingestion:

1. Create `internal/gdrive/` with a small API client (`client.go`)
   and a type implementing `ingest.Source` (`Stream(ctx, emit) error`) that
   fetches, maps to `onyx.Document`, and emits.
2. Add its env vars to `internal/config/config.go` (validate, never echo secrets).
3. Add a `case "gdrive":` branch in `cmd/onyx-ingestor/main.go` `runSync`
   that parses source-specific flags and builds the source.

`internal/ingest` stays untouched: it only knows the `Source`/`Sink`
interfaces, so stats, dry-run, cancellation, and error handling come for free.

## Development

```sh
make test   # go test -race ./...
make vet    # go vet ./...
make tidy   # go mod tidy -diff
make lint   # golangci-lint run (skipped if not installed)
make fmt    # go fmt ./...
make secrets # gitleaks scan of git-tracked content (.env never enters git)
make hooks  # enable .githooks/pre-commit (gitleaks on staged changes)
```

### Secret scanning

[gitleaks](https://github.com/gitleaks/gitleaks) guards the repo:

- `.gitleaks.toml` extends the default rules and allowlists the synthetic
  fixtures used in tests (e.g. `super-secret-token`).
- Run `make hooks` once after cloning to point `core.hooksPath` at
  `.githooks/`; the `pre-commit` hook then runs
  `gitleaks git --staged .` and blocks commits containing secrets
  (a missing gitleaks binary logs a warning and skips).
- `make secrets` scans the git history/staged content on demand. Because
  `.env` is git-ignored it is out of scope; do not allowlist it — if it is
  ever force-added, the scan will (and should) fail.

Never commit `.env` — it is git-ignored; `.env.example` is the committed
template and must only ever contain placeholders.

The module path is currently `onyx-ingestor`. Rename it to your Git host
path (e.g. `gitlab.example.com/aiops/onyx-ingestor`) before pushing, with a
single `sed` across `go.mod` and the `internal/` imports.

## Notes

- Dependencies are minimal: stdlib (`log/slog`, `net/http`, `flag`,
  `testing`) plus `github.com/joho/godotenv` for `.env` auto-loading.
- Confluence page bodies are converted to rough plain text
  (`internal/confluence/html.go`); swap in a full HTML converter if fidelity
  to Confluence storage format matters.
- TODO(onyx-ingestor): CI pipeline, container image, and deployment chart
  are intentionally not scaffolded yet.
