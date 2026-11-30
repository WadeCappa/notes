package notes

import (
	"context"
	"errors"
	"fmt"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
)

// noteColumns is shared by every read path so the column order stays in step
// with scanNote. The alias is always `n`, so a caller can tack a where clause on.
const noteColumns = `n.note_id, n.namespace_id, ns.name, n.title, n.body, n.tags, n.source,
	       n.created_time, n.last_activity_time, n.updated_time, n.archived_time is not null`

const selectNote = `
	select ` + noteColumns + `
	from notes n
	join namespaces ns on ns.namespace_id = n.namespace_id`

// selectMutatedNote reads a row back out of an `update ... returning *` CTE
// named `n`, which is how the mutating paths return the note they just changed.
const selectMutatedNote = `
	select ` + noteColumns + `
	from mutated n
	join namespaces ns on ns.namespace_id = n.namespace_id`

type scanner interface {
	Scan(dest ...any) error
}

// querier is satisfied by both *pgx.Conn and pgx.Tx, so a read helper can be
// used inside or outside a transaction without reaching for the raw connection.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func scanNote(row scanner) (Note, error) {
	var note Note
	if err := row.Scan(
		&note.NoteId,
		&note.NamespaceId,
		&note.Namespace,
		&note.Title,
		&note.Body,
		&note.Tags,
		&note.Source,
		&note.CreatedTime,
		&note.LastActivityTime,
		&note.UpdatedTime,
		&note.Archived,
	); err != nil {
		return note, err
	}
	note.Addendums = []Addendum{}
	return note, nil
}

type NoteData struct {
	psqlUrl string
}

func NewNoteData(psqlUrl string) *NoteData {
	return &NoteData{
		psqlUrl: psqlUrl,
	}
}

// CreateNote writes a note for userId. The namespace is resolved against the
// same user first, so user_id on the note always agrees with user_id on its
// namespace even though it is stored twice.
func (n *NoteData) CreateNote(
	ctx context.Context,
	userId auth.UserId,
	namespaceId model.NamespaceId,
	title string,
	body string,
	tags []string,
	source string,
) (newNoteId model.NoteId, err error) {
	if err := store.Call(ctx, n.psqlUrl, func(conn *pgx.Conn) error {
		if err := conn.QueryRow(
			ctx,
			`insert into notes (user_id, namespace_id, title, body, tags, source)
			 values ($1, $2, $3, $4, $5::text[], $6) returning note_id`,
			userId, namespaceId, title, body, normalizeTags(tags), source,
		).Scan(&newNoteId); err != nil {
			return fmt.Errorf("query and scan for note insert: %w", err)
		}
		return nil
	}); err != nil {
		return newNoteId, fmt.Errorf("putting note into postgres: %w", err)
	}
	return newNoteId, nil
}

// GetNote reads one of the caller's notes, with its addendums. Another user's
// id is reported as missing rather than forbidden, so an id cannot be probed
// for existence.
func (n *NoteData) GetNote(
	ctx context.Context,
	userId auth.UserId,
	noteId model.NoteId,
) (Note, error) {
	note, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (Note, error) {
		note, err := scanNote(conn.QueryRow(
			ctx,
			selectNote+` where n.note_id = $1 and n.user_id = $2`,
			noteId, userId,
		))
		if err != nil {
			return note, err
		}
		byNote, err := addendumsFor(ctx, conn, userId, []model.NoteId{noteId})
		if err != nil {
			return note, err
		}
		if addendums, ok := byNote[noteId]; ok {
			note.Addendums = addendums
		}
		return note, nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return note, httpx.NotFound("no note with id %d", noteId)
		}
		return note, fmt.Errorf("looking for note %d: %w", noteId, err)
	}
	return note, nil
}

// GetNotes reads many notes by id in one round trip, preserving the order of
// the ids given. Ids that don't exist are skipped rather than erroring, because
// the graph endpoints can legitimately reference a note deleted concurrently.
func (n *NoteData) GetNotes(
	ctx context.Context,
	userId auth.UserId,
	noteIds []model.NoteId,
) ([]Note, error) {
	if len(noteIds) == 0 {
		return nil, nil
	}
	byId, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (map[model.NoteId]Note, error) {
		rows, err := conn.Query(
			ctx,
			selectNote+` where n.note_id = any($1::bigint[]) and n.user_id = $2`,
			noteIds, userId,
		)
		if err != nil {
			return nil, fmt.Errorf("querying db for notes: %w", err)
		}
		defer rows.Close()
		byId := make(map[model.NoteId]Note, len(noteIds))
		for rows.Next() {
			note, err := scanNote(rows)
			if err != nil {
				return nil, fmt.Errorf("scanning note: %w", err)
			}
			byId[note.NoteId] = note
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()

		byNote, err := addendumsFor(ctx, conn, userId, noteIds)
		if err != nil {
			return nil, err
		}
		for noteId, addendums := range byNote {
			if note, ok := byId[noteId]; ok {
				note.Addendums = addendums
				byId[noteId] = note
			}
		}
		return byId, nil
	})
	if err != nil {
		return nil, fmt.Errorf("looking for notes: %w", err)
	}

	result := make([]Note, 0, len(noteIds))
	for _, noteId := range noteIds {
		if note, ok := byId[noteId]; ok {
			result = append(result, note)
		}
	}
	return result, nil
}

// addendumsFor loads the addendums of several notes at once, oldest first. It
// takes an existing connection so a read can fetch notes and their addendums
// without opening a second one.
func addendumsFor(
	ctx context.Context,
	conn querier,
	userId auth.UserId,
	noteIds []model.NoteId,
) (map[model.NoteId][]Addendum, error) {
	byNote := make(map[model.NoteId][]Addendum, len(noteIds))
	if len(noteIds) == 0 {
		return byNote, nil
	}
	rows, err := conn.Query(
		ctx,
		`select note_id, addendum_id, content, created_time
		 from note_addendums
		 where note_id = any($1::bigint[]) and user_id = $2
		 order by note_id, created_time, addendum_id`,
		noteIds, userId,
	)
	if err != nil {
		return nil, fmt.Errorf("querying db for addendums: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var noteId model.NoteId
		var addendum Addendum
		if err := rows.Scan(
			&noteId,
			&addendum.AddendumId,
			&addendum.Content,
			&addendum.CreatedTime,
		); err != nil {
			return nil, fmt.Errorf("scanning addendum: %w", err)
		}
		byNote[noteId] = append(byNote[noteId], addendum)
	}
	return byNote, rows.Err()
}

// AddAddendum appends a correction to a note and returns the note as it now
// reads. This is the only way a note's content changes: title and body are
// immutable, so nothing that was already written is lost.
func (n *NoteData) AddAddendum(
	ctx context.Context,
	userId auth.UserId,
	noteId model.NoteId,
	content string,
) (Note, error) {
	note, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (Note, error) {
		var note Note
		// One transaction so the addendum and the note's last_activity_time
		// cannot disagree, and so both share a single now().
		tx, err := conn.Begin(ctx)
		if err != nil {
			return note, fmt.Errorf("beginning addendum transaction: %w", err)
		}
		defer tx.Rollback(ctx)

		if _, err := tx.Exec(
			ctx,
			`insert into note_addendums (user_id, note_id, content)
			 select $1, note_id, $3 from notes where note_id = $2 and user_id = $1`,
			userId, noteId, content,
		); err != nil {
			return note, fmt.Errorf("inserting addendum: %w", err)
		}

		// If the note is not the caller's, the insert above matched nothing and
		// this returns no rows, which becomes a 404 rather than an empty success.
		note, err = scanNote(tx.QueryRow(
			ctx,
			`with mutated as (
				update notes set last_activity_time = now()
				where note_id = $1 and user_id = $2
				returning *
			)`+selectMutatedNote,
			noteId, userId,
		))
		if err != nil {
			return note, err
		}

		byNote, err := addendumsFor(ctx, tx, userId, []model.NoteId{noteId})
		if err != nil {
			return note, err
		}
		if addendums, ok := byNote[noteId]; ok {
			note.Addendums = addendums
		}
		return note, tx.Commit(ctx)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return note, httpx.NotFound("no note with id %d", noteId)
		}
		return note, fmt.Errorf("adding addendum to note %d: %w", noteId, err)
	}
	return note, nil
}

// NotePatch carries only the fields a caller asked to change; nil means leave
// the stored value alone.
//
// Tags are the only mutable field. They are retrieval metadata rather than a
// claim about the world, so re-tagging an old note to make it findable destroys
// nothing -- unlike rewriting its body, which is why that is append-only.
type NotePatch struct {
	Tags *[]string
}

func (n *NoteData) UpdateNote(
	ctx context.Context,
	userId auth.UserId,
	noteId model.NoteId,
	patch NotePatch,
) (Note, error) {
	var tags *[]string
	if patch.Tags != nil {
		normalized := normalizeTags(*patch.Tags)
		tags = &normalized
	}

	note, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (Note, error) {
		note, err := scanNote(conn.QueryRow(
			ctx,
			`with mutated as (
				update notes set
					tags = coalesce($2::text[], tags),
					updated_time = now()
				where note_id = $1 and user_id = $3
				returning *
			)`+selectMutatedNote,
			noteId, tags, userId,
		))
		if err != nil {
			return note, err
		}
		byNote, err := addendumsFor(ctx, conn, userId, []model.NoteId{noteId})
		if err != nil {
			return note, err
		}
		if addendums, ok := byNote[noteId]; ok {
			note.Addendums = addendums
		}
		return note, nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return note, httpx.NotFound("no note with id %d", noteId)
		}
		return note, fmt.Errorf("updating note %d: %w", noteId, err)
	}
	return note, nil
}

// SetArchived soft-deletes or restores a note. Archiving is the default for
// DELETE because an agent pruning its own memory is more often a mistake than
// an intention, and a soft delete can be walked back.
//
// It does not touch last_activity_time: hiding a note is not a change to what
// it says.
func (n *NoteData) SetArchived(
	ctx context.Context,
	userId auth.UserId,
	noteId model.NoteId,
	archived bool,
) (Note, error) {
	note, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (Note, error) {
		note, err := scanNote(conn.QueryRow(
			ctx,
			`with mutated as (
				update notes
				set archived_time = case when $2 then now() else null end,
				    updated_time = now()
				where note_id = $1 and user_id = $3
				returning *
			)`+selectMutatedNote,
			noteId, archived, userId,
		))
		if err != nil {
			return note, err
		}
		byNote, err := addendumsFor(ctx, conn, userId, []model.NoteId{noteId})
		if err != nil {
			return note, err
		}
		if addendums, ok := byNote[noteId]; ok {
			note.Addendums = addendums
		}
		return note, nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return note, httpx.NotFound("no note with id %d", noteId)
		}
		return note, fmt.Errorf("setting archived on note %d: %w", noteId, err)
	}
	return note, nil
}

// PurgeNote deletes a note outright, taking its edges and addendums with it via
// the foreign key cascade. This is the one escape from append-only, kept for
// content that must genuinely be destroyed rather than corrected.
func (n *NoteData) PurgeNote(
	ctx context.Context,
	userId auth.UserId,
	noteId model.NoteId,
) error {
	purged, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (bool, error) {
		tag, err := conn.Exec(
			ctx,
			`delete from notes where note_id = $1 and user_id = $2`,
			noteId, userId,
		)
		if err != nil {
			return false, fmt.Errorf("deleting note: %w", err)
		}
		return tag.RowsAffected() > 0, nil
	})
	if err != nil {
		return fmt.Errorf("purging note %d: %w", noteId, err)
	}
	if !purged {
		return httpx.NotFound("no note with id %d", noteId)
	}
	return nil
}
