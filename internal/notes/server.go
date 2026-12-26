package notes

import (
	"net/http"
	"strings"

	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/namespaces"
)

type notesServer struct {
	db         *NoteData
	namespaces *namespaces.NamespaceData
}

func Routes(mux *http.ServeMux, db *NoteData, namespaceData *namespaces.NamespaceData) {
	server := &notesServer{db: db, namespaces: namespaceData}
	mux.HandleFunc("POST /v1/notes", server.createNote)
	mux.HandleFunc("POST /v1/notes/batch", server.batchNotes)
	mux.HandleFunc("GET /v1/notes/{id}", server.getNote)
	mux.HandleFunc("PATCH /v1/notes/{id}", server.updateNote)
	mux.HandleFunc("DELETE /v1/notes/{id}", server.deleteNote)
	mux.HandleFunc("POST /v1/notes/{id}/addendums", server.addAddendum)
	mux.HandleFunc("POST /v1/notes/{id}/restore", server.restoreNote)
	mux.HandleFunc("POST /v1/search", server.search)
}

type createNoteRequest struct {
	Namespace string   `json:"namespace"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Tags      []string `json:"tags"`
	Source    string   `json:"source"`
}

func validateNoteFields(title string, body string, tags []string) error {
	if strings.TrimSpace(title) == "" {
		return httpx.BadRequest("title is required").
			WithHint("the title is what trigram search matches against, so make it the sentence you'd search for")
	}
	if len(title) > MaxTitleBytes {
		return httpx.BadRequest("title is %d bytes, limit is %d", len(title), MaxTitleBytes)
	}
	if len(body) > MaxBodyBytes {
		return httpx.BadRequest("body is %d bytes, limit is %d", len(body), MaxBodyBytes)
	}
	return validateTags(tags)
}

func validateTags(tags []string) error {
	if len(tags) > MaxTags {
		return httpx.BadRequest("%d tags given, limit is %d", len(tags), MaxTags)
	}
	for _, tag := range tags {
		if len(tag) > MaxTagBytes {
			return httpx.BadRequest("tag %q is %d bytes, limit is %d", tag, len(tag), MaxTagBytes)
		}
	}
	return nil
}

type createNoteResponse struct {
	NoteId model.NoteId `json:"note_id"`
}

func (n *notesServer) createNote(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	var request createNoteRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if err := validateNoteFields(request.Title, request.Body, request.Tags); err != nil {
		httpx.Fail(w, r, err)
		return
	}

	// Only the default namespace is created on demand, and only for the caller
	// asking; any other name still has to be registered first.
	var namespaceId model.NamespaceId
	if request.Namespace == "" {
		namespaceId, err = n.namespaces.EnsureDefault(r.Context(), userId)
	} else {
		namespaceId, err = n.namespaces.ResolveName(r.Context(), userId, request.Namespace)
	}
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}

	newNoteId, err := n.db.CreateNote(
		r.Context(),
		userId,
		namespaceId,
		strings.TrimSpace(request.Title),
		request.Body,
		request.Tags,
		request.Source,
	)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, createNoteResponse{NoteId: newNoteId})
}

func (n *notesServer) getNote(w http.ResponseWriter, r *http.Request) {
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
	note, err := n.db.GetNote(r.Context(), userId, model.NoteId(noteId))
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, note)
}

// updateNoteRequest carries only tags. Title, body and source are immutable
// once written -- a correction is appended with POST /v1/notes/{id}/addendums
// instead, so the store never loses what was believed at the time.
type updateNoteRequest struct {
	Tags *[]string `json:"tags"`
}

func (n *notesServer) updateNote(w http.ResponseWriter, r *http.Request) {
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
	var request updateNoteRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if request.Tags == nil {
		httpx.Fail(w, r, httpx.BadRequest("nothing to update").
			WithHint("tags is the only mutable field; to correct a note's content POST to /v1/notes/%d/addendums", noteId))
		return
	}
	if err := validateTags(*request.Tags); err != nil {
		httpx.Fail(w, r, err)
		return
	}

	note, err := n.db.UpdateNote(r.Context(), userId, model.NoteId(noteId), NotePatch{Tags: request.Tags})
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, note)
}

type addAddendumRequest struct {
	Content string `json:"content"`
}

// addAddendum appends a dated correction. The response is the note as it now
// reads, so a caller never has to re-fetch to see the result.
func (n *notesServer) addAddendum(w http.ResponseWriter, r *http.Request) {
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
	var request addAddendumRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if strings.TrimSpace(request.Content) == "" {
		httpx.Fail(w, r, httpx.BadRequest("content is required"))
		return
	}
	if len(request.Content) > MaxAddendumBytes {
		httpx.Fail(w, r, httpx.BadRequest(
			"content is %d bytes, limit is %d", len(request.Content), MaxAddendumBytes))
		return
	}

	note, err := n.db.AddAddendum(r.Context(), userId, model.NoteId(noteId), request.Content)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, note)
}

func (n *notesServer) deleteNote(w http.ResponseWriter, r *http.Request) {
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
	purge, err := httpx.QueryBool(r, "purge")
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}

	if purge {
		if err := n.db.PurgeNote(r.Context(), userId, model.NoteId(noteId)); err != nil {
			httpx.Fail(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusNoContent, nil)
		return
	}

	note, err := n.db.SetArchived(r.Context(), userId, model.NoteId(noteId), true)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, note)
}

func (n *notesServer) restoreNote(w http.ResponseWriter, r *http.Request) {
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
	note, err := n.db.SetArchived(r.Context(), userId, model.NoteId(noteId), false)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, note)
}

type searchRequest struct {
	Query             string   `json:"query"`
	Namespaces        []string `json:"namespaces"`
	ExcludeNamespaces []string `json:"exclude_namespaces"`
	Tags              []string `json:"tags"`
	Depth             *int     `json:"depth"`
	Limit             *int     `json:"limit"`
	IncludeArchived   bool     `json:"include_archived"`
	View              string   `json:"view"`
}

type searchResponse struct {
	Results []SearchResult `json:"results"`
}

func (n *notesServer) search(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	var request searchRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}

	view, err := ParseSearchView(request.View)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}

	// Expansion defaults on at one hop: following an edge from a note that
	// matched is the behaviour that saves the caller a second round trip.
	depth := 1
	if request.Depth != nil {
		depth = *request.Depth
	}
	if depth < 0 || depth > MaxDepth {
		httpx.Fail(w, r, httpx.BadRequest("depth must be between 0 and %d, got %d", MaxDepth, depth))
		return
	}
	limit := DefaultLimit
	if request.Limit != nil {
		limit = *request.Limit
	}
	if limit < 1 || limit > MaxLimit {
		httpx.Fail(w, r, httpx.BadRequest("limit must be between 1 and %d, got %d", MaxLimit, limit))
		return
	}

	var namespaceIds []model.NamespaceId
	var excludeNamespaceIds []model.NamespaceId
	if len(request.Namespaces) > 0 || len(request.ExcludeNamespaces) > 0 {
		all, err := n.namespaces.GetNamespaces(r.Context(), userId)
		if err != nil {
			httpx.Fail(w, r, err)
			return
		}
		byName := make(map[string]model.NamespaceId, len(all))
		for _, ns := range all {
			byName[ns.Name] = ns.NamespaceId
		}

		if len(request.Namespaces) > 0 {
			var missing []string
			for _, name := range request.Namespaces {
				id, ok := byName[name]
				if !ok {
					// The default namespace is created lazily on first write, so
					// searching for it before writing anything should return []
					// rather than an error.
					if name == namespaces.DefaultName {
						continue
					}
					missing = append(missing, name)
					continue
				}
				namespaceIds = append(namespaceIds, id)
			}
			if len(missing) > 0 {
				httpx.Fail(w, r, httpx.BadRequest("unknown namespace(s): %v", missing).
					WithHint("namespaces must be created before use; POST /v1/namespaces {\"name\": %q} first, or GET /v1/namespaces to see what exists", missing[0]))
				return
			}
			if len(namespaceIds) == 0 {
				httpx.WriteJSON(w, http.StatusOK, searchResponse{Results: []SearchResult{}})
				return
			}
		}

		for _, name := range request.ExcludeNamespaces {
			if id, ok := byName[name]; ok {
				excludeNamespaceIds = append(excludeNamespaceIds, id)
			}
		}
	}

	results, err := n.db.Search(r.Context(), userId, SearchQuery{
		Query:               strings.TrimSpace(request.Query),
		NamespaceIds:        namespaceIds,
		ExcludeNamespaceIds: excludeNamespaceIds,
		Tags:                request.Tags,
		Depth:               depth,
		Limit:               limit,
		IncludeArchived:     request.IncludeArchived,
		View:                view,
	})
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if results == nil {
		results = []SearchResult{}
	}
	httpx.WriteJSON(w, http.StatusOK, searchResponse{Results: results})
}
