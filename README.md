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

A REST API with a skill, rather than MCP: MCP tool definitions occupy context in
every session whether they are used or not, while a skill costs nothing until it
is invoked and can carry the retrieval strategy (`skills/memory/SKILL.md`) that
MCP has nowhere to put. The handlers are transport-agnostic, so an MCP wrapper
over the same service is a small addition if another client ever needs one.

## Why Postgres and not Elasticsearch

At the scale of one person's notes — thousands to low millions of rows — Postgres
covers the whole feature set with one datastore, one backup, and one consistency
model:

| need | mechanism |
|---|---|
| keyword search | built-in `tsvector` + GIN, with title/body/tag weighting |
| typo tolerance | `pg_trgm` word similarity over titles |
| graph traversal | recursive CTE over `note_edges` |
| ranking | reciprocal rank fusion of the three retrievers |

Elasticsearch would bring better BM25 ranking and richer analyzers at the cost
of a JVM, a second backup story, and an index that can silently drift from the
source of truth. If `ts_rank_cd` ranking ever disappoints, ParadeDB's
`pg_search` provides real BM25 inside Postgres — an upgrade, not a rewrite.

## How search works

A query runs three retrievers over the caller's own notes, then fuses them:

1. **Full text** — `websearch_to_tsquery` against the generated `search` column.
   Titles outrank bodies outrank tags.
2. **Trigram** — `word_similarity` against titles, which catches typos and
   near-misses full-text search drops. Word similarity rather than whole-string
   similarity, so one wrong word in a longer title still matches.
3. **Addendum full text** — the same, over corrections, resolved to the parent
   note. Without it the newest thing known about a note would be unfindable,
   and append-only would quietly make the store worse rather than better.

Their scores are not on a comparable scale, so results are combined by
**reciprocal rank fusion** (`sum(1/(60+rank))`) rather than by adding scores.

The fused matches are then **seeds for graph expansion**: edges are followed
outward up to `depth` hops, halving the score per hop. This is where the token
saving comes from — one request returns the matching note *and* the cluster
around it, instead of the caller searching, reading, and searching again.

### Ordering is by when knowledge changed, not when a row did

Every note carries `created_time` and `last_activity_time` — the latter being
its newest addendum, or its creation if it has none. Browse and search tie-break
on `last_activity_time`, so a note written a year ago but corrected yesterday
ranks as yesterday's knowledge. `updated_time` exists but is never a sort key:
it moves when tags or the archive flag change, which says nothing about whether
the content is current.

Namespaces scope which notes a query may match directly, but deliberately do
**not** scope expansion, so an edge can surface a relevant note from another
project while ordinary results stay on-topic. The *user* boundary is not like
that: it scopes seeding, expansion and traversal alike, because it is a tenant
boundary rather than a relevance preference.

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
curl -sf http://127.0.0.1:6200/healthz
```

`schema.sql` deliberately does not `create database`, so it can be applied to a
database provisioned by someone else. It is applied as a superuser, because the
extensions need one; its last statement grants the database's owner the
privileges the service needs, so the login role can actually use the tables it
did not create.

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

There is no shared service token. Every `/v1` route carries a user's own
authmaster token:

```sh
curl -sf -H "Authorization: $NOTES_AUTH_TOKEN" http://127.0.0.1:6200/v1/namespaces
```

`Authorization: Bearer <token>` is accepted too, but the token is what gets
forwarded: authmaster looks its `tokens` rows up verbatim and stores no scheme.
The token is resolved to a user id once per request, in middleware, so a handler
cannot forget to scope its query. Failures are distinguished on purpose:

| situation | answer |
|---|---|
| no token, or one authmaster rejects as invalid or expired | `401` |
| authmaster unreachable, or its own database down | `503`, because the token was never actually checked |
| an id belonging to another user | `404`, the same as an id that never existed |

The last line is deliberate: a `403` would confirm that someone else's note id
is real. `GET /healthz` needs no credential at all, so a probe needs no secret.

Snapshot routes are different, and are covered below: they read every tenant at
once, so they sit behind an operator token instead.

## API

Everything under `/v1` acts only on the calling user's own notes.

| request | does |
|---|---|
| `GET /healthz` | liveness, including a Postgres ping. No auth. |
| `GET /v1/namespaces` | list namespaces |
| `POST /v1/namespaces` | `{name, description}` |
| `POST /v1/notes` | `{namespace, title, body, tags, source}` |
| `GET /v1/notes/{id}` | read one note, with its addendums |
| `POST /v1/notes/{id}/addendums` | `{content}` — append a correction |
| `PATCH /v1/notes/{id}` | `{tags}` only; title and body are immutable |
| `DELETE /v1/notes/{id}` | archive; `?purge=true` deletes permanently |
| `POST /v1/notes/{id}/restore` | un-archive |
| `POST /v1/search` | `{query, namespaces, tags, depth, limit, include_archived}` |
| `GET /v1/notes/{id}/graph?depth=N` | neighborhood with note content inlined |
| `POST /v1/edges` | `{from, to, relation}` |
| `DELETE /v1/edges?from=&to=&relation=` | remove an edge |
| `GET /v1/relations` | valid relation names |
| `POST /v1/snapshots` | snapshot now. **Operator token, not a user's** |
| `GET /v1/snapshots` | list snapshots on disk. **Operator token** |

Errors are `{"error": ..., "hint": ...}`, where `hint` says what to send
instead. Unknown JSON fields are rejected rather than ignored, so a misspelled
field is reported instead of silently dropped.

Namespaces must be registered before use. This follows the same reasoning as
taskmaster's categories: implicit creation means one typo produces a second,
near-identical namespace, and the memory store quietly splits in half. The one
exception is `default`, which is created for a user the first time they write a
note without naming a namespace.

### Design choices worth knowing

- **Title and body are immutable; tags are not.** Tags are retrieval metadata
  rather than a claim about the world, so re-tagging an old note to make it
  findable destroys nothing. Rewriting its body would, which is why that is
  append-only. `PATCH` therefore accepts only `tags`, and rejects anything else
  as an unknown field rather than ignoring it.
- **`purge=true` is the one escape from append-only**, kept for content that
  must genuinely be destroyed rather than corrected. It takes the note's
  addendums and edges with it.
- **`user_id` is denormalized onto `notes`.** It is derivable by joining through
  the namespace, but every filter, search and traversal needs it, so it is
  stored on the note and leads every index — the same shape as `tasks.user_id`
  in taskmaster.
- **There is no shared `default` namespace.** A namespace belongs to one tenant,
  so the fallback is created per user on first use rather than seeded once.
- **Cross-tenant ids are reported as missing, not forbidden.** A `403` would
  confirm the id exists, which is itself worth hiding.
- **Archiving, not deleting, is the default.** An agent pruning its own memory is
  more often a mistake than an intention, and a soft delete can be walked back.
- **Tags are lowercased, de-duplicated, and whitespace becomes `-`.** The tag
  index uses `array_to_tsvector`, which takes each tag as a verbatim lexeme with
  no case folding, so `Deploy` and `deploy` would otherwise be different tags.
- **Edges are traversed in both directions.** A note is just as relevant when
  something else points at it, so direction only matters to human readers.
- **`depth` defaults to 1.** Expansion is the point of the service, so it is on
  unless asked to be off.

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
  encourages agents to search first and aggressively push discoveries, maps,
  runbooks, and handoffs so future sessions do not burn tokens rediscovering
  them.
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
5. **Add a third retriever** to `searchNotes` in `internal/notes/search.go` —
   a `vec` CTE ranking by `embedding <=> $query_embedding` — and add it to the
   `fused` union. Reciprocal rank fusion needs no re-tuning to take a third
   input, which is why it was used instead of weighted score addition.

Nothing above changes the API or the stored notes, so this can wait until
keyword search actually proves insufficient.

## Layout

```
cmd/notes/              entrypoint, flags, wiring
internal/model/         id types and the relation enum
internal/auth/          resolving a token to an authmaster user id
internal/store/         postgres connection helper
internal/httpx/         JSON, status-carrying errors, auth and logging middleware
internal/namespaces/    namespace registry
internal/notes/         notes, addendums, and the search query
internal/graph/         edges and neighborhood traversal
internal/snapshot/      snapshot writing and restore
skills/memory/          cross-session agent memory skill
skills/notes-swarm/     multi-agent swarm coordination skill
schema.sql              applied to an existing database; see Running it
```
