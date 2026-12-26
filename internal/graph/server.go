package graph

import (
	"net/http"
	"strconv"

	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/notes"
)

type graphServer struct {
	db    *EdgeData
	notes *notes.NoteData
}

func Routes(mux *http.ServeMux, db *EdgeData, noteData *notes.NoteData) {
	server := &graphServer{db: db, notes: noteData}
	mux.HandleFunc("POST /v1/edges", server.linkNotes)
	mux.HandleFunc("DELETE /v1/edges", server.unlinkNotes)
	mux.HandleFunc("GET /v1/notes/{id}/graph", server.getGraph)
	mux.HandleFunc("GET /v1/relations", server.getRelations)
}

type linkRequest struct {
	From     model.NoteId   `json:"from"`
	To       model.NoteId   `json:"to"`
	Relation model.Relation `json:"relation"`
}

func (g *graphServer) linkNotes(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	var request linkRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if request.From == 0 || request.To == 0 {
		httpx.Fail(w, r, httpx.BadRequest("both from and to are required"))
		return
	}
	if err := g.db.LinkNotes(r.Context(), userId, request.From, request.To, request.Relation); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

// unlinkNotes takes its arguments as query parameters rather than a body,
// because a DELETE with a body is awkward for most clients to send.
func (g *graphServer) unlinkNotes(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	from, err := queryNoteId(r, "from")
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	to, err := queryNoteId(r, "to")
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	relationName := r.URL.Query().Get("relation")
	if relationName == "" {
		relationName = model.RelatesTo.String()
	}
	relation, err := model.ParseRelation(relationName)
	if err != nil {
		httpx.Fail(w, r, httpx.BadRequest("%v", err))
		return
	}
	if err := g.db.UnlinkNotes(r.Context(), userId, from, to, relation); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusNoContent, nil)
}

func queryNoteId(r *http.Request, name string) (model.NoteId, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, httpx.BadRequest("%s is required", name)
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, httpx.BadRequest("%s must be a positive integer, got %q", name, raw)
	}
	return model.NoteId(id), nil
}

type graphNode struct {
	notes.Note
	Depth int `json:"depth"`
}

type graphResponse struct {
	Root  model.NoteId `json:"root"`
	Nodes []graphNode  `json:"nodes"`
	Edges []Edge       `json:"edges"`
}

type graphSummaryResponse struct {
	Root  model.NoteId       `json:"root"`
	Nodes []GraphSummaryNode `json:"nodes"`
	Edges []Edge             `json:"edges"`
}

// getGraph returns the neighborhood with either full note content inlined
// (view=full, the default) or lightweight node summaries (view=summary).
func (g *graphServer) getGraph(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	noteId, err := httpx.PathId(r, "id")
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	depth, err := httpx.QueryInt(r, "depth", 1, 0, MaxDepth)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	view := r.URL.Query().Get("view")
	if view == "" {
		view = "full"
	}
	if view != "full" && view != "summary" {
		httpx.Fail(w, r, httpx.BadRequest("invalid view %q", view).WithHint(`valid views are "full" and "summary"`))
		return
	}

	nodes, edges, err := g.db.GetNeighborhood(r.Context(), userId, model.NoteId(noteId), depth)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}

	if view == "summary" {
		summaries, err := g.db.GetNodeSummaries(r.Context(), userId, nodes)
		if err != nil {
			httpx.Fail(w, r, err)
			return
		}
		response := graphSummaryResponse{
			Root:  model.NoteId(noteId),
			Nodes: []GraphSummaryNode{},
			Edges: []Edge{},
		}
		if summaries != nil {
			response.Nodes = summaries
		}
		if edges != nil {
			response.Edges = edges
		}
		httpx.WriteJSON(w, http.StatusOK, response)
		return
	}

	depthById := make(map[model.NoteId]int, len(nodes))
	noteIds := make([]model.NoteId, 0, len(nodes))
	for _, node := range nodes {
		depthById[node.NoteId] = node.Depth
		noteIds = append(noteIds, node.NoteId)
	}
	hydrated, err := g.notes.GetNotes(r.Context(), userId, noteIds)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}

	response := graphResponse{Root: model.NoteId(noteId), Nodes: []graphNode{}, Edges: []Edge{}}
	for _, note := range hydrated {
		response.Nodes = append(response.Nodes, graphNode{Note: note, Depth: depthById[note.NoteId]})
	}
	if edges != nil {
		response.Edges = edges
	}
	httpx.WriteJSON(w, http.StatusOK, response)
}

type getRelationsResponse struct {
	Relations []string `json:"relations"`
}

// getRelations exists so a caller can discover the valid relation names rather
// than guessing and taking a 400.
func (g *graphServer) getRelations(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, getRelationsResponse{Relations: model.RelationNames()})
}
