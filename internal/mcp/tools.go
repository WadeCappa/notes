package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"strings"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/notes"
)

const (
	defaultSearchDepth = 1
	defaultSearchLimit = 15
	defaultSearchView  = "summary"
	defaultGraphDepth  = 1
	defaultGraphView   = "summary"

	maxTraversalDepth = 3
	maxSearchLimit    = 100
	maxBatchNoteIDs   = 100
	maxConsolidateIDs = 20
)

var (
	searchViews = []string{"summary", "compact", "full"}
	graphViews  = []string{"summary", "full"}
)

type toolInputError struct {
	message string
}

func (e *toolInputError) Error() string { return e.message }

func badToolInput(format string, args ...any) error {
	return &toolInputError{message: fmt.Sprintf(format, args...)}
}

func decodeToolArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return badToolInput("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return badToolInput("invalid arguments: %v", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return badToolInput("invalid arguments: unexpected trailing data")
	}
	return nil
}

func nonNilSliceResult(v any) any {
	if v == nil {
		return []any{}
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice && rv.IsNil() {
		return []any{}
	}
	return v
}

func containsString(allowed []string, value string) bool {
	for _, candidate := range allowed {
		if candidate == value {
			return true
		}
	}
	return false
}

func toolDefinitions() []toolDefinition {
	relations := model.RelationNames()
	return []toolDefinition{
		{
			Name:        "list_namespaces",
			Description: "List the caller's namespaces with active and archived note counts.",
			InputSchema: jsonSchema{
				Type:                 "object",
				Properties:           map[string]any{},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "create_namespace",
			Description: "Create a new namespace before storing notes in it.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"name":        map[string]any{"type": "string", "minLength": 1, "description": "Unique namespace name."},
					"description": map[string]any{"type": "string", "description": "Optional description of what belongs in this namespace."},
				},
				Required:             []string{"name"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "search_notes",
			Description: "Search notes using hybrid full-text/trigram/addendum ranking with graph expansion, or browse recent notes when query is empty. Defaults to view='summary' to save tokens.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"query":              map[string]any{"type": "string", "description": "Search text. Omit or pass empty string to browse most recently active notes."},
					"namespaces":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Restrict matching notes to these namespaces."},
					"exclude_namespaces": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exclude these namespaces (e.g. ['scratch'] to filter out noisy ephemeral notes)."},
					"tags":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Require notes to carry all specified tags."},
					"depth":              map[string]any{"type": "integer", "minimum": 0, "maximum": maxTraversalDepth, "default": defaultSearchDepth, "description": "Graph expansion hops from matched notes (0..3)."},
					"limit":              map[string]any{"type": "integer", "minimum": 1, "maximum": maxSearchLimit, "default": defaultSearchLimit, "description": "Maximum results to return (1..100)."},
					"view":               map[string]any{"type": "string", "enum": searchViews, "default": defaultSearchView, "description": "Detail level: summary (default), compact, or full."},
					"include_archived":   map[string]any{"type": "boolean", "default": false, "description": "Include soft-archived notes."},
				},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "get_note",
			Description: "Fetch one full note with all of its dated addendums.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_id": map[string]any{"type": "integer", "minimum": 1, "description": "ID of the note to retrieve."},
				},
				Required:             []string{"note_id"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "get_notes_batch",
			Description: "Fetch up to 100 full notes with their addendums in one round trip.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer", "minimum": 1},
						"minItems":    1,
						"maxItems":    maxBatchNoteIDs,
						"description": "Note IDs to hydrate (1..100 positive integers).",
					},
				},
				Required:             []string{"note_ids"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "create_note",
			Description: "Create an immutable note. Use add_addendum for later corrections.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"namespace": map[string]any{"type": "string", "description": "Target namespace name (defaults to 'default')."},
					"title":     map[string]any{"type": "string", "minLength": 1, "description": "Searchable title sentence."},
					"body":      map[string]any{"type": "string", "description": "Note body content."},
					"tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional retrieval tags."},
					"source":    map[string]any{"type": "string", "description": "Optional provenance label or URL."},
				},
				Required:             []string{"title"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "add_addendum",
			Description: "Append a dated correction or addition to a note and return the updated note.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_id": map[string]any{"type": "integer", "minimum": 1, "description": "ID of the note to update."},
					"content": map[string]any{"type": "string", "minLength": 1, "description": "Correction or addition text."},
				},
				Required:             []string{"note_id", "content"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "update_note_tags",
			Description: "Replace the tag list on a note and return the updated note.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_id": map[string]any{"type": "integer", "minimum": 1, "description": "ID of the note to re-tag."},
					"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Complete replacement tag list (pass [] to clear)."},
				},
				Required:             []string{"note_id", "tags"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "archive_note",
			Description: "Soft-archive a note so it drops out of default search without permanently purging it.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_id": map[string]any{"type": "integer", "minimum": 1, "description": "ID of the note to archive."},
				},
				Required:             []string{"note_id"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "restore_note",
			Description: "Restore a previously archived note to active search.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_id": map[string]any{"type": "integer", "minimum": 1, "description": "ID of the note to restore."},
				},
				Required:             []string{"note_id"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "link_notes",
			Description: "Create a directed edge from one note to another.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"from":     map[string]any{"type": "integer", "minimum": 1, "description": "Source note ID."},
					"to":       map[string]any{"type": "integer", "minimum": 1, "description": "Destination note ID."},
					"relation": map[string]any{"type": "string", "enum": relations, "description": "Edge relation type."},
				},
				Required:             []string{"from", "to", "relation"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "unlink_notes",
			Description: "Remove a directed edge between two notes.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"from":     map[string]any{"type": "integer", "minimum": 1, "description": "Source note ID."},
					"to":       map[string]any{"type": "integer", "minimum": 1, "description": "Destination note ID."},
					"relation": map[string]any{"type": "string", "enum": relations, "default": model.RelatesTo.String(), "description": "Edge relation type (default 'relates_to')."},
				},
				Required:             []string{"from", "to"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "get_note_graph",
			Description: "Inspect the neighborhood cluster of notes and edges around a root note. Defaults to view='summary'.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"note_id": map[string]any{"type": "integer", "minimum": 1, "description": "Root note ID."},
					"depth":   map[string]any{"type": "integer", "minimum": 0, "maximum": maxTraversalDepth, "default": defaultGraphDepth, "description": "Traversal hops (0..3)."},
					"view":    map[string]any{"type": "string", "enum": graphViews, "default": defaultGraphView, "description": "Detail level: summary (default) or full."},
				},
				Required:             []string{"note_id"},
				AdditionalProperties: false,
			},
		},
		{
			Name:        "consolidate_note",
			Description: "Create a consolidated note replacing 1..20 existing notes, link it via 'supersedes' to each old note, and optionally archive the old notes (default true). Verifies all old_note_ids exist before creating anything.",
			InputSchema: jsonSchema{
				Type: "object",
				Properties: map[string]any{
					"old_note_ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer", "minimum": 1},
						"minItems":    1,
						"maxItems":    maxConsolidateIDs,
						"description": "Existing note IDs to supersede (1..20 positive integers).",
					},
					"namespace":   map[string]any{"type": "string", "description": "Target namespace name (defaults to 'default')."},
					"title":       map[string]any{"type": "string", "minLength": 1, "description": "Title of the consolidated note."},
					"body":        map[string]any{"type": "string", "minLength": 1, "description": "Consolidated body content."},
					"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional tags for the consolidated note."},
					"source":      map[string]any{"type": "string", "description": "Optional provenance label or URL."},
					"archive_old": map[string]any{"type": "boolean", "default": true, "description": "Whether to soft-archive the superseded notes (default true)."},
				},
				Required:             []string{"old_note_ids", "title", "body"},
				AdditionalProperties: false,
			},
		},
	}
}

type listNamespacesResult struct {
	Namespaces []NamespaceInfo `json:"namespaces"`
}

type createNoteResult struct {
	NoteId model.NoteId `json:"note_id"`
}

type linkResult struct {
	From     model.NoteId `json:"from"`
	To       model.NoteId `json:"to"`
	Relation string       `json:"relation"`
}

type unlinkResult struct {
	From     model.NoteId `json:"from"`
	To       model.NoteId `json:"to"`
	Relation string       `json:"relation"`
	Unlinked bool         `json:"unlinked"`
}

type consolidateNoteResult struct {
	NoteId        model.NoteId   `json:"note_id"`
	SupersededIds []model.NoteId `json:"superseded_ids"`
	ArchivedIds   []model.NoteId `json:"archived_ids"`
}

func (s *server) dispatchTool(ctx context.Context, userId auth.UserId, name string, rawArgs json.RawMessage) (any, bool, error) {
	switch name {
	case "list_namespaces":
		res, err := s.toolListNamespaces(ctx, userId, rawArgs)
		return res, true, err
	case "create_namespace":
		res, err := s.toolCreateNamespace(ctx, userId, rawArgs)
		return res, true, err
	case "search_notes":
		res, err := s.toolSearchNotes(ctx, userId, rawArgs)
		return res, true, err
	case "get_note":
		res, err := s.toolGetNote(ctx, userId, rawArgs)
		return res, true, err
	case "get_notes_batch":
		res, err := s.toolGetNotesBatch(ctx, userId, rawArgs)
		return res, true, err
	case "create_note":
		res, err := s.toolCreateNote(ctx, userId, rawArgs)
		return res, true, err
	case "add_addendum":
		res, err := s.toolAddAddendum(ctx, userId, rawArgs)
		return res, true, err
	case "update_note_tags":
		res, err := s.toolUpdateNoteTags(ctx, userId, rawArgs)
		return res, true, err
	case "archive_note":
		res, err := s.toolArchiveNote(ctx, userId, rawArgs)
		return res, true, err
	case "restore_note":
		res, err := s.toolRestoreNote(ctx, userId, rawArgs)
		return res, true, err
	case "link_notes":
		res, err := s.toolLinkNotes(ctx, userId, rawArgs)
		return res, true, err
	case "unlink_notes":
		res, err := s.toolUnlinkNotes(ctx, userId, rawArgs)
		return res, true, err
	case "get_note_graph":
		res, err := s.toolGetNoteGraph(ctx, userId, rawArgs)
		return res, true, err
	case "consolidate_note":
		res, err := s.toolConsolidateNote(ctx, userId, rawArgs)
		return res, true, err
	default:
		return nil, false, nil
	}
}

func (s *server) toolResponse(name string, data any, err error) (any, *rpcError) {
	if err != nil {
		var inputErr *toolInputError
		if errors.As(err, &inputErr) {
			return errorToolResult(inputErr.Error()), nil
		}
		var apiErr *httpx.Error
		if errors.As(err, &apiErr) {
			if apiErr.Status >= http.StatusInternalServerError {
				log.Printf("mcp tool %s: %v", name, err)
				return nil, &rpcError{Code: errCodeInternal, Message: "internal error"}
			}
			msg := apiErr.Message
			if apiErr.Hint != "" {
				msg = fmt.Sprintf("%s\nhint: %s", msg, apiErr.Hint)
			}
			return errorToolResult(msg), nil
		}
		log.Printf("mcp tool %s: %v", name, err)
		return nil, &rpcError{Code: errCodeInternal, Message: "internal error"}
	}
	encoded, marshalErr := json.Marshal(data)
	if marshalErr != nil {
		log.Printf("mcp tool %s: encoding result: %v", name, marshalErr)
		return nil, &rpcError{Code: errCodeInternal, Message: "internal error"}
	}
	return toolResult{
		Content: []contentItem{{Type: "text", Text: string(encoded)}},
	}, nil
}

func (s *server) toolListNamespaces(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct{}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	list, err := s.backend.ListNamespaces(ctx, userId)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []NamespaceInfo{}
	}
	return listNamespacesResult{Namespaces: list}, nil
}

func (s *server) toolCreateNamespace(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return nil, badToolInput("name is required")
	}
	return s.backend.CreateNamespace(ctx, userId, name, args.Description)
}

func (s *server) toolSearchNotes(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Query             string   `json:"query"`
		Namespaces        []string `json:"namespaces"`
		ExcludeNamespaces []string `json:"exclude_namespaces"`
		Tags              []string `json:"tags"`
		Depth             *int     `json:"depth"`
		Limit             *int     `json:"limit"`
		View              string   `json:"view"`
		IncludeArchived   bool     `json:"include_archived"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	depth := defaultSearchDepth
	if args.Depth != nil {
		depth = *args.Depth
	}
	if depth < 0 || depth > maxTraversalDepth {
		return nil, badToolInput("depth must be between 0 and %d, got %d", maxTraversalDepth, depth)
	}
	limit := defaultSearchLimit
	if args.Limit != nil {
		limit = *args.Limit
	}
	if limit < 1 || limit > maxSearchLimit {
		return nil, badToolInput("limit must be between 1 and %d, got %d", maxSearchLimit, limit)
	}
	view := args.View
	if view == "" {
		view = defaultSearchView
	}
	if !containsString(searchViews, view) {
		return nil, badToolInput("view must be one of %v, got %q", searchViews, view)
	}
	res, err := s.backend.SearchNotes(ctx, userId, SearchParams{
		Query:             strings.TrimSpace(args.Query),
		Namespaces:        args.Namespaces,
		ExcludeNamespaces: args.ExcludeNamespaces,
		Tags:              args.Tags,
		Depth:             depth,
		Limit:             limit,
		IncludeArchived:   args.IncludeArchived,
		View:              view,
	})
	if err != nil {
		return nil, err
	}
	return nonNilSliceResult(res), nil
}

func (s *server) toolGetNote(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteId model.NoteId `json:"note_id"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.NoteId == 0 {
		return nil, badToolInput("note_id is required and must be a positive integer")
	}
	return s.backend.GetNote(ctx, userId, args.NoteId)
}

func (s *server) toolGetNotesBatch(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteIds []model.NoteId `json:"note_ids"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if len(args.NoteIds) == 0 {
		return nil, badToolInput("note_ids is required and must contain at least 1 positive integer")
	}
	if len(args.NoteIds) > maxBatchNoteIDs {
		return nil, badToolInput("note_ids accepts at most %d ids, got %d", maxBatchNoteIDs, len(args.NoteIds))
	}
	for _, id := range args.NoteIds {
		if id == 0 {
			return nil, badToolInput("every note_id must be a positive integer")
		}
	}
	res, err := s.backend.GetNotesBatch(ctx, userId, args.NoteIds)
	if err != nil {
		return nil, err
	}
	return nonNilSliceResult(res), nil
}

func (s *server) toolCreateNote(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Namespace string   `json:"namespace"`
		Title     string   `json:"title"`
		Body      string   `json:"body"`
		Tags      []string `json:"tags"`
		Source    string   `json:"source"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if err := notes.ValidateNoteFields(args.Title, args.Body, args.Tags); err != nil {
		return nil, err
	}
	title := strings.TrimSpace(args.Title)
	noteId, err := s.backend.CreateNote(ctx, userId, strings.TrimSpace(args.Namespace), title, args.Body, args.Tags, args.Source)
	if err != nil {
		return nil, err
	}
	return createNoteResult{NoteId: noteId}, nil
}

func (s *server) toolAddAddendum(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteId  model.NoteId `json:"note_id"`
		Content string       `json:"content"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.NoteId == 0 {
		return nil, badToolInput("note_id is required and must be a positive integer")
	}
	if err := notes.ValidateAddendumContent(args.Content); err != nil {
		return nil, err
	}
	return s.backend.AddAddendum(ctx, userId, args.NoteId, args.Content)
}

func (s *server) toolUpdateNoteTags(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteId model.NoteId `json:"note_id"`
		Tags   *[]string    `json:"tags"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.NoteId == 0 {
		return nil, badToolInput("note_id is required and must be a positive integer")
	}
	if args.Tags == nil {
		return nil, badToolInput("tags is required (pass [] to clear tags)")
	}
	if err := notes.ValidateTags(*args.Tags); err != nil {
		return nil, err
	}
	return s.backend.UpdateNoteTags(ctx, userId, args.NoteId, *args.Tags)
}

func (s *server) toolArchiveNote(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteId model.NoteId `json:"note_id"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.NoteId == 0 {
		return nil, badToolInput("note_id is required and must be a positive integer")
	}
	return s.backend.ArchiveNote(ctx, userId, args.NoteId)
}

func (s *server) toolRestoreNote(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteId model.NoteId `json:"note_id"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.NoteId == 0 {
		return nil, badToolInput("note_id is required and must be a positive integer")
	}
	return s.backend.RestoreNote(ctx, userId, args.NoteId)
}

func (s *server) toolLinkNotes(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		From     model.NoteId `json:"from"`
		To       model.NoteId `json:"to"`
		Relation string       `json:"relation"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.From == 0 || args.To == 0 {
		return nil, badToolInput("both from and to are required positive integers")
	}
	if args.From == args.To {
		return nil, badToolInput("a note cannot be linked to itself")
	}
	if args.Relation == "" {
		return nil, badToolInput("relation is required; want one of %v", model.RelationNames())
	}
	relation, err := model.ParseRelation(args.Relation)
	if err != nil {
		return nil, badToolInput("%v", err)
	}
	if err := s.backend.LinkNotes(ctx, userId, args.From, args.To, relation); err != nil {
		return nil, err
	}
	return linkResult{From: args.From, To: args.To, Relation: relation.String()}, nil
}

func (s *server) toolUnlinkNotes(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		From     model.NoteId `json:"from"`
		To       model.NoteId `json:"to"`
		Relation string       `json:"relation"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.From == 0 || args.To == 0 {
		return nil, badToolInput("both from and to are required positive integers")
	}
	relationName := args.Relation
	if relationName == "" {
		relationName = model.RelatesTo.String()
	}
	relation, err := model.ParseRelation(relationName)
	if err != nil {
		return nil, badToolInput("%v", err)
	}
	if err := s.backend.UnlinkNotes(ctx, userId, args.From, args.To, relation); err != nil {
		return nil, err
	}
	return unlinkResult{From: args.From, To: args.To, Relation: relation.String(), Unlinked: true}, nil
}

func (s *server) toolGetNoteGraph(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		NoteId model.NoteId `json:"note_id"`
		Depth  *int         `json:"depth"`
		View   string       `json:"view"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.NoteId == 0 {
		return nil, badToolInput("note_id is required and must be a positive integer")
	}
	depth := defaultGraphDepth
	if args.Depth != nil {
		depth = *args.Depth
	}
	if depth < 0 || depth > maxTraversalDepth {
		return nil, badToolInput("depth must be between 0 and %d, got %d", maxTraversalDepth, depth)
	}
	view := args.View
	if view == "" {
		view = defaultGraphView
	}
	if !containsString(graphViews, view) {
		return nil, badToolInput("view must be one of %v, got %q", graphViews, view)
	}
	return s.backend.GetNoteGraph(ctx, userId, GraphParams{
		NoteId: args.NoteId,
		Depth:  depth,
		View:   view,
	})
}

func (s *server) toolConsolidateNote(ctx context.Context, userId auth.UserId, rawArgs json.RawMessage) (any, error) {
	var args struct {
		OldNoteIds []model.NoteId `json:"old_note_ids"`
		Namespace  string         `json:"namespace"`
		Title      string         `json:"title"`
		Body       string         `json:"body"`
		Tags       []string       `json:"tags"`
		Source     string         `json:"source"`
		ArchiveOld *bool          `json:"archive_old"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if len(args.OldNoteIds) == 0 {
		return nil, badToolInput("old_note_ids is required and must contain at least 1 positive integer")
	}
	if len(args.OldNoteIds) > maxConsolidateIDs {
		return nil, badToolInput("old_note_ids accepts at most %d ids, got %d", maxConsolidateIDs, len(args.OldNoteIds))
	}
	oldIds := make([]model.NoteId, 0, len(args.OldNoteIds))
	seen := make(map[model.NoteId]struct{}, len(args.OldNoteIds))
	for _, id := range args.OldNoteIds {
		if id == 0 {
			return nil, badToolInput("every id in old_note_ids must be a positive integer")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		oldIds = append(oldIds, id)
	}
	if err := notes.ValidateNoteFields(args.Title, args.Body, args.Tags); err != nil {
		return nil, err
	}
	title := strings.TrimSpace(args.Title)
	if strings.TrimSpace(args.Body) == "" {
		return nil, badToolInput("body is required")
	}
	archiveOld := true
	if args.ArchiveOld != nil {
		archiveOld = *args.ArchiveOld
	}

	// Verify every old note exists and belongs to userId before creating the
	// replacement note so a missing or cross-tenant ID never leaves an orphan.
	for _, oldId := range oldIds {
		note, err := s.backend.GetNote(ctx, userId, oldId)
		if err != nil {
			return nil, err
		}
		if note == nil {
			return nil, httpx.NotFound("no note with id %d", oldId)
		}
	}

	newId, err := s.backend.CreateNote(ctx, userId, strings.TrimSpace(args.Namespace), title, args.Body, args.Tags, args.Source)
	if err != nil {
		return nil, err
	}

	supersededIds := make([]model.NoteId, 0, len(oldIds))
	for _, oldId := range oldIds {
		if err := s.backend.LinkNotes(ctx, userId, newId, oldId, model.Supersedes); err != nil {
			return nil, annotateAfterCreate(newId, fmt.Sprintf("linking supersedes -> %d", oldId), err)
		}
		supersededIds = append(supersededIds, oldId)
	}

	archivedIds := make([]model.NoteId, 0, len(oldIds))
	if archiveOld {
		for _, oldId := range oldIds {
			if _, err := s.backend.ArchiveNote(ctx, userId, oldId); err != nil {
				return nil, annotateAfterCreate(newId, fmt.Sprintf("archiving note %d", oldId), err)
			}
			archivedIds = append(archivedIds, oldId)
		}
	}

	return consolidateNoteResult{
		NoteId:        newId,
		SupersededIds: supersededIds,
		ArchivedIds:   archivedIds,
	}, nil
}

func annotateAfterCreate(newId model.NoteId, step string, err error) error {
	var apiErr *httpx.Error
	if errors.As(err, &apiErr) && apiErr.Status < http.StatusInternalServerError {
		return &httpx.Error{
			Status:  apiErr.Status,
			Message: fmt.Sprintf("new note %d was created, but %s failed: %s", newId, step, apiErr.Message),
			Hint:    apiErr.Hint,
		}
	}
	return fmt.Errorf("new note %d was created, but %s failed: %w", newId, step, err)
}
