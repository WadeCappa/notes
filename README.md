# notes

A memory service for agents. Notes are stored in Postgres, searched by text,
scoped into namespaces, and linked to each other as a graph, so that context
worked out in one session can be found again from another machine instead of
being rediscovered.

It is multi-tenant: every note, namespace and edge belongs to one user, and
callers are identified by [authmaster](https://github.com/WadeCappa/authmaster),
the same identity service taskmaster uses.

Notes are **append-only**. A note's title and body never change; a correction is
appended as a dated addendum, the same way a taskmaster task is never edited and
grows addendums instead. An agent reading a note therefore sees what was
believed when it was written *and* every revision since, which is usually the
information it needs to decide whether to trust it.

The service exposes **both** a REST API (paired with skills in `skills/`) and a
stateless Streamable HTTP **MCP server** at `POST /mcp`. Clients that prefer
zero upfront tool-schema overhead can use the REST API with
`skills/memory/SKILL.md`; MCP-capable clients can connect directly to `/mcp`
and get summary-first defaults (`view: "summary"`) plus atomic note
consolidation (`consolidate_note`).

## Why Postgres and not Elasticsearch

At the scale of one person's notes — thousands to low millions of rows — Postgres
covers the whole feature set with one datastore, one backup, and one consistency
model:

| need | mechanism |
|---|---|
| keyword & identifier search | built-in `tsvector` + GIN, with title/body/tag weighting and punctuation splitting |
| typo tolerance | `pg_trgm` word similarity over titles |
| graph traversal | cycle-safe recursive CTE over `note_edges` |
| ranking | weighted reciprocal rank fusion across strict FTS, soft-OR FTS, trigrams, and addendums |

Elasticsearch would bring better BM25 ranking and richer analyzers at the cost
of a JVM, a second backup story, and an index that can silently drift from the
source of truth. If `ts_rank_cd` ranking ever disappoints, ParadeDB's
`pg_search` provides real BM25 inside Postgres — an upgrade, not a rewrite.

## How search works

A query runs five retrievers over the caller's own notes, then fuses them with
weighted **reciprocal rank fusion** (`sum(weight/(60+rnk))`):

1. **Strict full text** (weight `1.0`) — `websearch_to_tsquery` against
   `notes.search`. Titles (`A`) outrank bodies (`B`) outrank tags (`C`).
2. **Trigram** (weight `1.0`) — `word_similarity` (`<%`, threshold `0.45`)
   against titles, catching typos and near-misses that full-text search drops.
3. **Strict addendum full text** (weight `1.0`) — `websearch_to_tsquery` over
   `note_addendums.search`, resolved to the parent note so corrections stay
   findable.
4. **Soft-OR full text** (weight `0.5`) — OR-joined `websearch_to_tsquery` over
   `notes.search` for plain multi-word exploratory queries (2–24 unique
   alphanumeric tokens). Automatically disabled when the query uses quotes,
   standalone uppercase `OR`, or leading `-word` negation.
5. **Soft-OR addendum full text** (weight `0.5`) — the same partial-match
   fallback over `note_addendums.search`.

**Punctuation-split identifier indexing**: `notes.search` and
`note_addendums.search` index `regexp_replace(..., '[./:_-]+', ' ', 'g')`
alongside the original text, so dotted, slashed, colon-separated, or hyphenated
identifiers (like `security.pki.certificates` or `internal/notes/search.go`)
match individual English tokens as well as exact identifiers.

**Graph expansion, `supersedes` demotion, and progressive disclosure**:

- Fused matches seed a cycle-safe bidirectional walk over `note_edges` up to
  `depth` hops (default `1`, max `3`), halving `score` per hop and recording
  `via_note_id` and `via_relation`.
- If an active (unarchived) note has a `supersedes` edge pointing at another
  note, the superseded note's final score is halved (`0.5x`) and its result
  carries `superseded_by: [<ids>]` (also populated during `query: ""` browse).
- `view` controls payload size:
  - `"summary"` (MCP default) omits `body` and `addendums` and returns
    `body_bytes`, `addendum_count`, and a `ts_headline` `snippet` (up to 600
    chars, highlights marked `<<...>>`, choosing the matching body or best
    matching addendum).
  - `"compact"` returns full `body` + `addendums` for direct `depth: 0` hits
    and summary stubs for expanded `depth >= 1` neighbors.
  - `"full"` (REST default for backward compatibility) returns full `body` and
    `addendums` on every result.
- Both `seedable` and `owned_edges` CTEs are marked `NOT MATERIALIZED` so
  Postgres pushes GIN predicates directly into `note_search` and
  `note_title_trgm`. Partial indexes (`note_active_by_user`,
  `note_active_by_namespace`) speed up active browse queries.

### Ordering is by when knowledge changed, not when a row did

Every note carries `created_time` and `last_activity_time` — the latter being
its newest addendum, or its creation if it has none. Browse and search tie-break
on `last_activity_time`, so a note written a year ago but corrected yesterday
ranks as yesterday's knowledge. `updated_time` exists but is never a sort key:
it moves when tags or the archive flag change, which says nothing about whether
the content is current.

Include `namespaces` scope which notes may seed directly, but deliberately do
**not** scope expansion, so an edge can surface a relevant note from another
project while ordinary results stay on-topic. `exclude_namespaces` (e.g.
`["briefings"]`) applies everywhere — seeding, browse, expansion, and
intermediate hops — so `depth >= 2` walks cannot bridge through excluded or
archived notes. The *user* boundary always scopes seeding, expansion, and
traversal alike.

## Performance & plumbing

- **Shared `pgxpool` connection pool** (`internal/store/store.go`) — acquires
  and releases pooled connections across every data layer instead of opening a
  TCP connection per query. Defaults: `MaxConns=16`, `MinConns=2`,
  `MaxConnLifetime=30m`, `MaxConnIdleTime=5m`, `HealthCheckPeriod=1m` (explicit
  `pool_*` parameters in `NOTES_POSTGRES_URL` are respected).
- **60s SHA-256 auth token cache** (`internal/auth/auth.go`) — caches
  successful authmaster resolutions for 60 seconds (max 1024 entries) keyed by
  the SHA-256 digest of the bare token. Raw tokens and auth/transport errors are
  never cached. Expired entries are evicted first, then earliest expiry.
- **HTTP gzip compression** (`internal/httpx/gzip.go`) — `httpx.Compress` wraps
  the root handler, compresses responses of at least 512 bytes when the client
  accepts gzip using pooled `gzip.Writer`s, always sets `Vary: Accept-Encoding`,
  and bypasses `HEAD`, `text/event-stream`, already-encoded responses, and
  `101`/`204`/`304` statuses.

## Running it

This project does **not** ship its own database. Postgres is the shared instance
in `~/repos/postgres`, so the database here is provisioned once and then pointed
at:

```sh
# 1. give the service a role and database on the shared instance
cd ~/repos/postgres
./scripts/create-app-db.sh notes notes_db          # prints a connection URL

# 2. create the tables in it
docker compose exec -T postgres-central psql -U postgres -d notes_db < ~/repos/notes/schema.sql

# 3. point this service at it and start
cd ~/repos/notes
cp .env.example .env            # put the connection URL in NOTES_POSTGRES_URL
mkdir -p snapshots              # create it yourself so you own it, not root
docker compose up --build -d
curl -sS --fail-with-body --compressed http://127.0.0.1:6200/healthz
```

`schema.sql` deliberately does not `create database`, so it can be applied to a
database provisioned by someone else. It is applied as a superuser, because the
extensions need one; its last statement grants the database's owner the
privileges the service needs, so the login role can actually use the tables it
did not create.

### Upgrading / Migrations

For an existing Postgres 17 database created from an earlier `schema.sql`, apply
the idempotent migration `migrations/001_search_efficiency.sql` as a superuser:

```sh
cd ~/repos/postgres
docker compose exec -T postgres-central psql -U postgres -d notes_db < ~/repos/notes/migrations/001_search_efficiency.sql
```

It is safe to run repeatedly and safe inside a caller-managed transaction. It:
1. Rebuilds `notes.search` and `note_addendums.search` generated columns and GIN
   indexes with punctuation-split identifier indexing (`[./:_-]+`) if not
   already present.
2. Creates partial indexes `note_active_by_user` and `note_active_by_namespace`
   (`where archived_time is null`).
3. Re-applies database-owner grants.
4. Runs `analyze` on `notes`, `note_addendums`, and `note_edges`.

### Running it self-contained instead

For development, or to test without touching the shared instance, there is a
throwaway Postgres behind a compose profile:

```sh
docker compose --profile bundled-db up --build -d
```

That brings up a local database with its own credentials, initialised from
`schema.sql` by `postgres-dockerfile`. Leave `NOTES_POSTGRES_URL` unset and the
service falls back to it. The init scripts run only when the data volume is
empty, so after changing `schema.sql` recreate it with `docker compose --profile
bundled-db down -v`.

### Dependencies on other projects

authmaster must be reachable on the `homelab-internal` docker network, which
`compose.yaml` joins as an external network (`docker network create
homelab-internal`); that is how `authmaster:50051` and `postgres-central:5432`
resolve. Override the auth address with `--auth-hostname`, and add
`--auth-conn-secure` if that hop ever leaves the local bridge.

Postgres is **not** behind Caddy, and should not be: Caddy reverse-proxies HTTP,
while Postgres speaks its own binary protocol over TCP. Container-to-container
DNS on the shared network already routes it, with no extra hop to fail.

The service runs as `${NOTES_UID:-1000}:${NOTES_GID:-100}` so snapshot files
come out owned by you and can be copied elsewhere without sudo. If `id` shows
different numbers, set `NOTES_UID`/`NOTES_GID` in `.env`.

### Exposing it over WireGuard and TLS

`compose.yaml` binds to `127.0.0.1:6200`, so nothing reaches the service without
going through something else first. Here that something else is Caddy, which
publishes it on the WireGuard address:

```
https://<wireguard-ip>:12443 -> 127.0.0.1:6200
```

Caddy signs that endpoint with its own internal CA, so a client needs that CA
trusted — or `curl -k`, which is fine over a tunnel that is already
authenticated and encrypted.

Alternatively the service can serve HTTPS itself: uncomment the `./certs` mount
and the two `--tls-*` flags in `compose.yaml`. Both flags must be given
together.

## Authentication

There is no shared service token. Every `/v1` and `/mcp` route carries a user's
own authmaster token:

```sh
curl -sS --fail-with-body --compressed \
  -H "Authorization: $NOTES_AUTH_TOKEN" http://127.0.0.1:6200/v1/namespaces
```

`Authorization: Bearer <token>` is accepted too, but the token is what gets
forwarded: authmaster looks its `tokens` rows up verbatim and stores no scheme.
The token is resolved to a user id once per request in middleware (with a 60s
in-process SHA-256 cache for successful validations; errors are never cached).
Failures are distinguished on purpose:

| situation | answer |
|---|---|
| no token, or one authmaster rejects as invalid or expired | `401` |
| authmaster unreachable, or its own database down | `503`, because the token was never actually checked |
| an id belonging to another user | `404`, the same as an id that never existed |

The last line is deliberate: a `403` would confirm that someone else's note id
is real. `GET /healthz` needs no credential at all, so a probe needs no secret.

Snapshot routes are different, and are covered below: they read every tenant at
once, so they sit behind an operator token instead.

## REST API

Everything under `/v1` acts only on the calling user's own notes. Prefer
`curl --fail-with-body --compressed` over `curl -f` so 4xx/5xx `{"error", "hint"}`
bodies are printed instead of swallowed and gzip is negotiated automatically.

| request | does |
|---|---|
| `GET /healthz` | liveness, including a Postgres ping. No auth. |
| `GET /v1/namespaces` | list namespaces with `note_count` (active) and `archived_count` |
| `POST /v1/namespaces` | `{name, description}` → `201 {namespace_id, name}` (`409` if exists) |
| `POST /v1/notes` | `{namespace, title, body, tags, source}` → `201 {note_id}` |
| `POST /v1/notes/batch` | `{note_ids}` (1..100, deduplicated in first-seen order) → `{notes}` (missing/cross-tenant omitted) |
| `GET /v1/notes/{id}` | read one note, with its addendums |
| `POST /v1/notes/{id}/addendums` | `{content}` — append a correction, returns updated note |
| `PATCH /v1/notes/{id}` | `{tags}` only; title and body are immutable |
| `DELETE /v1/notes/{id}` | archive; `?purge=true` deletes permanently |
| `POST /v1/notes/{id}/restore` | un-archive |
| `POST /v1/search` | `{query, namespaces, exclude_namespaces, tags, depth, limit, include_archived, view}` |
| `GET /v1/notes/{id}/graph?depth=N&view=full\|summary` | cycle-safe neighborhood (`depth` 0..3, REST default `depth=1`, `view=full`) |
| `POST /v1/edges` | `{from, to, relation}` (`204`; idempotent) |
| `DELETE /v1/edges?from=&to=&relation=` | remove an edge (`relation` defaults to `relates_to`) |
| `GET /v1/relations` | valid relation names |
| `POST /mcp` | stateless Streamable HTTP MCP endpoint (see below) |
| `POST /v1/snapshots` | snapshot now. **Operator token, not a user's** |
| `GET /v1/snapshots` | list snapshots on disk. **Operator token** |

`POST /v1/search` defaults: `depth: 1`, `limit: 10`, `include_archived: false`,
`view: "full"`. Valid `view` values are `"full"`, `"summary"`, and `"compact"`.
Searching `"default"` before a user's first write gracefully returns
`{"results": []}` instead of `400`. Unknown names in `exclude_namespaces` are
silently ignored. Each result includes `addendum_count`, `body_bytes`, `score`,
`depth`, and optional `snippet`, `superseded_by`, `via_note_id`, and
`via_relation`.

`GET /v1/notes/{id}/graph` returns `{"root", "nodes", "edges"}`. With
`view=summary`, each node contains metadata, `addendum_count`, `body_bytes`, and
`depth` without transferring `body` or `addendums`.

Errors are `{"error": ..., "hint": ...}`, where `hint` says what to send
instead. Unknown JSON fields are rejected rather than ignored, so a misspelled
field is reported instead of silently dropped.

Namespaces must be registered before use (except `default`, created lazily on
first write without naming a namespace).

### Design choices worth knowing

- **Title and body are immutable; tags are not.** Tags are retrieval metadata
  rather than a claim about the world, so re-tagging destroys nothing.
  `PATCH /v1/notes/{id}` accepts only `tags`, and rejects anything else as an
  unknown field.
- **`purge=true` is the one escape from append-only**, removing the note, its
  addendums, and its edges.
- **`user_id` is denormalized onto `notes` and `note_addendums`** so every
  filter, search, and traversal leads with `user_id` inside the indexes.
- **There is no shared `default` namespace.** Each user's fallback is created
  lazily on first write, and searching `"default"` before then returns `[]`.
- **Cross-tenant ids are reported as missing (`404`), not forbidden (`403`).**
- **Archiving, not deleting, is the default.**
- **Tags are lowercased, de-duplicated, sorted, and whitespace becomes `-`.**
- **Edges are traversed in both directions** and prevented from cycling.
- **`depth` defaults to `1`** in both search and graph endpoints.

## MCP Server (`POST /mcp`)

The server exposes a stateless Streamable HTTP MCP endpoint (JSON-RPC 2.0) at
`POST /mcp`, mounted behind the same `Authorization` user-auth middleware as
`/v1`:

- `POST /mcp` — JSON-RPC 2.0 (`initialize`, `ping`, `tools/list`, `tools/call`).
  Supports protocol versions `2025-03-26` (default), `2025-06-18`, and
  `2024-11-05`. Notifications return `202 Accepted`; batches up to 100 items and
  bodies up to 4 MiB are accepted.
- `GET /mcp` — `405 Method Not Allowed` (`Allow: POST, DELETE`; no standalone
  SSE streams).
- `DELETE /mcp` — `204 No Content`.

### MCP tools (14)

| tool | key arguments & defaults | notes |
|---|---|---|
| `list_namespaces` | none | returns `{namespaces}` with `note_count`, `archived_count` |
| `create_namespace` | `name` (req), `description` | registers a namespace |
| `search_notes` | `query`, `namespaces`, `exclude_namespaces`, `tags`, `depth`=`1`, `limit`=`15`, `view`=`"summary"`, `include_archived`=`false` | summary-first default to minimize tokens |
| `get_note` | `note_id` (req) | full note with addendums |
| `get_notes_batch` | `note_ids` (req, 1..100) | hydrates multiple notes in one round trip |
| `create_note` | `title` (req), `namespace` (default `"default"`), `body`, `tags`, `source` | returns `{note_id}` |
| `add_addendum` | `note_id` (req), `content` (req) | appends dated correction, returns updated note |
| `update_note_tags` | `note_id` (req), `tags` (req; `[]` clears) | replaces tags, returns updated note |
| `archive_note` | `note_id` (req) | soft-archives note |
| `restore_note` | `note_id` (req) | restores archived note |
| `link_notes` | `from`, `to`, `relation` (all req) | creates directed edge |
| `unlink_notes` | `from`, `to` (req), `relation` (default `"relates_to"`) | removes directed edge |
| `get_note_graph` | `note_id` (req), `depth`=`1`, `view`=`"summary"` | cycle-safe cluster; summary-first default |
| `consolidate_note` | `old_note_ids` (req, 1..20), `title` (req), `body` (req), `namespace` (default `"default"`), `tags`, `source`, `archive_old`=`true` | verifies all `old_note_ids` exist and belong to caller before creating the replacement, links `supersedes`, and optionally archives old notes |

### Example `mcp_config.json`

```json
{
  "mcpServers": {
    "notes": {
      "url": "https://<your-notes-host>:12443/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

Replace `<your-notes-host>` with your notes host and `<token>` with your
authmaster token (or omit `Bearer ` — both formats are accepted). Never commit
real tokens into config files checked into git.

## Snapshots and restore

A snapshot covers the whole store — every tenant — which is why it is an
operator's job and not a user's. `POST`/`GET /v1/snapshots` require the token
from `--operator-token-file` or `$NOTES_OPERATOR_TOKEN`; with neither set those
two routes are not served at all, so a missing credential cannot leave them
open. The scheduled snapshots and `--restore` are not HTTP at all and so need
no token of either kind.

Snapshots are written to `./snapshots` every `--snapshot-interval` (default 6h),
keeping the newest `--snapshot-retain` (default 28). The directory is a bind
mount, so copying the files to another disk needs nothing from the container.
**Getting them off this machine is the part that is not automated** — that is the
job left to whatever runs outside this service.

Each snapshot is a `tar.gz` holding both representations:

```
manifest.json               schema version, counts, SHA-256 of each data file
data/namespaces.jsonl       exact copy, used by restore
data/notes.jsonl
data/edges.jsonl
data/addendums.jsonl
markdown/user-<id>/<namespace>/<id>-<title>.md    human-readable
```

The Markdown tree is split by user first because namespace names are only unique
within a tenant; otherwise two people's `infra` notes would read as one project.

The Markdown tree exists so the notes stay readable with no working Postgres to
load them into; each file renders its note as a dated thread, body first and
then every addendum in order. They are produced in Go rather than by `pg_dump` so the image
can stay `FROM scratch` and the archive does not need a matching Postgres
version to open. All four tables are read in one repeatable-read transaction,
so an archive can never contain an edge or addendum whose note is missing.

To restore — this rewrites every tenant's notes at once, so it is CLI-only and
reachable with no HTTP credential at all, operator's included:

```sh
docker compose run --rm notes --restore /var/lib/notes/snapshots/notes-20261130T003627Z.tar.gz
```

It verifies the manifest checksums and schema version first, and refuses to run
against a non-empty store unless `--restore-replace` is also passed. Note ids,
timestamps, edges and addendums are restored verbatim — including
`last_activity_time`, so a restored note keeps its place in the recency ordering
instead of looking freshly written. The sequences are advanced past the restored
rows, and the search indexes rebuild themselves because they are generated
columns.

Tested end to end against the live deployment: truncating the store and
restoring brings back the notes, their addendums, the chronology, and search —
including finding a note by text that exists only in one of its corrections.

## Installing the skills

Two skills live in `skills/`:

- **`memory`** (`skills/memory/SKILL.md`) — cross-session persistent memory;
  encourages MCP-first progressive disclosure, anti-duplication, and
  aggressively pushing discoveries, maps, runbooks, and handoffs.
- **`notes-swarm`** (`skills/notes-swarm/SKILL.md`) — multi-agent coordination
  within a session using the `swarm` namespace for boards, race-safe file and
  rollout claims (lowest `note_id` wins), and live peer context sharing.

Claude Code and Antigravity use separate global discovery locations, so point
both at `skills/` in this checkout (single source of truth, no drift):

```sh
# 1. Claude Code (supports symlinked skill folders)
mkdir -p ~/.claude/skills
ln -sfn "$PWD/skills/memory" ~/.claude/skills/memory
ln -sfn "$PWD/skills/notes-swarm" ~/.claude/skills/notes-swarm

# 2. Antigravity (App, CLI, IDE — directory scans skip symlinks, so register
#    via the global discovery manifest with an absolute path)
mkdir -p ~/.gemini/config
cat > ~/.gemini/config/skills.json <<EOF
{
  "entries": [
    { "path": "$PWD/skills" }
  ]
}
EOF

# 3. Environment
export NOTES_URL=https://<your-notes-host>:12443
export NOTES_AUTH_TOKEN=...      # from authmaster: authmaster/cmd/cli -cmd login
```

## Adding semantic search later

The service ships with keyword search only. That is a real limit: searching
matches the words you wrote, so a query has to land near the original wording.
"Deploy script needs sudo" will not be found by searching "privilege escalation
in release tooling" — no shared words.

Embeddings fix that by turning each note into a vector positioned so that
similar *meaning* lands nearby, which makes a half-remembered query work.
Keyword search is meanwhile better at what agents search for most — identifiers,
paths, error strings, flag names — so the two are usually run together and
fused, which is exactly the shape the search code already has.

When it is worth adding:

1. **Pick a model.** Anthropic has no embeddings API. Options, roughly in order
   of how self-contained they are:
   - **Ollama on this server** (`bge-m3`, 1024-dim, or `nomic-embed-text`,
     768-dim) — no API key, no egress, no per-note cost. Note writes are rare
     so CPU inference is fine. The natural fit here given everything else is
     self-hosted.
   - **Voyage AI** (`voyage-3.5`) — Anthropic's recommended embedding partner,
     best retrieval quality, cheap at this volume, needs a key and network.
   - **OpenAI** `text-embedding-3-small` — same tradeoff, slightly weaker.
2. **Switch the Postgres image** to one carrying `pgvector` (`pgvector/pgvector:pg17`).
3. **Migrate**, matching the model's dimensions:

   ```sql
   create extension vector;
   alter table notes add column embedding vector(1024);
   create index note_embedding on notes using hnsw (embedding vector_cosine_ops);
   ```
4. **Embed on write** in `NoteData.CreateNote`/`UpdateNote`, and backfill
   existing rows once.
5. **Add another retriever** to `searchNotes` in `internal/notes/search.go` —
   a `vec` CTE ranking by `embedding <=> $query_embedding` — and add it to the
   `fused` union. Weighted reciprocal rank fusion takes an extra input with no
   re-tuning of the existing retrievers.

Nothing above changes the API or the stored notes, so this can wait until
keyword search actually proves insufficient.

## Layout

```
cmd/notes/              entrypoint, flags, wiring
internal/model/         id types and the relation enum
internal/auth/          authmaster lookup with 60s SHA-256 token cache
internal/store/         shared pgxpool connection pool
internal/httpx/         JSON, errors, auth, logging, and gzip middleware
internal/namespaces/    namespace registry (with counts and filter resolution)
internal/notes/         notes, batch fetch, addendums, and search v2
internal/graph/         edges and cycle-safe neighborhood traversal (full/summary)
internal/mcp/           stateless Streamable HTTP MCP server and adapter (14 tools)
internal/snapshot/      snapshot writing and restore
migrations/             idempotent live-DB SQL migrations (001_search_efficiency.sql)
skills/memory/          cross-session agent memory skill
skills/notes-swarm/     multi-agent swarm coordination skill
schema.sql              applied to a new database; see Running it
```
