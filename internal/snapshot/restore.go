package snapshot

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
)

// maxArchiveFileBytes bounds how much a single archive member may decompress
// to, so a corrupt or hostile archive can't exhaust memory during restore.
const maxArchiveFileBytes = 512 << 20 // 512MiB

type Report struct {
	Counts   Counts
	Manifest Manifest
}

// Restore loads a snapshot into the database. It is intentionally not exposed
// over HTTP: it rewrites every tenant's notes at once, so it belongs to whoever
// has shell access, not to any agent holding a user token.
//
// With replace false it refuses to run unless the store is empty, so the common
// mistake of restoring onto live data fails loudly instead of merging two
// histories into one id space.
func Restore(ctx context.Context, psqlUrl string, path string, replace bool) (Report, error) {
	file, err := os.Open(path)
	if err != nil {
		return Report{}, fmt.Errorf("opening snapshot: %w", err)
	}
	defer file.Close()

	manifest, namespaces, notes, edges, addendums, err := readArchive(file)
	if err != nil {
		return Report{}, err
	}
	if manifest.SchemaVersion != SchemaVersion {
		return Report{}, fmt.Errorf(
			"snapshot has schema version %d, this build restores version %d",
			manifest.SchemaVersion, SchemaVersion)
	}

	if err := store.Call(ctx, psqlUrl, func(conn *pgx.Conn) error {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("beginning restore transaction: %w", err)
		}
		defer tx.Rollback(ctx)

		if replace {
			if _, err := tx.Exec(ctx, `truncate note_edges, note_addendums, notes, namespaces`); err != nil {
				return fmt.Errorf("truncating existing data: %w", err)
			}
		} else {
			var existing int
			if err := tx.QueryRow(ctx, `select count(*) from notes`).Scan(&existing); err != nil {
				return fmt.Errorf("counting existing notes: %w", err)
			}
			if existing > 0 {
				return fmt.Errorf(
					"refusing to restore over %d existing notes; pass --restore-replace to overwrite them",
					existing)
			}
			// The seeded default namespace would collide with the archived
			// copy of itself, so clear namespaces too. notes is known empty.
			if _, err := tx.Exec(ctx, `truncate note_edges, note_addendums, notes, namespaces`); err != nil {
				return fmt.Errorf("clearing namespaces: %w", err)
			}
		}

		for _, namespace := range namespaces {
			if _, err := tx.Exec(
				ctx,
				`insert into namespaces (namespace_id, user_id, name, description, created_time)
				 values ($1, $2, $3, $4, $5)`,
				namespace.NamespaceId, namespace.UserId, namespace.Name,
				namespace.Description, namespace.CreatedTime,
			); err != nil {
				return fmt.Errorf("inserting namespace %q: %w", namespace.Name, err)
			}
		}
		for _, note := range notes {
			if _, err := tx.Exec(
				ctx,
				`insert into notes (note_id, user_id, namespace_id, title, body, tags, source,
				                    created_time, last_activity_time, updated_time, archived_time)
				 values ($1, $2, $3, $4, $5, $6::text[], $7, $8, $9, $10, $11)`,
				note.NoteId, note.UserId, note.NamespaceId, note.Title, note.Body, note.Tags,
				note.Source, note.CreatedTime, note.LastActivityTime, note.UpdatedTime,
				note.ArchivedTime,
			); err != nil {
				return fmt.Errorf("inserting note %d: %w", note.NoteId, err)
			}
		}
		for _, edge := range edges {
			if _, err := tx.Exec(
				ctx,
				`insert into note_edges (src_note_id, dst_note_id, relation, created_time)
				 values ($1, $2, $3, $4)`,
				edge.SrcNoteId, edge.DstNoteId, edge.Relation, edge.CreatedTime,
			); err != nil {
				return fmt.Errorf("inserting edge %d->%d: %w", edge.SrcNoteId, edge.DstNoteId, err)
			}
		}

		// After the notes they hang off, so the foreign key is satisfied.
		for _, addendum := range addendums {
			if _, err := tx.Exec(
				ctx,
				`insert into note_addendums (addendum_id, user_id, note_id, content, created_time)
				 values ($1, $2, $3, $4, $5)`,
				addendum.AddendumId, addendum.UserId, addendum.NoteId, addendum.Content,
				addendum.CreatedTime,
			); err != nil {
				return fmt.Errorf("inserting addendum %d: %w", addendum.AddendumId, err)
			}
		}

		// Ids were restored verbatim, so the sequences have to be moved past
		// them or the next insert collides with a restored row.
		if err := advanceSequence(ctx, tx, "namespace_ids", "namespaces", "namespace_id"); err != nil {
			return err
		}
		if err := advanceSequence(ctx, tx, "note_ids", "notes", "note_id"); err != nil {
			return err
		}
		if err := advanceSequence(ctx, tx, "addendum_ids", "note_addendums", "addendum_id"); err != nil {
			return err
		}

		return tx.Commit(ctx)
	}); err != nil {
		return Report{}, fmt.Errorf("restoring snapshot: %w", err)
	}

	return Report{
		Counts:   Counts{Namespaces: len(namespaces), Notes: len(notes), Edges: len(edges), Addendums: len(addendums)},
		Manifest: manifest,
	}, nil
}

// advanceSequence moves a sequence past the largest id restored into its table.
// The sequences in schema.sql start at 101, so an empty table leaves the
// sequence at 100 and the next value is 101 as it would be on a fresh install.
func advanceSequence(ctx context.Context, tx pgx.Tx, sequence string, table string, column string) error {
	// greatest(..., 100) keeps the sequence at or above its declared start when
	// the archive is empty, so the first id handed out is 101 either way.
	query := fmt.Sprintf(
		`select setval('%s', greatest(coalesce((select max(%s) from %s), 100), 100))`,
		sequence, column, table)
	if _, err := tx.Exec(ctx, query); err != nil {
		return fmt.Errorf("advancing sequence %s: %w", sequence, err)
	}
	return nil
}

func readArchive(reader io.Reader) (Manifest, []namespaceRecord, []noteRecord, []edgeRecord, []addendumRecord, error) {
	var manifest Manifest

	gzipReader, err := gzip.NewReader(reader)
	if err != nil {
		return manifest, nil, nil, nil, nil, fmt.Errorf("opening snapshot as gzip: %w", err)
	}
	defer gzipReader.Close()

	bodies := make(map[string][]byte, 4)
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return manifest, nil, nil, nil, nil, fmt.Errorf("reading snapshot archive: %w", err)
		}
		switch header.Name {
		case manifestFile, namespacesFile, notesFile, edgesFile, addendumsFile:
		default:
			// The markdown tree is for humans; it is not read back.
			continue
		}
		body, err := io.ReadAll(io.LimitReader(tarReader, maxArchiveFileBytes))
		if err != nil {
			return manifest, nil, nil, nil, nil, fmt.Errorf("reading %s: %w", header.Name, err)
		}
		bodies[header.Name] = body
	}

	manifestBody, ok := bodies[manifestFile]
	if !ok {
		return manifest, nil, nil, nil, nil, fmt.Errorf("snapshot has no %s", manifestFile)
	}
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		return manifest, nil, nil, nil, nil, fmt.Errorf("decoding manifest: %w", err)
	}

	for _, name := range []string{namespacesFile, notesFile, edgesFile, addendumsFile} {
		body, ok := bodies[name]
		if !ok {
			return manifest, nil, nil, nil, nil, fmt.Errorf("snapshot has no %s", name)
		}
		expected, ok := manifest.Checksums[name]
		if !ok {
			return manifest, nil, nil, nil, nil, fmt.Errorf("manifest has no checksum for %s", name)
		}
		if actual := checksum(body); actual != expected {
			return manifest, nil, nil, nil, nil, fmt.Errorf(
				"%s is corrupt: manifest says %s, file is %s", name, expected, actual)
		}
	}

	namespaces, err := unmarshalRecords[namespaceRecord](bodies[namespacesFile])
	if err != nil {
		return manifest, nil, nil, nil, nil, fmt.Errorf("decoding namespaces: %w", err)
	}
	notes, err := unmarshalRecords[noteRecord](bodies[notesFile])
	if err != nil {
		return manifest, nil, nil, nil, nil, fmt.Errorf("decoding notes: %w", err)
	}
	addendums, err := unmarshalRecords[addendumRecord](bodies[addendumsFile])
	if err != nil {
		return manifest, nil, nil, nil, nil, fmt.Errorf("decoding addendums: %w", err)
	}
	edges, err := unmarshalRecords[edgeRecord](bodies[edgesFile])
	if err != nil {
		return manifest, nil, nil, nil, nil, fmt.Errorf("decoding edges: %w", err)
	}

	if len(namespaces) != manifest.Counts.Namespaces ||
		len(notes) != manifest.Counts.Notes ||
		len(edges) != manifest.Counts.Edges ||
		len(addendums) != manifest.Counts.Addendums {
		return manifest, nil, nil, nil, nil, fmt.Errorf(
			"snapshot counts disagree with manifest: got %d namespaces/%d notes/%d edges/%d addendums, "+
				"manifest says %d/%d/%d/%d",
			len(namespaces), len(notes), len(edges), len(addendums),
			manifest.Counts.Namespaces, manifest.Counts.Notes, manifest.Counts.Edges,
			manifest.Counts.Addendums)
	}
	return manifest, namespaces, notes, edges, addendums, nil
}

func unmarshalRecords[T any](body []byte) ([]T, error) {
	var records []T
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), maxRecordBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var record T
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("decoding record: %w", err)
		}
		records = append(records, record)
	}
	return records, scanner.Err()
}

// maxRecordBytes bounds a single JSON Lines record. A note's body is capped far
// below this by the API, with headroom for escaping.
const maxRecordBytes = 2 << 20

// assert at compile time that the record types still use the id types the
// schema does, so a change to one is noticed here.
var (
	_ model.NoteId      = noteRecord{}.NoteId
	_ model.NamespaceId = namespaceRecord{}.NamespaceId
	_ auth.UserId       = noteRecord{}.UserId
)
