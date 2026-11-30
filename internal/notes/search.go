package notes

import (
	"context"
	"fmt"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
)

type SearchQuery struct {
	// Query is the text to match. Empty means browse: return the most recently
	// updated notes passing the filters, with no ranking and no expansion.
	Query string
	// NamespaceIds limits which notes may match the query text. Nil means all
	// of the caller's. It deliberately does not limit graph expansion, so an
	// edge may surface a note from another namespace — but never from another
	// user, which is not a namespace boundary but a tenant one.
	NamespaceIds []model.NamespaceId
	// Tags, when set, requires a note to carry all of them.
	Tags            []string
	Depth           int
	Limit           int
	IncludeArchived bool
}

const (
	// MaxDepth caps graph expansion. Past two hops nearly everything is
	// reachable and the scores stop meaning anything.
	MaxDepth = 3
	// MaxLimit caps returned rows. The point of this service is to save an
	// agent from re-reading everything, so a huge page defeats it.
	MaxLimit     = 100
	DefaultLimit = 10
)

// searchNotes is the query validated in the design of this service. Three
// retrievers (full-text over notes, trigram over titles, and full-text over
// addendums) are fused with reciprocal rank fusion rather than by comparing
// their raw scores, which are not on a common scale. Graph expansion then runs
// from the fused seeds, halving the score per hop.
//
// The addendum retriever is what keeps append-only honest: a correction lives in
// another table, so without it the newest information about a note would be
// unfindable and callers would keep acting on the superseded body.
//
// Every parameter is explicitly cast because several appear only in `is null`
// tests, where Postgres has nothing else to infer a type from.
const searchNotes = `
with recursive
tsq as (
	select websearch_to_tsquery('english', $1::text) as q
),
-- notes the query text is allowed to match directly
seedable as (
	select n.note_id, n.title, n.search, n.last_activity_time
	from notes n
	where n.user_id = $7::bigint
	  and ($2::bigint[] is null or n.namespace_id = any($2::bigint[]))
	  and ($3::text[] is null or n.tags @> $3::text[])
	  and ($4::bool or n.archived_time is null)
),
-- notes expansion is allowed to surface. No namespace filter: seeding is
-- scoped to the caller's namespaces, but an edge may cross out of them. The
-- user filter stays, because a tenant boundary is not a scoping preference.
visible as (
	select n.* from notes n
	where n.user_id = $7::bigint and ($4::bool or n.archived_time is null)
),
-- Edges with both endpoints owned by the caller. POST /v1/edges already
-- refuses to link across users, so this restates an invariant rather than
-- enforcing a new one: traversal cannot step outside the tenant even if a row
-- got in some other way, e.g. a hand-edited restore.
owned_edges as (
	select e.src_note_id as from_id, e.dst_note_id as to_id
	from note_edges e
	where exists (select 1 from notes s where s.note_id = e.src_note_id and s.user_id = $7::bigint)
	  and exists (select 1 from notes d where d.note_id = e.dst_note_id and d.user_id = $7::bigint)
),
-- followed in both directions: a note is just as relevant when something else
-- points at it
walkable as (
	select from_id, to_id from owned_edges
	union all
	select to_id, from_id from owned_edges
),
fts as (
	select s.note_id,
	       row_number() over (order by ts_rank_cd(s.search, tsq.q) desc, s.last_activity_time desc) as rnk
	from seedable s, tsq
	where s.search @@ tsq.q
	order by rnk
	limit 100
),
-- catches typos and near-misses in titles that full-text search drops. Uses
-- word similarity, not whole-string similarity, so one wrong word in a longer
-- title still matches; the cutoff is pinned on the database in schema.sql.
trg as (
	select s.note_id,
	       row_number() over (order by word_similarity($1::text, s.title) desc, s.last_activity_time desc) as rnk
	from seedable s
	where $1::text <% s.title
	order by rnk
	limit 100
),
-- Matches in a note's corrections, resolved to the parent note. Restricted to
-- seedable so an addendum cannot pull in a note the caller's filters exclude.
-- Several addendums of one note collapse to its best-ranked one, so a heavily
-- revised note does not win on volume alone.
add_fts as (
	select note_id, min(rnk) as rnk
	from (
		select a.note_id,
		       row_number() over (order by ts_rank_cd(a.search, tsq.q) desc, a.created_time desc) as rnk
		from note_addendums a, tsq
		where a.user_id = $7::bigint
		  and a.search @@ tsq.q
		  and exists (select 1 from seedable s where s.note_id = a.note_id)
		order by rnk
		limit 100
	) ranked
	group by note_id
),
fused as (
	select note_id, sum(1.0 / (60 + rnk)) as score
	from (
		select note_id, rnk from fts
		union all select note_id, rnk from trg
		union all select note_id, rnk from add_fts
	) u
	group by note_id
),
walk as (
	select note_id, score, 0 as depth from fused
	union all
	select e.to_id, w.score * 0.5, w.depth + 1
	from walk w
	join walkable e on e.from_id = w.note_id
	where w.depth < $5::int
),
scored as (
	select note_id, max(score) as score, min(depth) as depth
	from walk
	group by note_id
)
select v.note_id, v.namespace_id, ns.name, v.title, v.body, v.tags, v.source,
       v.created_time, v.last_activity_time, v.updated_time, v.archived_time is not null,
       s.score::float8, s.depth
from scored s
join visible v on v.note_id = s.note_id
join namespaces ns on ns.namespace_id = v.namespace_id
order by s.score desc, v.last_activity_time desc
limit $6::int`

// browseNotes is the no-query path: the filters with no ranking, ordered by
// when each note's knowledge last changed. Deliberately last_activity_time
// rather than updated_time -- a note corrected yesterday is current even if it
// was written a year ago, and a retag should not pretend it is.
const browseNotes = `
select n.note_id, n.namespace_id, ns.name, n.title, n.body, n.tags, n.source,
       n.created_time, n.last_activity_time, n.updated_time, n.archived_time is not null,
       0::float8, 0
from notes n
join namespaces ns on ns.namespace_id = n.namespace_id
where n.user_id = $5::bigint
  and ($1::bigint[] is null or n.namespace_id = any($1::bigint[]))
  and ($2::text[] is null or n.tags @> $2::text[])
  and ($3::bool or n.archived_time is null)
order by n.last_activity_time desc
limit $4::int`

func (n *NoteData) Search(
	ctx context.Context,
	userId auth.UserId,
	query SearchQuery,
) ([]SearchResult, error) {
	if query.Limit <= 0 {
		query.Limit = DefaultLimit
	}
	// A nil slice encodes as SQL NULL, which the query reads as "no filter".
	// An empty non-nil slice would instead match nothing, so collapse it.
	namespaceIds := query.NamespaceIds
	if len(namespaceIds) == 0 {
		namespaceIds = nil
	}
	tags := normalizeTags(query.Tags)
	if len(tags) == 0 {
		tags = nil
	}

	results, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) ([]SearchResult, error) {
		var rows pgx.Rows
		var err error
		if query.Query == "" {
			rows, err = conn.Query(ctx, browseNotes,
				namespaceIds, tags, query.IncludeArchived, query.Limit, userId)
		} else {
			rows, err = conn.Query(ctx, searchNotes,
				query.Query, namespaceIds, tags, query.IncludeArchived, query.Depth, query.Limit, userId)
		}
		if err != nil {
			return nil, fmt.Errorf("querying db for notes: %w", err)
		}
		defer rows.Close()

		var results []SearchResult
		var noteIds []model.NoteId
		for rows.Next() {
			var result SearchResult
			if err := rows.Scan(
				&result.NoteId,
				&result.NamespaceId,
				&result.Namespace,
				&result.Title,
				&result.Body,
				&result.Tags,
				&result.Source,
				&result.CreatedTime,
				&result.LastActivityTime,
				&result.UpdatedTime,
				&result.Archived,
				&result.Score,
				&result.Depth,
			); err != nil {
				return nil, fmt.Errorf("scanning search result: %w", err)
			}
			result.Addendums = []Addendum{}
			results = append(results, result)
			noteIds = append(noteIds, result.NoteId)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()

		// Corrections ride along with the results. A caller that saw only the
		// original body would be reading what the store already knows is
		// superseded, and would need a follow-up request per hit to find out.
		byNote, err := addendumsFor(ctx, conn, userId, noteIds)
		if err != nil {
			return nil, err
		}
		for i := range results {
			if addendums, ok := byNote[results[i].NoteId]; ok {
				results[i].Addendums = addendums
			}
		}
		return results, nil
	})
	if err != nil {
		return nil, fmt.Errorf("searching notes: %w", err)
	}
	return results, nil
}
