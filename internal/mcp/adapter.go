package mcp

import (
	"context"
	"strings"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/graph"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/namespaces"
	"github.com/WadeCappa/notes/internal/notes"
)

// Adapter implements Backend using the concrete notes, namespaces, and graph
// data layers.
type Adapter struct {
	notes      *notes.NoteData
	namespaces *namespaces.NamespaceData
	edges      *graph.EdgeData
}

var _ Backend = (*Adapter)(nil)

// NewAdapter constructs a Backend backed by the Postgres data layers.
func NewAdapter(noteData *notes.NoteData, namespaceData *namespaces.NamespaceData, edgeData *graph.EdgeData) *Adapter {
	return &Adapter{
		notes:      noteData,
		namespaces: namespaceData,
		edges:      edgeData,
	}
}

type searchNotesResponse struct {
	Results []notes.SearchResult `json:"results"`
}

type batchNotesResponse struct {
	Notes []notes.Note `json:"notes"`
}

type graphNode struct {
	notes.Note
	Depth int `json:"depth"`
}

type graphResponse struct {
	Root  model.NoteId `json:"root"`
	Nodes []graphNode  `json:"nodes"`
	Edges []graph.Edge `json:"edges"`
}

type graphSummaryResponse struct {
	Root  model.NoteId             `json:"root"`
	Nodes []graph.GraphSummaryNode `json:"nodes"`
	Edges []graph.Edge             `json:"edges"`
}

func (a *Adapter) ListNamespaces(ctx context.Context, userId auth.UserId) ([]NamespaceInfo, error) {
	list, err := a.namespaces.GetNamespaces(ctx, userId)
	if err != nil {
		return nil, err
	}
	out := make([]NamespaceInfo, 0, len(list))
	for _, ns := range list {
		out = append(out, NamespaceInfo{
			NamespaceId:   ns.NamespaceId,
			Name:          ns.Name,
			Description:   ns.Description,
			NoteCount:     ns.NoteCount,
			ArchivedCount: ns.ArchivedCount,
			CreatedTime:   ns.CreatedTime,
		})
	}
	return out, nil
}

func (a *Adapter) CreateNamespace(ctx context.Context, userId auth.UserId, name, description string) (NamespaceInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return NamespaceInfo{}, httpx.BadRequest("name is required")
	}
	ns, err := a.namespaces.CreateNamespaceRecord(ctx, userId, name, description)
	if err != nil {
		return NamespaceInfo{}, err
	}
	return NamespaceInfo{
		NamespaceId:   ns.NamespaceId,
		Name:          ns.Name,
		Description:   ns.Description,
		NoteCount:     ns.NoteCount,
		ArchivedCount: ns.ArchivedCount,
		CreatedTime:   ns.CreatedTime,
	}, nil
}

func (a *Adapter) SearchNotes(ctx context.Context, userId auth.UserId, params SearchParams) (any, error) {
	view, err := notes.ParseSearchView(params.View)
	if err != nil {
		return nil, err
	}
	if params.Depth < 0 || params.Depth > notes.MaxDepth {
		return nil, httpx.BadRequest("depth must be between 0 and %d, got %d", notes.MaxDepth, params.Depth)
	}
	limit := params.Limit
	if limit == 0 {
		limit = notes.DefaultLimit
	}
	if limit < 1 || limit > notes.MaxLimit {
		return nil, httpx.BadRequest("limit must be between 1 and %d, got %d", notes.MaxLimit, limit)
	}

	namespaceIds, excludeNamespaceIds, emptyMatch, err := a.namespaces.ResolveFilterNames(
		ctx, userId, params.Namespaces, params.ExcludeNamespaces,
	)
	if err != nil {
		return nil, err
	}
	if emptyMatch {
		return searchNotesResponse{Results: []notes.SearchResult{}}, nil
	}

	results, err := a.notes.Search(ctx, userId, notes.SearchQuery{
		Query:               strings.TrimSpace(params.Query),
		NamespaceIds:        namespaceIds,
		ExcludeNamespaceIds: excludeNamespaceIds,
		Tags:                params.Tags,
		Depth:               params.Depth,
		Limit:               limit,
		IncludeArchived:     params.IncludeArchived,
		View:                view,
	})
	if err != nil {
		return nil, err
	}
	if results == nil {
		results = []notes.SearchResult{}
	}
	return searchNotesResponse{Results: results}, nil
}

func (a *Adapter) GetNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error) {
	return a.notes.GetNote(ctx, userId, noteId)
}

func (a *Adapter) GetNotesBatch(ctx context.Context, userId auth.UserId, noteIds []model.NoteId) (any, error) {
	uniqueIds, err := notes.NormalizeBatchNoteIds(noteIds)
	if err != nil {
		return nil, err
	}
	found, err := a.notes.GetNotes(ctx, userId, uniqueIds)
	if err != nil {
		return nil, err
	}
	if found == nil {
		found = []notes.Note{}
	}
	return batchNotesResponse{Notes: found}, nil
}

func (a *Adapter) CreateNote(ctx context.Context, userId auth.UserId, namespace, title, body string, tags []string, source string) (model.NoteId, error) {
	if err := notes.ValidateNoteFields(title, body, tags); err != nil {
		return 0, err
	}
	namespace = strings.TrimSpace(namespace)
	var (
		namespaceId model.NamespaceId
		err         error
	)
	if namespace == "" {
		namespaceId, err = a.namespaces.EnsureDefault(ctx, userId)
	} else {
		namespaceId, err = a.namespaces.ResolveName(ctx, userId, namespace)
	}
	if err != nil {
		return 0, err
	}
	return a.notes.CreateNote(ctx, userId, namespaceId, strings.TrimSpace(title), body, tags, source)
}

func (a *Adapter) AddAddendum(ctx context.Context, userId auth.UserId, noteId model.NoteId, content string) (any, error) {
	if err := notes.ValidateAddendumContent(content); err != nil {
		return nil, err
	}
	return a.notes.AddAddendum(ctx, userId, noteId, content)
}

func (a *Adapter) UpdateNoteTags(ctx context.Context, userId auth.UserId, noteId model.NoteId, tags []string) (any, error) {
	if err := notes.ValidateTags(tags); err != nil {
		return nil, err
	}
	return a.notes.UpdateNote(ctx, userId, noteId, notes.NotePatch{Tags: &tags})
}

func (a *Adapter) ArchiveNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error) {
	return a.notes.SetArchived(ctx, userId, noteId, true)
}

func (a *Adapter) RestoreNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error) {
	return a.notes.SetArchived(ctx, userId, noteId, false)
}

func (a *Adapter) LinkNotes(ctx context.Context, userId auth.UserId, from, to model.NoteId, relation model.Relation) error {
	return a.edges.LinkNotes(ctx, userId, from, to, relation)
}

func (a *Adapter) UnlinkNotes(ctx context.Context, userId auth.UserId, from, to model.NoteId, relation model.Relation) error {
	return a.edges.UnlinkNotes(ctx, userId, from, to, relation)
}

func (a *Adapter) GetNoteGraph(ctx context.Context, userId auth.UserId, params GraphParams) (any, error) {
	if params.NoteId == 0 {
		return nil, httpx.BadRequest("note_id must be a positive integer")
	}
	if params.Depth < 0 || params.Depth > graph.MaxDepth {
		return nil, httpx.BadRequest("depth must be between 0 and %d, got %d", graph.MaxDepth, params.Depth)
	}
	view := params.View
	if view == "" {
		view = "full"
	}
	if view != "full" && view != "summary" {
		return nil, httpx.BadRequest("invalid view %q", view).WithHint(`valid views are "full" and "summary"`)
	}

	nodes, edges, err := a.edges.GetNeighborhood(ctx, userId, params.NoteId, params.Depth)
	if err != nil {
		return nil, err
	}
	if edges == nil {
		edges = []graph.Edge{}
	}

	if view == "summary" {
		summaries, err := a.edges.GetNodeSummaries(ctx, userId, nodes)
		if err != nil {
			return nil, err
		}
		if summaries == nil {
			summaries = []graph.GraphSummaryNode{}
		}
		return graphSummaryResponse{
			Root:  params.NoteId,
			Nodes: summaries,
			Edges: edges,
		}, nil
	}

	depthById := make(map[model.NoteId]int, len(nodes))
	noteIds := make([]model.NoteId, 0, len(nodes))
	for _, node := range nodes {
		depthById[node.NoteId] = node.Depth
		noteIds = append(noteIds, node.NoteId)
	}
	hydrated, err := a.notes.GetNotes(ctx, userId, noteIds)
	if err != nil {
		return nil, err
	}
	outNodes := make([]graphNode, 0, len(hydrated))
	for _, note := range hydrated {
		outNodes = append(outNodes, graphNode{Note: note, Depth: depthById[note.NoteId]})
	}
	return graphResponse{
		Root:  params.NoteId,
		Nodes: outNodes,
		Edges: edges,
	}, nil
}
