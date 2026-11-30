package graph

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
)

// MaxDepth caps traversal. Past three hops a connected store returns nearly
// everything, which is the opposite of what this service is for.
const MaxDepth = 3

type Edge struct {
	SrcNoteId   model.NoteId   `json:"from"`
	DstNoteId   model.NoteId   `json:"to"`
	Relation    model.Relation `json:"relation"`
	CreatedTime time.Time      `json:"created_time"`
}

// NodeDepth is a note reached by traversal and the fewest hops it took.
type NodeDepth struct {
	NoteId model.NoteId
	Depth  int
}

type EdgeData struct {
	psqlUrl string
}

func NewEdgeData(psqlUrl string) *EdgeData {
	return &EdgeData{
		psqlUrl: psqlUrl,
	}
}

// LinkNotes records an edge. Re-linking an identical edge is a no-op rather
// than an error, so a caller that isn't sure whether it already linked two
// notes can just say so again.
//
// Both endpoints must belong to the caller. Ownership is checked before the
// insert rather than left to the foreign keys, because a key violation cannot
// say which note was the problem and would let one user confirm that another
// user's note id exists.
func (e *EdgeData) LinkNotes(
	ctx context.Context,
	userId auth.UserId,
	srcNoteId model.NoteId,
	dstNoteId model.NoteId,
	relation model.Relation,
) error {
	if srcNoteId == dstNoteId {
		return httpx.BadRequest("a note cannot be linked to itself")
	}
	if err := store.Call(ctx, e.psqlUrl, func(conn *pgx.Conn) error {
		var owned int
		if err := conn.QueryRow(
			ctx,
			`select count(*) from notes where note_id = any($1::bigint[]) and user_id = $2`,
			[]model.NoteId{srcNoteId, dstNoteId}, userId,
		).Scan(&owned); err != nil {
			return fmt.Errorf("checking note ownership: %w", err)
		}
		if owned != 2 {
			return httpx.NotFound("one of note %d or %d does not exist", srcNoteId, dstNoteId)
		}
		_, err := conn.Exec(
			ctx,
			`insert into note_edges (src_note_id, dst_note_id, relation)
			 values ($1, $2, $3) on conflict do nothing`,
			srcNoteId, dstNoteId, relation,
		)
		return err
	}); err != nil {
		var apiErr *httpx.Error
		if errors.As(err, &apiErr) {
			return apiErr
		}
		return fmt.Errorf("linking note %d to %d: %w", srcNoteId, dstNoteId, err)
	}
	return nil
}

func (e *EdgeData) UnlinkNotes(
	ctx context.Context,
	userId auth.UserId,
	srcNoteId model.NoteId,
	dstNoteId model.NoteId,
	relation model.Relation,
) error {
	unlinked, err := store.CallAndReturn(ctx, e.psqlUrl, func(conn *pgx.Conn) (bool, error) {
		tag, err := conn.Exec(
			ctx,
			`delete from note_edges
			 where src_note_id = $1 and dst_note_id = $2 and relation = $3
			   and exists (select 1 from notes where note_id = $1 and user_id = $4)
			   and exists (select 1 from notes where note_id = $2 and user_id = $4)`,
			srcNoteId, dstNoteId, relation, userId,
		)
		if err != nil {
			return false, fmt.Errorf("deleting edge: %w", err)
		}
		return tag.RowsAffected() > 0, nil
	})
	if err != nil {
		return fmt.Errorf("unlinking note %d from %d: %w", srcNoteId, dstNoteId, err)
	}
	if !unlinked {
		return httpx.NotFound("no %s edge from note %d to note %d", relation, srcNoteId, dstNoteId)
	}
	return nil
}

// walkNeighborhood collects every note within depth hops of the root, in either
// direction, with the shortest hop count for each. Edges are followed both ways
// because a note is just as relevant when something else points at it.
//
// Both endpoints of every edge are confined to the caller's notes, so a
// neighborhood can never reach into another tenant's store.
const walkNeighborhood = `
with recursive
owned_edges as (
	select e.src_note_id as from_id, e.dst_note_id as to_id
	from note_edges e
	where exists (select 1 from notes s where s.note_id = e.src_note_id and s.user_id = $3::bigint)
	  and exists (select 1 from notes d where d.note_id = e.dst_note_id and d.user_id = $3::bigint)
),
walkable as (
	select from_id, to_id from owned_edges
	union all
	select to_id, from_id from owned_edges
),
walk as (
	select $1::bigint as note_id, 0 as depth
	union all
	select e.to_id, w.depth + 1
	from walk w
	join walkable e on e.from_id = w.note_id
	where w.depth < $2::int
)
select note_id, min(depth) as depth
from walk
group by note_id
order by depth, note_id`

// GetNeighborhood returns the notes within depth hops of noteId and the edges
// among exactly those notes.
func (e *EdgeData) GetNeighborhood(
	ctx context.Context,
	userId auth.UserId,
	noteId model.NoteId,
	depth int,
) ([]NodeDepth, []Edge, error) {
	var nodes []NodeDepth
	var edges []Edge

	if err := store.Call(ctx, e.psqlUrl, func(conn *pgx.Conn) error {
		var exists bool
		if err := conn.QueryRow(
			ctx,
			`select exists (select 1 from notes where note_id = $1 and user_id = $2)`,
			noteId, userId,
		).Scan(&exists); err != nil {
			return fmt.Errorf("checking note existence: %w", err)
		}
		if !exists {
			return httpx.NotFound("no note with id %d", noteId)
		}

		rows, err := conn.Query(ctx, walkNeighborhood, noteId, depth, userId)
		if err != nil {
			return fmt.Errorf("walking neighborhood: %w", err)
		}
		defer rows.Close()
		var noteIds []model.NoteId
		for rows.Next() {
			var node NodeDepth
			if err := rows.Scan(&node.NoteId, &node.Depth); err != nil {
				return fmt.Errorf("scanning neighborhood node: %w", err)
			}
			nodes = append(nodes, node)
			noteIds = append(noteIds, node.NoteId)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		edgeRows, err := conn.Query(
			ctx,
			`select src_note_id, dst_note_id, relation, created_time
			 from note_edges
			 where src_note_id = any($1::bigint[]) and dst_note_id = any($1::bigint[])
			 order by src_note_id, dst_note_id, relation`,
			noteIds,
		)
		if err != nil {
			return fmt.Errorf("querying neighborhood edges: %w", err)
		}
		defer edgeRows.Close()
		for edgeRows.Next() {
			var edge Edge
			if err := edgeRows.Scan(
				&edge.SrcNoteId,
				&edge.DstNoteId,
				&edge.Relation,
				&edge.CreatedTime,
			); err != nil {
				return fmt.Errorf("scanning edge: %w", err)
			}
			edges = append(edges, edge)
		}
		return edgeRows.Err()
	}); err != nil {
		var apiErr *httpx.Error
		if errors.As(err, &apiErr) {
			return nil, nil, apiErr
		}
		return nil, nil, fmt.Errorf("reading neighborhood of note %d: %w", noteId, err)
	}
	return nodes, edges, nil
}
