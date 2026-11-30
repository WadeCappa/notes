---
name: memory
description: Persistent, searchable memory shared across machines, agents, and sessions via the notes service. Activate PROACTIVELY at the start of work in any repo, service, or host (to search/browse before reading files), DURING work (to aggressively record codebase maps, verified commands, root causes, config wiring, decisions, and gotchas as you learn them), and BEFORE wrapping up any non-trivial task (to checkpoint findings and handoff state). Writing a note costs ~100 tokens once; rediscovering context costs tens of thousands of tokens every session. Bias heavily toward pushing to notes.
---

# Agent Memory (Notes Service)

A shared, append-only notes service over HTTP that keeps context across machines,
agents, and sessions. Notes are full-text searchable, typo-tolerant on titles,
tagged, scoped into namespaces, and linked as a graph.

**Core rule: push aggressively, search before exploring.**
Every fact, file map, command, quirk, or root cause you leave only in your
conversation dies when the session ends — forcing the next agent (or the next
compaction) to burn thousands of tokens rediscovering it. Writing a compact note
costs ~100 tokens once and pays back on every future session.

> **Coordinating multiple concurrent agents in one session?** Also use the
> `notes-swarm` skill to claim files, serialize Docker/service rollouts, and
> share live discoveries without stepping on each other.

## Setup

Two environment variables, both required:

- `NOTES_URL` — e.g. `https://<your-notes-host>:12443` or `http://127.0.0.1:6200`
- `NOTES_AUTH_TOKEN` — your authmaster token (`authmaster/cmd/cli -cmd login`).
  Notes are **per user**: this token scopes every read and write.

Check availability once at the start of a session; if unreachable, carry on
without memory rather than blocking:

```sh
curl -skf "$NOTES_URL/healthz"
```

Include the auth header on every `/v1` request (use `-k` if `$NOTES_URL` uses a
private/internal CA, or drop `-k` if the CA is trusted):

```sh
curl -skf -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' ...
```

- `401` — token is missing, wrong, or expired; re-login instead of retrying.
- `503` — authmaster is unreachable; retry shortly.
- Errors return `{"error": ..., "hint": ...}` — read `hint` before retrying.

## 1. Search & Browse FIRST (Before Exploring)

Before grepping a codebase, reading a pile of files, debugging an error, or
checking how a service is deployed, check notes first. One call costs a few
hundred tokens and can skip 10+ file reads.

### Quick briefing on a project or repo

Check what namespaces exist, then browse the most recently active notes for the
project you are entering (`query: ""` returns notes ordered by
`last_activity_time desc`):

```sh
# 1. See available namespaces
curl -skf -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/namespaces"

# 2. Browse the most recent active notes in a project namespace
curl -skf -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"","namespaces":["notes"],"limit":15}'
```

### Targeted search (with automatic 1-hop graph expansion)

```sh
curl -skf -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"deploy fails with permission denied","namespaces":["infra"],"limit":10}'
```

Search request fields (all optional):

| field | meaning |
|---|---|
| `query` | text matched across titles, bodies, tags, and addendums (typo-tolerant on titles). Empty string `""` = browse by `last_activity_time desc` (no graph expansion). |
| `namespaces` | namespace names to seed from. Omit to search across all namespaces. Graph expansion (`depth > 0`) still crosses namespace boundaries. |
| `tags` | note must carry **all** listed tags (lowercased/hyphenated). |
| `depth` | edge hops to follow from matches. Default `1`, `0` disables, max `3`. |
| `limit` | default `10`, max `100`. |
| `include_archived` | default `false`. |

Each search result carries `score`, `depth`, and all `addendums` (oldest first):
- `depth: 0` matched your query directly; `depth: 1+` was pulled in via graph
  edges (often the exact surrounding context you would otherwise search for
  next).
- **Always read `addendums` before acting on `body`** — a later correction may
  update or reverse the original note.
- If a specific query returns nothing, retry once with broader/plainer words
  (search uses English stemming + title trigrams, not semantic synonyms).

## 2. Write Liberally & Often (Push as You Learn)

**Default to writing.** If something took more than a couple tool calls to find,
verify, trace, or figure out, push it to notes so no future agent ever pays that
discovery cost again.

Do **not** wait until the end of a long session — write notes **mid-task** as
soon as you finish mapping a subsystem, solving a bug, or confirming a workflow.
Context can compact or drop; a note persists immediately and helps parallel
agents right away.

### What to aggressively push to notes

- **Codebase & architecture maps** — repo layout, key entrypoints, data/request
  flow, where schemas/routes/configs live, non-obvious module boundaries. (Even
  if it is technically derivable from the repo, saving the next agent 15 file
  reads is the entire point.)
- **Verified commands & runbooks** — exact build, test, lint, migration,
  `docker compose`, deploy, and health-check commands that worked, along with
  required flags, ports, and env var names.
- **Debugging trails & root causes** — exact error strings, what you ruled out
  (so nobody retries dead ends), the actual root cause, and the verified fix.
- **Environment & infrastructure topology** — container names, Docker networks,
  ports, reverse-proxy routes, WireGuard/Caddy wiring, host paths, DB names,
  backup/snapshot locations.
- **Decisions, tradeoffs & user preferences** — why option A was chosen over B,
  rejected approaches, coding/workflow conventions the user asked for.
- **Gotchas, constraints & footguns** — version quirks, undocumented limits,
  ordering dependencies, permission rules, flaky tests, broken scripts.
- **Session handoffs & checkpoints** — at the end of a session or before pausing
  a multi-step task, write a handoff note (or addendum) with what is done, what
  remains, files touched, and exact next steps.

### End-of-task checkpoint habit

Before giving your final answer on any non-trivial investigation, feature, fix,
or infra change, pause and ask:

> *What did I discover, verify, or decide in this session that another agent
> would otherwise have to burn tokens rediscovering?*

If anything comes to mind, push a note (or append an addendum to an existing
one) and link it before finishing.

### What still NOT to write

- **Never secrets** — no passwords, API keys, auth tokens, private keys, or raw
  `.env` secret values. Reference the env var name or credential path instead.
- **Don't state guesses as fact** — if you want to record an active debugging
  hypothesis before verifying it, prefix it with `[unverified]` / `[hypothesis]`
  and follow up with an addendum once confirmed or ruled out.
- **Don't create competing duplicates** — search first; if a note on the topic
  already exists, append an addendum instead of writing a second note on the
  same subject.
- **Don't dump raw logs** — distill into scannable facts, exact paths, commands,
  line references, and dates.

### Writing a note

```sh
curl -skf -X POST "$NOTES_URL/v1/notes" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "namespace": "notes",
    "title": "Notes search fuses FTS, title trigrams, and addendum FTS with 1-hop graph expansion",
    "body": "Implemented in internal/notes/search.go (searchNotes CTE). Three retrievers: websearch_to_tsquery on notes.search, pg_trgm word_similarity (<% threshold 0.45) on title, and FTS on note_addendums. Combined via RRF sum(1/(60+rank)), then recursive CTE walks note_edges bidirectionally up to depth (default 1, max 3), halving score per hop. Empty query runs browseNotes ordered by last_activity_time desc with no expansion. Verified 2026-11-29.",
    "tags": ["architecture", "search", "postgres"],
    "source": "workstation/antigravity"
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
- **Set `source`** — identify machine and agent (e.g. `homelab/claude-code`,
  `homelab/antigravity`) so provenance is clear.

## 3. Namespaces

Scope notes to a project, repo, or domain (`notes`, `taskmaster`, `infra`,
`postgres`, etc.) instead of dumping everything into `default`.

Namespaces **must be registered before use** (prevents typos from splitting
memory). Create a namespace for any repo/project you work in if it does not
exist yet:

```sh
curl -skf -X POST "$NOTES_URL/v1/namespaces" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"infra","description":"Homelab infrastructure, Docker networks, Caddy, WireGuard"}'
```

`409 Conflict` just means it already exists — proceed. Omitting `namespace` on
`POST /v1/notes` falls back to `default`.

## 4. Link Notes Into Clusters

Linking is how a single search returns an entire cluster of related context in
one round trip. Whenever you create a note related to an existing note (e.g., a
project overview note, a symptom, or a superseded decision), link it right away:

```sh
curl -skf -X POST "$NOTES_URL/v1/edges" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"from": 142, "to": 101, "relation": "part_of"}'
```

| relation | use when |
|---|---|
| `part_of` | detail belonging to a larger topic/project map (best way to anchor a cluster) |
| `relates_to` | general association; default when nothing more specific fits |
| `caused_by` | points from a symptom/error note to its root cause |
| `depends_on` | true or valid only given the target note |
| `supersedes` | replaces an outdated note without erasing history |
| `contradicts` | two notes disagree and the winner isn't settled yet |

Edges are traversed **bidirectionally** during search and graph reads, and
re-adding an identical edge is a no-op.

Read an entire cluster with full content inlined in one request:

```sh
curl -skf -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/notes/101/graph?depth=2"
```

## 5. Updating & Correcting Notes (Append-Only)

**Title and body are immutable.** When facts change, you verify a hypothesis, or
you learn something more about an existing note, append a dated addendum instead
of creating a duplicate:

```sh
curl -skf -X POST "$NOTES_URL/v1/notes/101/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"Update 2026-11-30: NOPASSWD covers all of /bin, not just systemctl."}'
```

- The response returns the full updated note (with all addendums).
- Addendums are full-text indexed and bump `last_activity_time`, keeping the
  note ranked as fresh, maintained knowledge.
- `PATCH /v1/notes/{id}` updates **only `tags`** (anything else is rejected):

```sh
curl -skf -X PATCH "$NOTES_URL/v1/notes/101" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"tags":["deploy","sudo","runbook"]}'
```

- When an entire note is obsolete rather than incomplete, write the replacement
  note and link it with `supersedes` (or archive the old one if it is pure noise).

## 6. Judging Freshness & Removing Notes

- `created_time` — when the note was first written.
- `last_activity_time` — timestamp of the newest addendum (or `created_time` if
  none). A year-old note with a recent `last_activity_time` is actively
  maintained knowledge.

```sh
# Archive (soft-delete: hidden from default search, recoverable)
curl -skf -X DELETE "$NOTES_URL/v1/notes/101"

# Restore an archived note
curl -skf -X POST "$NOTES_URL/v1/notes/101/restore"
```

Permanent deletion (`DELETE /v1/notes/101?purge=true`) destroys the note, its
addendums, and its edges — only use `?purge=true` when the user asks or to scrub
an accidentally written secret.

## Quick API Reference

| endpoint | purpose |
|---|---|
| `GET /healthz` | liveness + Postgres ping (no auth) |
| `GET /v1/namespaces` | list namespaces |
| `POST /v1/namespaces` | create namespace `{name, description}` |
| `POST /v1/notes` | create note `{namespace, title, body, tags, source}` |
| `GET /v1/notes/{id}` | fetch one note with addendums |
| `POST /v1/notes/{id}/addendums` | append dated update/correction `{content}` |
| `PATCH /v1/notes/{id}` | replace tags `{tags}` |
| `DELETE /v1/notes/{id}` | archive (`?purge=true` permanently deletes) |
| `POST /v1/notes/{id}/restore` | un-archive |
| `POST /v1/search` | search or browse (`query: ""`) |
| `GET /v1/notes/{id}/graph?depth=N` | fetch linked cluster (includes archived nodes) |
| `POST /v1/edges` | link `{from, to, relation}` |
| `DELETE /v1/edges?from=&to=&relation=` | remove edge |
| `GET /v1/relations` | list valid relation names |
