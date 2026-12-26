// Package mcp implements a stateless Streamable HTTP Model Context Protocol
// (MCP) server exposing the notes service over JSON-RPC 2.0 at POST /mcp.
package mcp

import (
	"context"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/model"
)

// NamespaceInfo describes one of a caller's namespaces along with its active
// and archived note counts.
type NamespaceInfo struct {
	NamespaceId   model.NamespaceId `json:"namespace_id"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	NoteCount     int               `json:"note_count"`
	ArchivedCount int               `json:"archived_count"`
	CreatedTime   time.Time         `json:"created_time"`
}

// SearchParams configures a search or browse call on the Backend.
type SearchParams struct {
	Query             string
	Namespaces        []string
	ExcludeNamespaces []string
	Tags              []string
	Depth             int
	Limit             int
	IncludeArchived   bool
	View              string // "summary", "compact", "full"
}

// GraphParams configures a neighborhood traversal call on the Backend.
type GraphParams struct {
	NoteId model.NoteId
	Depth  int
	View   string // "summary", "full"
}

// Backend abstracts the notes, namespaces, and graph data layers so this
// package stays decoupled from concrete database implementations. Every method
// receives the authenticated caller's userId and must enforce tenant scoping,
// returning httpx.NotFound rather than forbidden for cross-tenant IDs.
type Backend interface {
	ListNamespaces(ctx context.Context, userId auth.UserId) ([]NamespaceInfo, error)
	CreateNamespace(ctx context.Context, userId auth.UserId, name, description string) (NamespaceInfo, error)
	SearchNotes(ctx context.Context, userId auth.UserId, params SearchParams) (any, error)
	GetNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error)
	GetNotesBatch(ctx context.Context, userId auth.UserId, noteIds []model.NoteId) (any, error)
	CreateNote(ctx context.Context, userId auth.UserId, namespace, title, body string, tags []string, source string) (model.NoteId, error)
	AddAddendum(ctx context.Context, userId auth.UserId, noteId model.NoteId, content string) (any, error)
	UpdateNoteTags(ctx context.Context, userId auth.UserId, noteId model.NoteId, tags []string) (any, error)
	ArchiveNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error)
	RestoreNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error)
	LinkNotes(ctx context.Context, userId auth.UserId, from, to model.NoteId, relation model.Relation) error
	UnlinkNotes(ctx context.Context, userId auth.UserId, from, to model.NoteId, relation model.Relation) error
	GetNoteGraph(ctx context.Context, userId auth.UserId, params GraphParams) (any, error)
}
