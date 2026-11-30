// Package snapshot writes self-contained, restorable copies of the memory store
// to a local directory on a timer. Moving those files somewhere durable is left
// to whatever runs outside this service.
//
// Snapshots are produced in Go rather than by shelling out to pg_dump so that
// the service image can stay FROM scratch, and so the archive is readable
// without a matching Postgres version. Each archive carries both an exact
// machine-readable copy (JSON Lines, used by Restore) and a plain Markdown tree,
// so the notes remain legible even with no working Postgres to load them into.
package snapshot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
)

// SchemaVersion is recorded in each manifest and checked on restore. Bump it
// whenever a change to schema.sql would make an older archive restore wrongly.
// Version 2 added user_id: a version 1 archive has no owner for its rows, so
// restoring one would have to invent a tenant. Version 3 added addendums and
// last_activity_time; restoring a version 2 archive would silently drop every
// correction a note had accumulated.
const SchemaVersion = 3

const (
	namespacesFile = "data/namespaces.jsonl"
	notesFile      = "data/notes.jsonl"
	edgesFile      = "data/edges.jsonl"
	addendumsFile  = "data/addendums.jsonl"
	manifestFile   = "manifest.json"
)

type namespaceRecord struct {
	NamespaceId model.NamespaceId `json:"namespace_id"`
	UserId      auth.UserId       `json:"user_id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	CreatedTime time.Time         `json:"created_time"`
}

type noteRecord struct {
	NoteId      model.NoteId      `json:"note_id"`
	UserId      auth.UserId       `json:"user_id"`
	NamespaceId model.NamespaceId `json:"namespace_id"`
	Title       string            `json:"title"`
	Body        string            `json:"body"`
	Tags        []string          `json:"tags"`
	Source      string            `json:"source"`
	CreatedTime time.Time         `json:"created_time"`
	// Denormalized in the schema, so it is snapshotted rather than recomputed:
	// restoring it keeps a note's place in the recency ordering exactly as it
	// was, instead of resetting every note to look freshly written.
	LastActivityTime time.Time  `json:"last_activity_time"`
	UpdatedTime      time.Time  `json:"updated_time"`
	ArchivedTime     *time.Time `json:"archived_time"`
}

type addendumRecord struct {
	AddendumId  model.AddendumId `json:"addendum_id"`
	UserId      auth.UserId      `json:"user_id"`
	NoteId      model.NoteId     `json:"note_id"`
	Content     string           `json:"content"`
	CreatedTime time.Time        `json:"created_time"`
}

type edgeRecord struct {
	SrcNoteId   model.NoteId   `json:"src_note_id"`
	DstNoteId   model.NoteId   `json:"dst_note_id"`
	Relation    model.Relation `json:"relation"`
	CreatedTime time.Time      `json:"created_time"`
}

type Counts struct {
	Namespaces int `json:"namespaces"`
	Notes      int `json:"notes"`
	Edges      int `json:"edges"`
	Addendums  int `json:"addendums"`
}

type Manifest struct {
	SchemaVersion int               `json:"schema_version"`
	CreatedTime   time.Time         `json:"created_time"`
	Counts        Counts            `json:"counts"`
	Checksums     map[string]string `json:"checksums"`
}

// Info describes a snapshot file on disk.
type Info struct {
	Name        string    `json:"name"`
	SizeBytes   int64     `json:"size_bytes"`
	CreatedTime time.Time `json:"created_time"`
	Counts      *Counts   `json:"counts,omitempty"`
}

type Snapshotter struct {
	psqlUrl string
	dir     string
	retain  int
}

func NewSnapshotter(psqlUrl string, dir string, retain int) *Snapshotter {
	return &Snapshotter{
		psqlUrl: psqlUrl,
		dir:     dir,
		retain:  retain,
	}
}

// Run takes a snapshot immediately, then on every tick, until ctx is done. A
// failure is logged and retried on the next tick rather than killing the
// service: losing a snapshot is better than losing the API.
func (s *Snapshotter) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		info, err := s.Create(ctx)
		if err != nil {
			log.Printf("snapshot failed: %v", err)
		} else {
			log.Printf("snapshot written: %s (%d notes, %d bytes)", info.Name, info.Counts.Notes, info.SizeBytes)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Snapshotter) Create(ctx context.Context) (Info, error) {
	namespaces, notes, edges, addendums, err := s.read(ctx)
	if err != nil {
		return Info{}, err
	}

	namespacesBody, err := marshalRecords(namespaces)
	if err != nil {
		return Info{}, err
	}
	notesBody, err := marshalRecords(notes)
	if err != nil {
		return Info{}, err
	}
	edgesBody, err := marshalRecords(edges)
	if err != nil {
		return Info{}, err
	}
	addendumsBody, err := marshalRecords(addendums)
	if err != nil {
		return Info{}, err
	}

	counts := Counts{Namespaces: len(namespaces), Notes: len(notes), Edges: len(edges), Addendums: len(addendums)}
	createdTime := time.Now().UTC()
	manifest := Manifest{
		SchemaVersion: SchemaVersion,
		CreatedTime:   createdTime,
		Counts:        counts,
		Checksums: map[string]string{
			namespacesFile: checksum(namespacesBody),
			notesFile:      checksum(notesBody),
			edgesFile:      checksum(edgesBody),
			addendumsFile:  checksum(addendumsBody),
		},
	}
	manifestBody, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Info{}, fmt.Errorf("encoding manifest: %w", err)
	}

	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return Info{}, fmt.Errorf("creating snapshot dir: %w", err)
	}
	name := fmt.Sprintf("notes-%s.tar.gz", createdTime.Format("20060102T150405Z"))
	path := filepath.Join(s.dir, name)

	// Written to a temp name and renamed so a snapshot interrupted halfway
	// never looks like a usable one.
	temp := path + ".partial"
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return Info{}, fmt.Errorf("creating snapshot file: %w", err)
	}
	if err := writeArchive(file, createdTime, manifestBody, namespacesBody, notesBody, edgesBody, addendumsBody, namespaces, notes, addendums); err != nil {
		file.Close()
		os.Remove(temp)
		return Info{}, err
	}
	if err := file.Close(); err != nil {
		os.Remove(temp)
		return Info{}, fmt.Errorf("closing snapshot file: %w", err)
	}
	if err := os.Rename(temp, path); err != nil {
		os.Remove(temp)
		return Info{}, fmt.Errorf("renaming snapshot into place: %w", err)
	}

	stat, err := os.Stat(path)
	if err != nil {
		return Info{}, fmt.Errorf("stating snapshot: %w", err)
	}
	if err := s.prune(); err != nil {
		log.Printf("pruning old snapshots: %v", err)
	}
	return Info{
		Name:        name,
		SizeBytes:   stat.Size(),
		CreatedTime: createdTime,
		Counts:      &counts,
	}, nil
}

func writeArchive(
	out *os.File,
	createdTime time.Time,
	manifestBody []byte,
	namespacesBody []byte,
	notesBody []byte,
	edgesBody []byte,
	addendumsBody []byte,
	namespaces []namespaceRecord,
	notes []noteRecord,
	addendums []addendumRecord,
) error {
	gzipWriter := gzip.NewWriter(out)
	tarWriter := tar.NewWriter(gzipWriter)

	write := func(name string, body []byte) error {
		header := &tar.Header{
			Name:    name,
			Mode:    0o640,
			Size:    int64(len(body)),
			ModTime: createdTime,
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			return fmt.Errorf("writing tar header for %s: %w", name, err)
		}
		if _, err := tarWriter.Write(body); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
		return nil
	}

	if err := write(manifestFile, manifestBody); err != nil {
		return err
	}
	if err := write(namespacesFile, namespacesBody); err != nil {
		return err
	}
	if err := write(notesFile, notesBody); err != nil {
		return err
	}
	if err := write(edgesFile, edgesBody); err != nil {
		return err
	}
	if err := write(addendumsFile, addendumsBody); err != nil {
		return err
	}

	namespaceNames := make(map[model.NamespaceId]string, len(namespaces))
	for _, namespace := range namespaces {
		namespaceNames[namespace.NamespaceId] = namespace.Name
	}
	addendumsByNote := make(map[model.NoteId][]addendumRecord, len(addendums))
	for _, addendum := range addendums {
		addendumsByNote[addendum.NoteId] = append(addendumsByNote[addendum.NoteId], addendum)
	}
	for _, note := range notes {
		// A snapshot spans every tenant, and namespace names are only unique
		// within one, so the tree is split by user first. Otherwise two users'
		// `infra` notes would read as one project.
		name := fmt.Sprintf(
			"markdown/user-%d/%s/%d-%s.md",
			note.UserId,
			slug(namespaceNames[note.NamespaceId]),
			note.NoteId,
			slug(note.Title),
		)
		if err := write(name, renderMarkdown(note, namespaceNames[note.NamespaceId], addendumsByNote[note.NoteId])); err != nil {
			return err
		}
	}

	if err := tarWriter.Close(); err != nil {
		return fmt.Errorf("closing tar: %w", err)
	}
	if err := gzipWriter.Close(); err != nil {
		return fmt.Errorf("closing gzip: %w", err)
	}
	return nil
}

func renderMarkdown(note noteRecord, namespace string, addendums []addendumRecord) []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, "# %s\n\n", note.Title)
	fmt.Fprintf(&out, "- note_id: %d\n", note.NoteId)
	fmt.Fprintf(&out, "- namespace: %s\n", namespace)
	if len(note.Tags) > 0 {
		fmt.Fprintf(&out, "- tags: %s\n", strings.Join(note.Tags, ", "))
	}
	if note.Source != "" {
		fmt.Fprintf(&out, "- source: %s\n", note.Source)
	}
	fmt.Fprintf(&out, "- created: %s\n", note.CreatedTime.UTC().Format(time.RFC3339))
	fmt.Fprintf(&out, "- last activity: %s\n", note.LastActivityTime.UTC().Format(time.RFC3339))
	if note.ArchivedTime != nil {
		fmt.Fprintf(&out, "- archived: %s\n", note.ArchivedTime.UTC().Format(time.RFC3339))
	}
	if note.Body != "" {
		fmt.Fprintf(&out, "\n%s\n", note.Body)
	}
	// Rendered as a dated thread, so the file reads the way the note does: what
	// was believed when it was written, then each correction in order.
	for _, addendum := range addendums {
		fmt.Fprintf(&out, "\n## Addendum %s\n\n%s\n",
			addendum.CreatedTime.UTC().Format(time.RFC3339), addendum.Content)
	}
	return out.Bytes()
}

func slug(text string) string {
	var out strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				out.WriteByte('-')
				lastDash = true
			}
		}
		if out.Len() >= 60 {
			break
		}
	}
	return strings.Trim(out.String(), "-")
}

func marshalRecords[T any](records []T) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			return nil, fmt.Errorf("encoding snapshot record: %w", err)
		}
	}
	return out.Bytes(), nil
}

func checksum(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Snapshotter) read(ctx context.Context) ([]namespaceRecord, []noteRecord, []edgeRecord, []addendumRecord, error) {
	var namespaces []namespaceRecord
	var notes []noteRecord
	var edges []edgeRecord
	var addendums []addendumRecord

	if err := store.Call(ctx, s.psqlUrl, func(conn *pgx.Conn) error {
		// One repeatable-read transaction so the four tables can't be read
		// from different points in time and produce an edge or addendum whose
		// note is missing from the same archive.
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return fmt.Errorf("beginning snapshot transaction: %w", err)
		}
		defer tx.Rollback(ctx)

		namespaceRows, err := tx.Query(ctx,
			`select namespace_id, user_id, name, description, created_time from namespaces order by namespace_id`)
		if err != nil {
			return fmt.Errorf("reading namespaces: %w", err)
		}
		defer namespaceRows.Close()
		for namespaceRows.Next() {
			var record namespaceRecord
			if err := namespaceRows.Scan(&record.NamespaceId, &record.UserId, &record.Name, &record.Description, &record.CreatedTime); err != nil {
				return fmt.Errorf("scanning namespace: %w", err)
			}
			namespaces = append(namespaces, record)
		}
		if err := namespaceRows.Err(); err != nil {
			return err
		}
		namespaceRows.Close()

		noteRows, err := tx.Query(ctx,
			`select note_id, user_id, namespace_id, title, body, tags, source,
			        created_time, last_activity_time, updated_time, archived_time
			 from notes order by note_id`)
		if err != nil {
			return fmt.Errorf("reading notes: %w", err)
		}
		defer noteRows.Close()
		for noteRows.Next() {
			var record noteRecord
			if err := noteRows.Scan(
				&record.NoteId, &record.UserId, &record.NamespaceId, &record.Title, &record.Body,
				&record.Tags, &record.Source, &record.CreatedTime, &record.LastActivityTime,
				&record.UpdatedTime, &record.ArchivedTime,
			); err != nil {
				return fmt.Errorf("scanning note: %w", err)
			}
			notes = append(notes, record)
		}
		if err := noteRows.Err(); err != nil {
			return err
		}
		noteRows.Close()

		edgeRows, err := tx.Query(ctx,
			`select src_note_id, dst_note_id, relation, created_time
			 from note_edges order by src_note_id, dst_note_id, relation`)
		if err != nil {
			return fmt.Errorf("reading edges: %w", err)
		}
		defer edgeRows.Close()
		for edgeRows.Next() {
			var record edgeRecord
			if err := edgeRows.Scan(&record.SrcNoteId, &record.DstNoteId, &record.Relation, &record.CreatedTime); err != nil {
				return fmt.Errorf("scanning edge: %w", err)
			}
			edges = append(edges, record)
		}
		if err := edgeRows.Err(); err != nil {
			return err
		}
		edgeRows.Close()

		addendumRows, err := tx.Query(ctx,
			`select addendum_id, user_id, note_id, content, created_time
			 from note_addendums order by addendum_id`)
		if err != nil {
			return fmt.Errorf("reading addendums: %w", err)
		}
		defer addendumRows.Close()
		for addendumRows.Next() {
			var record addendumRecord
			if err := addendumRows.Scan(&record.AddendumId, &record.UserId, &record.NoteId, &record.Content, &record.CreatedTime); err != nil {
				return fmt.Errorf("scanning addendum: %w", err)
			}
			addendums = append(addendums, record)
		}
		return addendumRows.Err()
	}); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reading store for snapshot: %w", err)
	}
	return namespaces, notes, edges, addendums, nil
}

// List reports the snapshots on disk, newest first.
func (s *Snapshotter) List() ([]Info, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Info{}, nil
		}
		return nil, fmt.Errorf("reading snapshot dir: %w", err)
	}
	var infos []Info
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tar.gz") {
			continue
		}
		stat, err := entry.Info()
		if err != nil {
			continue
		}
		infos = append(infos, Info{
			Name:        entry.Name(),
			SizeBytes:   stat.Size(),
			CreatedTime: stat.ModTime().UTC(),
		})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name > infos[j].Name })
	if infos == nil {
		infos = []Info{}
	}
	return infos, nil
}

// prune deletes the oldest snapshots beyond the retain count. retain <= 0 keeps
// everything.
func (s *Snapshotter) prune() error {
	if s.retain <= 0 {
		return nil
	}
	infos, err := s.List()
	if err != nil {
		return err
	}
	for _, info := range infos[min(len(infos), s.retain):] {
		if err := os.Remove(filepath.Join(s.dir, info.Name)); err != nil {
			return fmt.Errorf("removing %s: %w", info.Name, err)
		}
	}
	return nil
}

// Path resolves a snapshot name to a path inside the snapshot directory,
// rejecting anything that would escape it.
func (s *Snapshotter) Path(name string) (string, error) {
	if name != filepath.Base(name) || name == "." || name == ".." {
		return "", httpx.BadRequest("%q is not a snapshot name", name)
	}
	return filepath.Join(s.dir, name), nil
}
