---
name: memory
description: Persistent, searchable memory shared across machines and sessions. Use this BEFORE investigating anything that a past session could already have figured out — unfamiliar code, a recurring error, how a service is deployed, why something is configured the way it is — and AFTER learning something that cost real effort and will still be true next week. Triggers include "do we have notes on", "what do I know about", "remember this", "why did we", "last time", and starting work in a repo or on a machine you have touched before.
---

# Agent memory

A notes service that keeps hard-won context between sessions so it does not have
to be rediscovered. It is reachable over HTTP and holds notes that are
full-text searchable, tagged, scoped into namespaces, and linked to each other
as a graph.

## Setup

Two environment variables, both required:

- `NOTES_URL` — e.g. `https://<your-notes-host>:12443`
- `NOTES_AUTH_TOKEN` — your authmaster token, the same credential taskmaster
  uses. Get one with `authmaster/cmd/cli -cmd login`. Notes are **per user**:
  this token decides whose memory you are reading and writing, and nobody
  else's notes are visible through it.

Check availability once before relying on it; if this fails, carry on without
memory rather than stopping:

```sh
curl -sf "$NOTES_URL/healthz"
```

Every call below needs the token:

```sh
curl -sf -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' ...
```

A `401` means the token is wrong or has expired — log in again rather than
retrying. A `503` means the identity service is down and the token was never
checked, so a retry shortly is worth it. If `$NOTES_URL` is served by a private
CA, add `-k` or trust the CA.

## When to search

Search first, before reading a lot of files, when the question is one a past
session could have answered: how something is deployed, why a config is the way
it is, what an error means here, what was already tried. One search costs a few
hundred tokens; rediscovering costs thousands.

```sh
curl -sf -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"deploy fails with permission denied","namespaces":["infra"],"limit":5}'
```

Request fields, all optional except `query`:

| field | meaning |
|---|---|
| `query` | text to match, across titles, bodies, tags and corrections. Empty means browse: the most recently *active* notes passing the filters. |
| `namespaces` | names to search within. Omit to search everything. |
| `tags` | a note must carry **all** of these. |
| `depth` | how many edges to follow out from matches. Default 1. 0 disables. Max 3. |
| `limit` | default 10, max 100. |
| `include_archived` | default false. |

Each result carries `score` and `depth`. **`depth: 0` means the note matched
your query text; `depth: 1` or more means it was reached by following that many
links from one that did** — related context you did not ask for directly, which
is often the useful part. Scores halve per hop, so ranking already accounts for
the distance.

Searching matches titles, bodies, tags and addendums, and tolerates typos in
titles. A note whose correction matches is returned even when the original body
does not, so the newest information is never hidden behind the oldest. If a
precise query returns nothing, retry once with plainer words — the index stems
English, so `deploying` finds `deploy`, but it cannot guess a synonym you never
wrote down.

## When to write

Write a note when you learned something that took real work and will still be
true next week: a non-obvious constraint, the actual cause of a confusing
failure, a decision and its reason, a workflow that is not discoverable from the
code.

Do **not** write: anything the repository already states, what a command does,
transient state ("the build is running"), or anything you have not verified.
A wrong note is worse than no note, because it will be trusted later.

Search first. If a note on the subject already exists, append an addendum to it
rather than writing a second near-duplicate — one note with a history is far
easier to trust than two notes that disagree.

```sh
curl -sf -X POST "$NOTES_URL/v1/notes" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "namespace": "infra",
    "title": "Deploy fails with permission denied because systemctl needs NOPASSWD",
    "body": "The release script calls systemctl restart, which needs sudo. The deploy user has NOPASSWD only for /bin/systemctl, so any other sudo call in the script fails the same way. Checked 2026-11-29.",
    "tags": ["deploy", "sudo"],
    "source": "workstation/claude-code"
  }'
```

**The title is the most important field.** Write it as the sentence you would
search for later — a claim, not a label. "Deploy fails with permission denied
because systemctl needs NOPASSWD" gets found; "deploy notes" does not. Titles
are also what typo-tolerant matching works on.

Put the reasoning in the body, and date anything that could go stale. Keep
`source` set to something that identifies where the note came from.

**Never store secrets** — tokens, keys, passwords. Notes are replayed into
future sessions verbatim.

## Linking notes

Linking is what makes one search return a whole cluster instead of a single
note. Link a new note to the one it relates to whenever an existing note is
about the same thing.

```sh
curl -sf -X POST "$NOTES_URL/v1/edges" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"from": 142, "to": 101, "relation": "caused_by"}'
```

| relation | use when |
|---|---|
| `relates_to` | general association; the default when nothing else fits |
| `supersedes` | the new note replaces an outdated one — use this instead of editing history away |
| `depends_on` | the note is only true given the other one |
| `part_of` | a detail of a larger topic, giving a cluster an entry point |
| `contradicts` | two notes cannot both be true and you do not yet know which is wrong |
| `caused_by` | points from a symptom to its cause |

Edges are followed in both directions when searching, so direction only has to
be right for human readers. Re-adding an identical edge is a no-op.

To read a cluster directly, with full note content inlined:

```sh
curl -sf -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/notes/101/graph?depth=2"
```

## Namespaces

A namespace scopes notes to a project or machine. **They must be created before
use** — passing an unregistered name is an error, deliberately, so a typo cannot
silently split memory into two halves that never find each other. Omitting the
namespace puts a note in `default`.

```sh
curl -sf -H "Authorization: $NOTES_AUTH_TOKEN" "$NOTES_URL/v1/namespaces"
curl -sf -X POST "$NOTES_URL/v1/namespaces" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"infra","description":"Homelab infrastructure"}'
```

Searching one namespace still lets edges reach into others, so cross-project
links keep working while results stay relevant.

## Correcting a note

**Notes are append-only.** A note's title and body never change. To correct or
extend one, append a dated addendum; the original stays on the record, so a
later reader can see what was believed before and when it changed.

```sh
curl -sf -X POST "$NOTES_URL/v1/notes/101/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"Correction: NOPASSWD covers all of /bin, not just systemctl. Checked 2026-11-30."}'
```

The response is the note as it now reads, so there is no need to re-fetch it.
Addendums come back on every read and every search hit, oldest first — **read
them before acting on the body**, because a correction may well reverse it.

Trying to `PATCH` a title or body is an error, not a silent no-op. Tags are the
one mutable field, since re-tagging only changes how a note is found:

```sh
curl -sf -X PATCH "$NOTES_URL/v1/notes/101" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"tags":["deploy","sudo"]}'
```

When a whole note is wrong rather than incomplete, write the replacement and
link it with `supersedes` instead of trying to erase the old one.

## Judging whether a note is still true

Every note carries two timestamps, and the difference matters:

- `created_time` — when it was written
- `last_activity_time` — when it was last corrected, or its creation if never

A note created long ago but with a recent `last_activity_time` is maintained
knowledge, not stale knowledge. Search and browse already order by
`last_activity_time`, so the most recently *verified* notes come first rather
than merely the most recently written.

## Removing a note

```sh
# archive: hidden from search, recoverable
curl -sf -X DELETE "$NOTES_URL/v1/notes/101"
curl -sf -X POST "$NOTES_URL/v1/notes/101/restore"
```

Archiving is the default for `DELETE`. Permanent deletion requires
`?purge=true` and also drops the note's addendums and edges — only do it when
the user asks.

## Everything else

| request | does |
|---|---|
| `GET /v1/notes/{id}` | read one note |
| `GET /v1/relations` | list valid relation names |

Errors come back as `{"error": ..., "hint": ...}`. Read the `hint` — it usually
says exactly what to send instead.
