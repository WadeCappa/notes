package notes

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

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
	// ExcludeNamespaceIds removes notes in these namespaces from both seeding
	// and returned results (including browse and graph expansion).
	ExcludeNamespaceIds []model.NamespaceId
	// Tags, when set, requires a note to carry all of them.
	Tags            []string
	Depth           int
	Limit           int
	IncludeArchived bool
	View            SearchView
}

const (
	// MaxDepth caps graph expansion. Past two hops nearly everything is
	// reachable and the scores stop meaning anything.
	MaxDepth = 3
	// MaxLimit caps returned rows. The point of this service is to save an
	// agent from re-reading everything, so a huge page defeats it.
	MaxLimit     = 100
	DefaultLimit = 10

	maxSoftORTokens = 24
)

// buildSoftORQuery converts a plain multi-word query into an OR-joined
// websearch_to_tsquery string so partial matches remain discoverable behind
// exact matches. It returns "" when the query uses explicit websearch operators
// (quotes, standalone uppercase OR, or leading -word negation) or has fewer
// than two unique word tokens.
func buildSoftORQuery(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" || strings.ContainsRune(trimmed, '"') {
		return ""
	}
	for _, field := range strings.Fields(trimmed) {
		if field == "OR" {
			return ""
		}
		if strings.HasPrefix(field, "-") {
			rest := strings.TrimLeft(field, "-")
			if rest != "" {
				r, _ := utf8.DecodeRuneInString(rest)
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					return ""
				}
			}
		}
	}

	rawTokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := make(map[string]struct{}, maxSoftORTokens)
	tokens := make([]string, 0, min(len(rawTokens), maxSoftORTokens))
	for _, tok := range rawTokens {
		lower := strings.ToLower(tok)
		if lower == "or" {
			continue
		}
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		tokens = append(tokens, tok)
		if len(tokens) == maxSoftORTokens {
			break
		}
	}
	if len(tokens) < 2 {
		return ""
	}
	return strings.Join(tokens, " OR ")
}

// searchNotes fuses strict full-text over notes, trigram over titles, strict
// full-text over addendums (weight 1.0), and optional soft-OR full-text over
// notes and addendums (weight 0.5) using reciprocal rank fusion. Graph
// expansion then runs from the fused seeds, halving the score per hop and
// preventing cycles via a visited path. Active supersedes edges halve the
// superseded note's final score and populate superseded_by.
//
// seedable and owned_edges are marked NOT MATERIALIZED so PostgreSQL pushes
// full-text and trigram predicates directly into note_search and
// note_title_trgm GIN indexes.
//
// Every parameter is explicitly cast because several appear only in `is null`
// tests, where Postgres has nothing else to infer a type from.
const searchNotes = `
with recursive
tsq as (
	select websearch_to_tsquery('english', $1::text) as q
),
tsq_any as (
	select case
	         when $9::text <> '' then nullif(websearch_to_tsquery('english', $9::text), ''::tsquery)
	         else null::tsquery
	       end as q
),
-- notes the query text is allowed to match directly
seedable as not materialized (
	select n.note_id, n.title, n.search, n.last_activity_time
	from notes n
	where n.user_id = $7::bigint
	  and ($2::bigint[] is null or n.namespace_id = any($2::bigint[]))
	  and ($8::bigint[] is null or not (n.namespace_id = any($8::bigint[])))
	  and ($3::text[] is null or n.tags @> $3::text[])
	  and ($4::bool or n.archived_time is null)
),
-- notes expansion is allowed to surface. No include-namespace filter: seeding
-- is scoped to the caller's namespaces, but an edge may cross out of them.
-- Exclude filters and tenant isolation always apply.
visible as (
	select n.* from notes n
	where n.user_id = $7::bigint
	  and ($8::bigint[] is null or not (n.namespace_id = any($8::bigint[])))
	  and ($4::bool or n.archived_time is null)
),
-- Edges with both endpoints owned by the caller and visible under the current
-- exclude-namespace and archive filters so depth >= 2 walks cannot bridge
-- through excluded or archived notes. POST /v1/edges already refuses to link
-- across users, so the ownership check restates an invariant rather than
-- enforcing a new one: traversal cannot step outside the tenant even if a row
-- got in some other way, e.g. a hand-edited restore.
owned_edges as not materialized (
	select e.src_note_id as from_id, e.dst_note_id as to_id, e.relation
	from note_edges e
	where exists (
		select 1 from notes s
		where s.note_id = e.src_note_id
		  and s.user_id = $7::bigint
		  and ($8::bigint[] is null or not (s.namespace_id = any($8::bigint[])))
		  and ($4::bool or s.archived_time is null)
	)
	  and exists (
		select 1 from notes d
		where d.note_id = e.dst_note_id
		  and d.user_id = $7::bigint
		  and ($8::bigint[] is null or not (d.namespace_id = any($8::bigint[])))
		  and ($4::bool or d.archived_time is null)
	)
),
-- followed in both directions: a note is just as relevant when something else
-- points at it
walkable as (
	select from_id, to_id, relation from owned_edges
	union all
	select to_id, from_id, relation from owned_edges
),
fts as (
	select s.note_id,
	       row_number() over (order by ts_rank_cd(s.search, tsq.q) desc, s.last_activity_time desc) as rnk
	from seedable s, tsq
	where s.search @@ tsq.q
	order by rnk
	limit 100
),
fts_any as (
	select s.note_id,
	       row_number() over (order by ts_rank(s.search, tsq_any.q) desc, s.last_activity_time desc) as rnk
	from seedable s, tsq_any
	where tsq_any.q is not null and s.search @@ tsq_any.q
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
add_fts_any as (
	select note_id, min(rnk) as rnk
	from (
		select a.note_id,
		       row_number() over (order by ts_rank(a.search, tsq_any.q) desc, a.created_time desc) as rnk
		from note_addendums a, tsq_any
		where tsq_any.q is not null
		  and a.user_id = $7::bigint
		  and a.search @@ tsq_any.q
		  and exists (select 1 from seedable s where s.note_id = a.note_id)
		order by rnk
		limit 100
	) ranked
	group by note_id
),
fused as (
	select note_id, sum(weight / (60 + rnk)) as score
	from (
		select note_id, rnk, 1.0 as weight from fts
		union all select note_id, rnk, 1.0 as weight from trg
		union all select note_id, rnk, 1.0 as weight from add_fts
		union all select note_id, rnk, 0.5 as weight from fts_any
		union all select note_id, rnk, 0.5 as weight from add_fts_any
	) u
	group by note_id
),
walk as (
	select note_id, score, 0 as depth,
	       null::bigint as via_note_id,
	       null::smallint as via_relation,
	       array[note_id] as path
	from fused
	union all
	select e.to_id, w.score * 0.5, w.depth + 1,
	       w.note_id,
	       e.relation,
	       w.path || e.to_id
	from walk w
	join walkable e on e.from_id = w.note_id
	where w.depth < $5::int
	  and not (e.to_id = any(w.path))
),
superseded as (
	select e.dst_note_id as note_id,
	       array_agg(e.src_note_id order by e.src_note_id) as superseded_by
	from note_edges e
	join notes src on src.note_id = e.src_note_id
	where e.relation = 1
	  and src.user_id = $7::bigint
	  and src.archived_time is null
	group by e.dst_note_id
),
scored as (
	select distinct on (w.note_id)
	       w.note_id,
	       case when sup.superseded_by is not null
	            then max(w.score) over (partition by w.note_id) * 0.5
	            else max(w.score) over (partition by w.note_id)
	       end as score,
	       w.depth,
	       w.via_note_id,
	       w.via_relation,
	       sup.superseded_by
	from walk w
	left join superseded sup on sup.note_id = w.note_id
	order by w.note_id, (w.depth > 0) asc, w.score desc, w.depth asc, w.via_note_id asc nulls first, w.via_relation asc nulls first
)
select v.note_id, v.namespace_id, ns.name, v.title,
       case when $10::bool or ($11::bool and s.depth > 0) then '' else v.body end,
       v.tags, v.source,
       v.created_time, v.last_activity_time, v.updated_time, v.archived_time is not null,
       (select count(*) from note_addendums a where a.note_id = v.note_id and a.user_id = v.user_id)::int,
       octet_length(v.body)::int,
       case when $10::bool or ($11::bool and s.depth > 0) then
           left(ts_headline(
               'english',
               coalesce(
                   case
                       when v.body <> '' and (
                           to_tsvector('english', v.body) ||
                           to_tsvector('english', regexp_replace(v.body, '[./:_-]+', ' ', 'g'))
                       ) @@ coalesce(tsq_any.q, tsq.q)
                       then v.body
                       else (
                           select a.content
                           from note_addendums a
                           where a.note_id = v.note_id
                             and a.user_id = v.user_id
                             and a.search @@ coalesce(tsq_any.q, tsq.q)
                           order by ts_rank(a.search, coalesce(tsq_any.q, tsq.q)) desc, a.created_time desc
                           limit 1
                       )
                   end,
                   v.body,
                   ''
               ),
               coalesce(tsq_any.q, tsq.q),
               'MaxWords=35, MinWords=15, MaxFragments=2, StartSel=<<, StopSel=>>'
           ), 600)
       else '' end,
       s.superseded_by,
       s.via_note_id,
       s.via_relation,
       s.score::float8, s.depth
from scored s
join visible v on v.note_id = s.note_id
join namespaces ns on ns.namespace_id = v.namespace_id
cross join tsq
cross join tsq_any
order by s.score desc, v.last_activity_time desc
limit $6::int`

// browseNotes is the no-query path: the filters with no ranking, ordered by
// when each note's knowledge last changed. Deliberately last_activity_time
// rather than updated_time -- a note corrected yesterday is current even if it
// was written a year ago, and a retag should not pretend it is.
const browseNotes = `
with superseded as (
	select e.dst_note_id as note_id,
	       array_agg(e.src_note_id order by e.src_note_id) as superseded_by
	from note_edges e
	join notes src on src.note_id = e.src_note_id
	where e.relation = 1
	  and src.user_id = $5::bigint
	  and src.archived_time is null
	group by e.dst_note_id
)
select n.note_id, n.namespace_id, ns.name, n.title,
       case when $7::bool then '' else n.body end,
       n.tags, n.source,
       n.created_time, n.last_activity_time, n.updated_time, n.archived_time is not null,
       (select count(*) from note_addendums a where a.note_id = n.note_id and a.user_id = n.user_id)::int,
       octet_length(n.body)::int,
       '',
       sup.superseded_by,
       null::bigint,
       null::smallint,
       0::float8, 0
from notes n
join namespaces ns on ns.namespace_id = n.namespace_id
left join superseded sup on sup.note_id = n.note_id
where n.user_id = $5::bigint
  and ($1::bigint[] is null or n.namespace_id = any($1::bigint[]))
  and ($2::text[] is null or n.tags @> $2::text[])
  and ($3::bool or n.archived_time is null)
  and ($6::bigint[] is null or not (n.namespace_id = any($6::bigint[])))
order by n.last_activity_time desc
limit $4::int`

func normalizeSearchQuery(query SearchQuery) SearchQuery {
	query.Query = strings.TrimSpace(query.Query)
	if query.Limit <= 0 {
		query.Limit = DefaultLimit
	}
	if query.View == "" {
		query.View = ViewFull
	}
	// A nil slice encodes as SQL NULL, which the query reads as "no filter".
	// An empty non-nil slice would instead match nothing, so collapse it.
	if len(query.NamespaceIds) == 0 {
		query.NamespaceIds = nil
	}
	if len(query.ExcludeNamespaceIds) == 0 {
		query.ExcludeNamespaceIds = nil
	}
	query.Tags = normalizeTags(query.Tags)
	if len(query.Tags) == 0 {
		query.Tags = nil
	}
	return query
}

func (n *NoteData) Search(
	ctx context.Context,
	userId auth.UserId,
	query SearchQuery,
) ([]SearchResult, error) {
	query = normalizeSearchQuery(query)
	view := query.View
	isSummary := view == ViewSummary
	isCompact := view == ViewCompact
	orQuery := buildSoftORQuery(query.Query)

	results, err := store.CallAndReturn(ctx, n.pool, func(conn *pgx.Conn) ([]SearchResult, error) {
		var rows pgx.Rows
		var err error
		if query.Query == "" {
			rows, err = conn.Query(ctx, browseNotes,
				query.NamespaceIds, query.Tags, query.IncludeArchived, query.Limit, userId, query.ExcludeNamespaceIds, isSummary)
		} else {
			rows, err = conn.Query(ctx, searchNotes,
				query.Query, query.NamespaceIds, query.Tags, query.IncludeArchived, query.Depth, query.Limit, userId,
				query.ExcludeNamespaceIds, orQuery, isSummary, isCompact)
		}
		if err != nil {
			return nil, fmt.Errorf("querying db for notes: %w", err)
		}
		defer rows.Close()

		var results []SearchResult
		var noteIdsToLoad []model.NoteId
		for rows.Next() {
			var result SearchResult
			var supersededBy []int64
			var viaNoteId *int64
			var viaRelation *int16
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
				&result.AddendumCount,
				&result.BodyBytes,
				&result.Snippet,
				&supersededBy,
				&viaNoteId,
				&viaRelation,
				&result.Score,
				&result.Depth,
			); err != nil {
				return nil, fmt.Errorf("scanning search result: %w", err)
			}
			result.Snippet = strings.TrimSpace(result.Snippet)
			if len(supersededBy) > 0 {
				result.SupersededBy = make([]model.NoteId, len(supersededBy))
				for i, id := range supersededBy {
					result.SupersededBy[i] = model.NoteId(id)
				}
			}
			if viaNoteId != nil {
				id := model.NoteId(*viaNoteId)
				result.ViaNoteId = &id
			}
			if viaRelation != nil {
				rel := model.Relation(*viaRelation)
				result.ViaRelation = &rel
			}
			result.Addendums = []Addendum{}
			switch view {
			case ViewSummary:
				result.omitContent = true
				result.Body = ""
			case ViewCompact:
				if result.Depth > 0 {
					result.omitContent = true
					result.Body = ""
				} else {
					noteIdsToLoad = append(noteIdsToLoad, result.NoteId)
				}
			default:
				noteIdsToLoad = append(noteIdsToLoad, result.NoteId)
			}
			results = append(results, result)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()

		// Only load addendums for results whose content will be returned.
		if len(noteIdsToLoad) > 0 {
			byNote, err := addendumsFor(ctx, conn, userId, noteIdsToLoad)
			if err != nil {
				return nil, err
			}
			for i := range results {
				if !results[i].omitContent {
					if addendums, ok := byNote[results[i].NoteId]; ok {
						results[i].Addendums = addendums
					}
				}
			}
		}
		return results, nil
	})
	if err != nil {
		return nil, fmt.Errorf("searching notes: %w", err)
	}
	return results, nil
}
