---
name: memory
description: Persistent, searchable memory shared across machines, agents, and sessions via the notes service. Activate PROACTIVELY at the start of work in any repo, service, or host (to search/browse before reading files), DURING work (to aggressively record codebase maps, verified commands, root causes, config wiring, decisions, and gotchas as you learn them), and BEFORE wrapping up any non-trivial task (to checkpoint findings and handoff state). Writing a note costs ~100 tokens once; rediscovering context costs tens of thousands of tokens every session. Bias heavily toward pushing to notes.
---

# Agent Memory (Notes Service)

A shared, append-only notes service over HTTP and MCP that keeps context across
machines, agents, and sessions. Notes are full-text searchable (including
addendums and punctuation-split identifiers), typo-tolerant on titles, tagged,
scoped into namespaces, and linked as a graph.

**Core rule: push aggressively, search before exploring.**
Every fact, file map, command, quirk, or root cause you leave only in your
conversation dies when the session ends — forcing the next agent (or the next
compaction) to burn thousands of tokens rediscovering it. Writing a compact note
costs ~100 tokens once and pays back on every future session.

> **Coordinating multiple concurrent agents in one session?** Also use the
> `notes-swarm` skill to claim files, serialize Docker/service rollouts, and
> share live discoveries without stepping on each other.

## Setup: Prefer MCP Tools (REST `curl` Fallback)

When the **`notes` MCP tools** are available in your session, **prefer them
over shell `curl` calls**: zero shell/sandbox overhead, structured arguments,
and token-saving defaults (`view: "summary"` on `search_notes` and
`get_note_graph`).

### MCP Tool Quick Reference

| tool | key arguments & defaults | returns |
|---|---|---|
| `list_namespaces` | none | namespaces with `note_count`, `archived_count` |
| `create_namespace` | `name` (req), `description` | created namespace record |
| `search_notes` | `query`, `namespaces`, `exclude_namespaces`, `tags`, `depth`=`1` (0..3), `limit`=`15` (1..100), `view`=`"summary"` (`summary`\|`compact`\|`full`), `include_archived`=`false` | `{results: [...]}` |
| `get_note` | `note_id` (req) | full note with `addendums` |
| `get_notes_batch` | `note_ids` (req, 1..100) | `{notes: [...]}` (missing/other-tenant omitted) |
| `create_note` | `title` (req), `namespace` (default `"default"`), `body`, `tags`, `source` | `{note_id}` |
| `add_addendum` | `note_id` (req), `content` (req) | updated full note |
| `update_note_tags` | `note_id` (req), `tags` (req; `[]` clears) | updated full note |
| `archive_note` | `note_id` (req) | updated full note |
| `restore_note` | `note_id` (req) | updated full note |
| `link_notes` | `from`, `to`, `relation` (all req) | `{from, to, relation}` |
| `unlink_notes` | `from`, `to` (req), `relation` (default `"relates_to"`) | `{from, to, relation, unlinked: true}` |
| `get_note_graph` | `note_id` (req), `depth`=`1` (0..3), `view`=`"summary"` (`summary`\|`full`) | `{root, nodes, edges}` |
| `consolidate_note` | `old_note_ids` (req, 1..20), `title` (req), `body` (req), `namespace` (default `"default"`), `tags`, `source`, `archive_old`=`true` | `{note_id, superseded_ids, archived_ids}` |

### REST `curl` Fallback

If MCP tools are not configured, use `NOTES_URL` (e.g.
`https://<your-notes-host>` or `http://127.0.0.1:6200`) and
`NOTES_AUTH_TOKEN` (your auth token). Notes are **per user**:
this token scopes every read and write.

Check availability once at the start of a session; if unreachable, carry on
without memory rather than blocking (if your reverse proxy uses an internal CA,
trust the CA in your system store or set `CURL_CA_BUNDLE`):

```sh
curl -sS --fail-with-body --compressed "$NOTES_URL/healthz"
```

Always use `--fail-with-body --compressed` (never `-f`):
- `-f` silently swallows the server's `{"error", "hint"}` JSON body on 4xx/5xx.
- `--fail-with-body` prints the error and hint **and** still exits non-zero.
- `--compressed` transparently enables HTTP gzip (server compresses bodies ≥ 512 bytes).

Include the auth header on every `/v1` request:

```sh
curl -sS --fail-with-body --compressed \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' ...
```

- `401` — token is missing, wrong, or expired; re-login instead of retrying.
- `404` — missing ID or owned by another user (deliberately indistinguishable).
- `503` — authmaster is unreachable; retry shortly.
- Errors return `{"error": ..., "hint": ...}` — read `hint` before retrying.

## 1. Search & Browse FIRST (Progressive Disclosure)

Before grepping a codebase, reading a pile of files, debugging an error, or
checking how a service is deployed, check notes first. Always use
**progressive disclosure**:

1. **Scan cheaply with `view: "summary"`** (default in MCP `search_notes`;
   explicitly pass `"view":"summary"` in REST `POST /v1/search`). Review
   titles, `snippet`, `body_bytes`, `addendum_count`, `superseded_by`,
   `via_note_id`/`via_relation`, and `last_activity_time`.
2. **Hydrate only the 1–5 notes you need** in a single round trip with
   `get_notes_batch` (MCP) or `POST /v1/notes/batch` (REST, max 100 IDs).

### Quick briefing on a project or repo

Check namespaces (with active `note_count` and `archived_count`), browse the
most recently active notes in summary view (excluding noisy ephemeral namespaces
such as `scratch`), then batch-hydrate the ones that matter:

```sh
# 1. See available namespaces and note counts
curl -sS --fail-with-body --compressed \
  -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/namespaces"

# 2. Browse recent active notes in summary view (exclude noisy namespaces)
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"","namespaces":["notes"],"exclude_namespaces":["scratch"],"limit":15,"view":"summary"}'

# 3. Hydrate only the 1-5 relevant hits in one round trip
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes/batch" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"note_ids":[101,142]}'
```

### Targeted search (with automatic 1-hop graph expansion)

```sh
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"deploy fails with permission denied","exclude_namespaces":["scratch"],"limit":15,"view":"summary"}'
```

Search request fields (all optional):

| field | meaning |
|---|---|
| `query` | text matched across titles, bodies, tags, and addendums. Empty `""` browses by `last_activity_time desc` (no graph expansion). |
| `namespaces` | namespace names to seed from. Omit to search all namespaces. Graph expansion (`depth > 0`) still crosses namespace boundaries. Searching `"default"` before your first write gracefully returns `[]`. |
| `exclude_namespaces` | namespaces excluded from seeding, browse, graph expansion, and intermediate hops (e.g. `["scratch"]` for durable topic searches). Unknown names are silently ignored. |
| `tags` | note must carry **all** listed tags (lowercased/hyphenated). |
| `depth` | bidirectional edge hops from matches. Default `1`, `0` disables, max `3`. |
| `limit` | max results (`1..100`). Default `15` in MCP `search_notes`, `10` in REST `POST /v1/search`. |
| `view` | `"summary"` (default in MCP): metadata + `body_bytes`, `addendum_count`, `snippet` (no `body`/`addendums`). `"compact"`: full content for `depth: 0` direct hits, summary stubs for `depth >= 1` neighbors. `"full"` (default in REST for backward compatibility): full `body` and `addendums` on every result. |
| `include_archived` | default `false`. |

### How Search v2 behaves

- **Hybrid strict-AND + soft-OR FTS**: combines strict `websearch_to_tsquery`
  over `notes.search` (`1.0`), `pg_trgm` title `word_similarity` (`<%`
  threshold `0.45`, `1.0`), strict addendum FTS (`1.0`), plus soft-OR FTS over
  notes and addendums (`0.5`) using weighted reciprocal rank fusion
  (`sum(weight/(60+rnk))`). Plain multi-word exploratory queries (2–24 unique
  tokens) automatically get soft-OR recall; quotes, standalone uppercase `OR`,
  or leading `-word` negation disable soft-OR so explicit operators stay strict.
- **Identifier splitting**: `[./:_-]+` punctuation is split and indexed
  alongside originals across titles, bodies, and addendums — so searching
  `tls bundle` finds `app.tls.ca_bundle`, and searching `search`
  finds `internal/notes/search.go`.
- **`ts_headline` snippets**: in `summary` and `compact` (for `depth >= 1`)
  views, `snippet` (up to 600 chars, matches wrapped in `<<...>>`) is pulled
  from the matching body or best-matching addendum.
- **`supersedes` demotion**: notes pointed to by an active `supersedes` edge
  have their final score halved (`0.5x`) and carry `superseded_by: [<ids>]`,
  keeping history findable behind its replacement.
- **Cycle-safe graph expansion**: `depth: 0` matched directly; `depth: 1+` was
  pulled in via bidirectional edges (`score` halved per hop, never cycling),
  with `via_note_id` and `via_relation` showing why it surfaced.
- **Always read `addendums` before acting on `body`** — a later correction may
  update or reverse the original note.
- If a specific query still returns nothing, retry once with broader/plainer
  words (English stemming + title trigrams, not semantic synonyms).

## 2. Write Liberally & Often (Push as You Learn)

**Default to writing.** If something took more than a couple tool calls to find,
verify, trace, or figure out, push it to notes so no future agent ever pays that
discovery cost again.

Do **not** wait until the end of a long session — write notes **mid-task** as
soon as you finish mapping a subsystem, solving a bug, or confirming a workflow.
Context can compact or drop; a note persists immediately and helps parallel
agents right away.

### Anti-Duplication Rule

> **One fact, one authoritative note — NEVER copy across notes.**
> Do **not** duplicate the same fact, status update, or correction across 3–5
> notes' addendums. Record it **once** in the single authoritative note and link
> related notes with edges (`relates_to`, `part_of`, `supersedes`).

### What to aggressively push to notes

- **Codebase & architecture maps** — repo layout, key entrypoints, data/request
  flow, where schemas/routes/configs live, non-obvious module boundaries.
- **Verified commands & runbooks** — exact build, test, lint, migration,
  `docker compose`, deploy, and health-check commands with flags, ports, and env
  var names.
- **Debugging trails & root causes** — exact error strings, what you ruled out
  (so nobody retries dead ends), actual root cause, and verified fix.
- **Environment & infrastructure topology** — container names, Docker networks,
  ports, reverse-proxy/VPN routes, host paths, DB names,
  backup/snapshot locations.
- **Decisions, tradeoffs & user preferences** — why option A beat B, rejected
  approaches, conventions the user asked for.
- **Gotchas, constraints & footguns** — version quirks, undocumented limits,
  ordering dependencies, permission rules, flaky tests, broken scripts.
- **Session handoffs & checkpoints** — what is done, what remains, files
  touched, and exact next steps.

### End-of-task checkpoint habit

Before your final answer on any non-trivial task, pause and ask:

> *What did I discover, verify, or decide in this session that another agent
> would otherwise have to burn tokens rediscovering?*

If anything comes to mind, push a note (or append an addendum to the single
authoritative existing note) and link it before finishing.

### What still NOT to write

- **Never secrets** — no passwords, API keys, auth tokens, private keys, or raw
  `.env` secret values. Reference the env var name or credential path instead.
- **Don't state guesses as fact** — prefix unverified hypotheses with
  `[unverified]` / `[hypothesis]` and follow up with an addendum once resolved.
- **Don't create competing duplicates** — search first; update the existing
  note with an addendum instead of writing a second note on the same subject.
- **Don't dump raw logs** — distill into scannable facts, paths, commands, and
  dates.

### Writing a note

```sh
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "namespace": "notes",
    "title": "Notes search fuses strict/soft-OR FTS, title trigrams, and addendum FTS with graph expansion",
    "body": "Implemented in internal/notes/search.go (searchNotes CTE). Combines strict FTS (1.0), title pg_trgm word_similarity threshold 0.45 (1.0), strict addendum FTS (1.0), and soft-OR FTS over notes/addendums (0.5) via weighted RRF sum(weight/(60+rnk)). Punctuation [./:_-]+ is indexed split alongside originals. Active supersedes edges halve score (0.5x) and populate superseded_by.",
    "tags": ["architecture", "search", "postgres"],
    "source": "devbox/agent"
  }'
```

Guidelines for high-signal notes:
- **Title is the #1 retrieval lever** — write it as a specific, searchable claim
  (not a vague label like `"repo notes"`). Title trigrams and highest FTS weight
  both operate on the title.
- **Include concrete anchors in the body** — file paths, function/table names,
  commands, error strings, and a date (`Checked YYYY-MM-DD`).
- **Tag liberally for browsing** — tags are lowercased, trimmed, and hyphenated
  automatically (max 32 tags, max 64 bytes each). Useful tags: `architecture`,
  `runbook`, `gotcha`, `bugfix`, `decision`, `infra`, `handoff`, plus service or
  subsystem names.
- **Set `source`** — identify machine and agent (e.g. `<host>/<agent>`)
  so provenance is clear.

## 3. Namespaces

Scope notes to a project, repo, or domain (`notes`, `backend`, `infra`,
`postgres`, etc.) instead of dumping everything into `default`.

Namespaces **must be registered before use** (prevents typos from splitting
memory):

```sh
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/namespaces" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"infra","description":"Infrastructure, containers, networking, and reverse-proxy config"}'
```

`409 Conflict` just means it already exists — proceed. `list_namespaces` /
`GET /v1/namespaces` returns active `note_count` and `archived_count` for each
namespace. Omitting `namespace` on `create_note` / `POST /v1/notes` falls back
to `default` (created lazily on first write; searching `"default"` before first
write returns `[]`).

## 4. Link Notes Into Clusters

Linking lets one search return surrounding context in a single round trip.
Whenever you create a note related to an existing note, link it right away:

```sh
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/edges" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"from": 142, "to": 101, "relation": "part_of"}'
```

| relation | use when |
|---|---|
| `part_of` | detail belonging to a larger topic/project map (best way to anchor a cluster) |
| `relates_to` | general association; default when nothing more specific fits |
| `caused_by` | points from a symptom/error note to its root cause |
| `depends_on` | true or valid only given the target note |
| `supersedes` | replaces an outdated note (halves the old note's search score and sets `superseded_by`) |
| `contradicts` | two notes disagree and the winner isn't settled yet |

Edges are traversed **bidirectionally** during search and graph reads, and
re-adding an identical edge is a no-op.

### Inspecting a cluster (prefer summary view first)

Use `get_note_graph` (MCP default `view: "summary"`, `depth: 1`) or pass
`view=summary` on REST to inspect topology, `body_bytes`, and `addendum_count`
without pulling full bodies — then batch-hydrate only the nodes you need:

```sh
# Lightweight cluster map (no bodies/addendums)
curl -sS --fail-with-body --compressed \
  -H "Authorization: $NOTES_AUTH_TOKEN" \
  "$NOTES_URL/v1/notes/101/graph?depth=2&view=summary"

# Full content inlined (REST default when view is omitted)
curl -sS --fail-with-body --compressed \
  -H "Authorization: $NOTES_AUTH_TOKEN" \
  "$NOTES_URL/v1/notes/101/graph?depth=2&view=full"
```

## 5. Updating, Correcting & Consolidating Notes

**Title and body are immutable.** When facts change or you verify a hypothesis,
append a dated addendum to the **single authoritative note** instead of
creating a duplicate or copying the update across multiple notes:

```sh
curl -sS --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes/101/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"Update 2026-01-15: increased pgxpool MaxConns to 16 after benchmark testing."}'
```

- The response returns the full updated note (with all addendums).
- Addendums are full-text indexed (including identifier splitting) and bump
  `last_activity_time`.
- `update_note_tags` / `PATCH /v1/notes/{id}` updates **only `tags`** (anything
  else is rejected):

```sh
curl -sS --fail-with-body --compressed -X PATCH "$NOTES_URL/v1/notes/101" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"tags":["architecture","postgres","performance"]}'
```

### Consolidating bloated or fragmented notes

When a note accumulates too many addendums or several fragmented notes cover the
same topic, compact them into one clean note instead of letting context bloat:

- **MCP (preferred)**: call `consolidate_note` with `old_note_ids` (1–20 IDs),
  `namespace`, `title`, `body`, `tags`, `source`, and `archive_old` (default
  `true`). It verifies every old note exists and belongs to you before creating
  the replacement (so a bad ID never leaves an orphan), creates the new note,
  links `supersedes` from the new note to each old note, and soft-archives the
  old notes when `archive_old` is `true`.
- **REST equivalent**: `POST /v1/notes` (new note) → `POST /v1/edges`
  (`{"from": <new>, "to": <old>, "relation": "supersedes"}`) for each old note
  → `DELETE /v1/notes/<old>` to archive (or leave active if you want it kept
  visible at `0.5x` score with `superseded_by`).

## 6. Judging Freshness & Removing Notes

- `created_time` — when the note was first written.
- `last_activity_time` — timestamp of the newest addendum (or `created_time` if
  none). A year-old note with a recent `last_activity_time` is actively
  maintained knowledge.

```sh
# Archive (soft-delete: hidden from default search, recoverable)
curl -sS --fail-with-body --compressed -X DELETE \
  -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/notes/101"

# Restore an archived note
curl -sS --fail-with-body --compressed -X POST \
  -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/notes/101/restore"
```

Permanent deletion (`DELETE /v1/notes/101?purge=true`) destroys the note, its
addendums, and its edges — only use `?purge=true` when the user asks or to scrub
an accidentally written secret.

## Quick REST API Reference

| endpoint | purpose |
|---|---|
| `GET /healthz` | liveness + Postgres ping (no auth) |
| `GET /v1/namespaces` | list namespaces with `note_count` and `archived_count` |
| `POST /v1/namespaces` | create namespace `{name, description}` |
| `POST /v1/notes` | create note `{namespace, title, body, tags, source}` |
| `POST /v1/notes/batch` | fetch up to 100 full notes `{note_ids}` |
| `GET /v1/notes/{id}` | fetch one note with addendums |
| `POST /v1/notes/{id}/addendums` | append dated update/correction `{content}` |
| `PATCH /v1/notes/{id}` | replace tags `{tags}` |
| `DELETE /v1/notes/{id}` | archive (`?purge=true` permanently deletes) |
| `POST /v1/notes/{id}/restore` | un-archive |
| `POST /v1/search` | search or browse (`view`: `full` default \| `summary` \| `compact`; `exclude_namespaces`) |
| `GET /v1/notes/{id}/graph?depth=N&view=full\|summary` | fetch linked cluster (`view=full` default in REST; includes archived nodes) |
| `POST /v1/edges` | link `{from, to, relation}` |
| `DELETE /v1/edges?from=&to=&relation=` | remove edge (`relation` defaults to `relates_to`) |
| `GET /v1/relations` | list valid relation names |
| `POST /mcp` | stateless Streamable HTTP MCP endpoint (JSON-RPC 2.0, same auth) |
