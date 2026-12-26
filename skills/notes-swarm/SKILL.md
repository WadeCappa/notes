---
name: notes-swarm
description: Coordinate multiple concurrent agents (subagents, fanned-out workers, or parallel sessions) using the notes service as a shared coordination board and lock manager. Use when fanning out work across multiple agents in one session, whenever parallel agents share a repository, host, database, or Docker stack, or before editing shared files or running exclusive operations (rolling/restarting Docker containers or pods, DB migrations, builds, deploys, shared git commits) when other agents may be active. Pairs with the `memory` skill.
---

# Multi-Agent Swarm Coordination (via Notes Service)

Use the `notes` service to fan out work across multiple agents without
concurrent file clobbering, duplicate Docker/service rollouts, or redundant
exploration.

This skill complements **`memory`**:
- Use **`notes-swarm`** for live, in-session coordination: swarm boards, file
  claims, exclusive operation locks (Docker rollouts, migrations, deploys),
  task claiming, and peer handoffs.
- Use **`memory`** for durable knowledge that should outlive the swarm
  (architecture maps, root causes, verified commands, decisions).

## Prerequisites

Same environment as `memory`: `NOTES_URL` and `NOTES_AUTH_TOKEN`.

### Using MCP Tools (Preferred When Available)

When `notes` MCP tools are available in your session, prefer them over shell
`curl` calls — follow the **exact same 5-step lowest-`note_id`-wins claim
protocol**:

- `create_namespace` — ensure `swarm` exists (ignore an "already exists" error).
- `search_notes` — **pass `view: "full"` when verifying/inspecting active
  claims** (MCP defaults to `view: "summary"`, which omits `body` and
  `addendums`!). Use default `view: "summary"` for quick board/feed scans and
  hydrate hits with `get_notes_batch`.
- `create_note`, `add_addendum`, `archive_note`, `link_notes` — create boards
  and claims, heartbeat/yield/release, archive, and link `part_of` the board.
- `get_note_graph` — inspect the board graph (defaults to `view: "summary"`;
  pass `view: "full"` to read all claim/handoff bodies and addendums).

### REST `curl` Fallback

Always pass `--fail-with-body --compressed` (never `-f`): `--fail-with-body`
prints the server's `{"error", "hint"}` JSON body on 4xx/5xx while still exiting
non-zero, and `--compressed` enables HTTP gzip transparently.

```sh
curl -sk --fail-with-body --compressed "$NOTES_URL/healthz"
```

All swarm coordination lives in a dedicated **`swarm`** namespace so transient
claims do not clutter project memory. Ensure it exists once — if the command
exits non-zero printing HTTP `409 Conflict` / `"already exists"`, `swarm` is
already registered and you can proceed:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/namespaces" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"swarm","description":"Active multi-agent swarm boards, resource claims, and coordination"}'
```

## Core Concepts

| concept | convention |
|---|---|
| `swarm_id` | Short unique slug for this fan-out run, e.g. `s-20261129-auth` (keep under 32 chars; tag limit is 64 bytes). |
| `agent_id` | Unique name per agent, e.g. `lead`, `worker-api`, `worker-ui`, `claude-1`, `agy-2`. Set `"source": "<agent_id>"` on every note and prefix addendums with `[<agent_id>]`. |
| Active vs. released | **Unarchived note = active.** Archiving (`archive_note` / `DELETE /v1/notes/{id}`) immediately hides a claim from default search (`include_archived: false`) while preserving the audit trail. |
| Race tie-breaker | Postgres assigns `note_id` from a strict monotonic sequence. When two agents claim the same resource simultaneously, **the lowest active `note_id` wins deterministically.** |

## 1. Starting a Swarm (Lead / Coordinator)

Before spawning workers or fanning out tasks:

1. **Search project memory first** (using the `memory` skill) so the whole
   swarm starts with existing context instead of each worker rediscovering it.
2. **Create a Swarm Board note** in namespace `swarm`:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "namespace": "swarm",
    "title": "Swarm board: refactor search filters and roll notes container (s-20261129-search)",
    "body": "swarm_id: s-20261129-search\nrepo: /home/user/repos/notes\nlead: lead\nttl_minutes: 15\n\nWorkstreams:\n- [ ] task-query: update search SQL in internal/notes/search.go\n- [ ] task-tests: add search filter unit tests in internal/notes/\n- [ ] task-roll: rebuild and roll docker compose service notes (ONLY after code claims release)\n\nShared constraints:\n- Claim every file/dir before editing.\n- Only one agent rolls docker compose; do not roll concurrently.\n- Reference memory notes: #104, #112.",
    "tags": ["swarm", "board", "s-20261129-search", "repo-notes"],
    "source": "lead"
  }'
```

3. **Brief every worker** with:
   - Its unique `agent_id`
   - The `swarm_id` and `board_note_id`
   - Explicit instruction to follow `notes-swarm` (check → claim → verify →
     release) and push durable findings to project memory (`memory`).

## 2. Race-Safe Resource Claiming (Files, Rollouts, Tasks)

**Never edit a shared file, run a Docker/pod rollout, apply a DB migration, or
mutate shared git/deploy state without holding a verified claim.**

### What requires a claim

- **Files & directories** (`kind-file`): any file(s) or package folder you are
  about to edit. Claim the narrowest scope you actually need so peers stay
  unblocked.
- **Exclusive operations** (`kind-op`):
  - Rolling/restarting a Docker container, Compose stack, or k8s pod
    (`CLAIM: op docker-roll <service>`)
  - Applying database migrations (`CLAIM: op db-migrate <db>`)
  - Committing, rebasing, or switching branches in a shared git worktree
    (`CLAIM: op git-write <repo>`)
  - Restarting a systemd service, Caddy/proxy reload, or binding a shared port
- **Tasks / workstreams** (`kind-task`): claim a workstream from the board so
  two workers do not implement the same subtask.

### The 5-Step Claim Protocol

#### Step 1 — Check all active claims first

Fetch active (unarchived) claims for the swarm (and for the repo/service if
other independent sessions might be running on the same host). Use
`view: "full"` so you receive every claim's `body` and `addendums` (especially
important in MCP `search_notes`, which defaults to `"summary"`):

```sh
# Active claims in this swarm
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"","namespaces":["swarm"],"tags":["s-20261129-search","claim"],"limit":100,"view":"full"}'

# Also check cross-session claims on the same repo or service when relevant
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"","namespaces":["swarm"],"tags":["claim","repo-notes"],"limit":100,"view":"full"}'
```

Inspect **every** returned active claim (both `body` and `addendums`) for exact
or overlapping scope:
- File vs. parent directory (`internal/notes/` overlaps `internal/notes/search.go`)
- Service vs. stack (`docker-roll notes` overlaps `docker-roll compose-stack` or
  editing `compose.yaml`)
- Active file claims in a repo vs. `docker-roll` of that repo's container

If another agent already holds a non-stale overlapping claim:
- **STOP — do not edit or execute the operation.**
- Either pick a different unclaimed task/file, OR append a short coordination
  note on their claim (`add_addendum` / `POST /v1/notes/<holder_id>/addendums`,
  e.g. `"[worker-2] waiting on internal/notes/search.go to add filter case"`)
  and re-check after a short backoff (15–30s).

#### Step 2 — Create your claim note

File edit claim example:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "namespace": "swarm",
    "title": "CLAIM: file internal/notes/search.go",
    "body": "holder: worker-api\nkind: file\nscope: internal/notes/search.go\nintent: add tag filter optimization\nttl_minutes: 15",
    "tags": ["swarm", "claim", "s-20261129-search", "kind-file", "repo-notes"],
    "source": "worker-api"
  }'
```

Docker / pod rollout claim example:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "namespace": "swarm",
    "title": "CLAIM: op docker-roll notes",
    "body": "holder: worker-ops\nkind: op\nscope: docker compose up --build -d (notes)\nintent: rebuild and restart notes container with latest changes\nttl_minutes: 10",
    "tags": ["swarm", "claim", "s-20261129-search", "kind-op", "repo-notes", "svc-notes"],
    "source": "worker-ops"
  }'
```

Link the claim to the Swarm Board (`part_of`) so the board graph tracks it:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/edges" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"from": <claim_note_id>, "to": <board_note_id>, "relation": "part_of"}'
```

#### Step 3 — Verify immediately (Lowest `note_id` Wins!)

**Immediately** re-run the Step 1 active-claims query (`view: "full"`) after
creating your claim. If another agent raced you and created an overlapping claim
at the same time, both claims will appear in the result:

- **Your `note_id` is the lowest** among all active overlapping claims → **you
  won the lock.** Proceed with your edit or operation.
- **Another active overlapping claim has a lower `note_id`** → **you lost the
  race.** Do NOT touch the resource! Immediately append a yield addendum and
  archive your losing claim:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes/<my_claim_id>/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"[worker-api] Yielded to lower claim #<winner_id>."}'

curl -sk --fail-with-body --compressed -X DELETE "$NOTES_URL/v1/notes/<my_claim_id>" \
  -H "Authorization: $NOTES_AUTH_TOKEN"
```

#### Step 4 — Heartbeat on long tasks

If you hold a claim for more than ~5–8 minutes, append a brief progress
addendum. This refreshes `last_activity_time` so peers know you are still
active and see your progress:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes/<my_claim_id>/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"[worker-api] Heartbeat: edit done, running go test ./... (~2m left)."}'
```

#### Step 5 — Release immediately when done (Addendum + Archive)

The moment your edit or rollout completes (or if you abort), append the outcome
and archive the claim so blocked peers can proceed immediately:

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes/<my_claim_id>/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"[worker-api] RELEASED: updated search.go (lines 52-147), go test ./... green."}'

curl -sk --fail-with-body --compressed -X DELETE "$NOTES_URL/v1/notes/<my_claim_id>" \
  -H "Authorization: $NOTES_AUTH_TOKEN"
```

### Handling Stale / Abandoned Claims

If an active claim's `last_activity_time` is older than its `ttl_minutes`
(default 15 minutes):
1. Verify no live process is still actively mutating the resource (check
   `docker ps`, running builds, `git status`, or recent file mtimes).
2. Append a takeover addendum to the stale claim:
   `"[<agent_id>] Releasing stale claim (last_activity_time > TTL, verified idle)."`
3. Archive the stale claim (`archive_note` / `DELETE /v1/notes/<stale_id>`).
4. Acquire your own fresh claim through Steps 2–3 (lowest `note_id` still wins
   if two agents recover simultaneously).

## 3. Coordinating Rollouts & Exclusive Ops (Coalescing Pattern)

When multiple agents make changes that affect the same running service (e.g. a
Docker Compose service or Kubernetes pod):

1. **Check both `kind-op` and `kind-file` claims** before rolling a container.
   Do not rebuild a container while another worker holds an active `kind-file`
   claim in the same service (you would build half-edited code).
2. **If someone else is already rolling the service** (`CLAIM: op docker-roll <svc>`):
   - Do **not** kick off a second roll.
   - Append an addendum to their active rollout claim explaining whether your
     edit was already saved before their build started or will require a
     follow-up roll after they finish:
     `"[worker-2] Saved fix to server.go at 18:42Z; please note if build started before then so I know whether to re-roll after release."`
   - Wait for the holder to release + archive the claim, read their release
     addendum (which should state what commit/changes were built and whether
     health checks passed), and only claim a follow-up roll if needed.
3. **Prefer a single batched rollout** — when the Swarm Board has multiple
   code-editing workers, assign rolling/redeploying as a final workstream after
   all `kind-file` claims are released so the container rebuilds once instead
   of N times.

## 4. Live Context Sharing Between Swarm Agents

The biggest token waste in a swarm is five agents independently reading the
same files and hitting the same dead ends.

- **Check the swarm feed on start and before major steps** (use `view: "summary"`
  for quick scans and hydrate relevant IDs with `get_notes_batch` /
  `POST /v1/notes/batch`):

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/search" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"query":"","namespaces":["swarm"],"tags":["s-20261129-search"],"limit":50,"view":"summary"}'
```

- **Push discoveries immediately** — do not hold findings until your final
  report:
  - **Swarm-local handoffs, interface contracts, or blockers**: post in
    namespace `swarm` tagged `["swarm", "<swarm_id>", "finding"]` (or
    `"handoff"`, `"blocker"`) and link `part_of` the Swarm Board.
  - **Durable project knowledge** (architecture maps, root causes, commands,
    gotchas that matter beyond this session): write straight into the
    **project namespace** per the `memory` skill, and link it `relates_to` the
    Swarm Board so both live peers and future sessions see it.
- **Inspect the swarm graph** (including archived/completed claims and linked
  project notes) in one request — use `view=summary` (MCP default) to scan or
  `view=full` to inline every body and addendum:

```sh
curl -sk --fail-with-body --compressed \
  -H "Authorization: $NOTES_AUTH_TOKEN" \
  "$NOTES_URL/v1/notes/<board_note_id>/graph?depth=2&view=summary"
```

## 5. Swarm Teardown (Lead / Last Agent)

When the swarm's goal is complete:

1. **Verify no dangling active claims remain** (`tags: ["<swarm_id>", "claim"]`,
   `view: "full"`); release/archive any stragglers after confirming work finished.
2. **Promote durable learnings** — anything valuable that stayed only in
   `swarm` findings/addendums should be distilled into the project's regular
   namespace (following `memory`) so future sessions inherit it cleanly.
3. **Close and archive the Swarm Board** (and any remaining transient
   `handoff`/`blocker`/`finding` notes in `swarm`):

```sh
curl -sk --fail-with-body --compressed -X POST "$NOTES_URL/v1/notes/<board_note_id>/addendums" \
  -H "Authorization: $NOTES_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"content":"[lead] COMPLETE: all workstreams finished, notes container rolled and healthy. Durable notes written: #210, #211."}'

curl -sk --fail-with-body --compressed -X DELETE "$NOTES_URL/v1/notes/<board_note_id>" \
  -H "Authorization: $NOTES_AUTH_TOKEN"
```

Archiving keeps the `swarm` namespace clean for the next run while preserving
every board, claim, and timeline in history (`include_archived: true`).
