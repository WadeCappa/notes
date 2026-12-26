package notes

import (
	"net/http"

	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
)

// MaxBatchNotes bounds a single POST /v1/notes/batch lookup so callers cannot
// request an unbounded number of full note bodies in one round trip.
const MaxBatchNotes = 100

type batchNotesRequest struct {
	NoteIds []model.NoteId `json:"note_ids"`
}

type batchNotesResponse struct {
	Notes []Note `json:"notes"`
}

// NormalizeBatchNoteIds validates a batch note lookup request and deduplicates
// IDs while preserving first-seen order.
func NormalizeBatchNoteIds(ids []model.NoteId) ([]model.NoteId, error) {
	if len(ids) == 0 {
		return nil, httpx.BadRequest("note_ids is required").
			WithHint("pass between 1 and %d note IDs in note_ids, e.g. {\"note_ids\": [101, 102]}", MaxBatchNotes)
	}
	if len(ids) > MaxBatchNotes {
		return nil, httpx.BadRequest("%d note_ids given, limit is %d", len(ids), MaxBatchNotes).
			WithHint("split requests into batches of at most %d note IDs", MaxBatchNotes)
	}
	seen := make(map[model.NoteId]struct{}, len(ids))
	unique := make([]model.NoteId, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, httpx.BadRequest("note_ids must contain positive integers; got 0").
				WithHint("note IDs start at 1; remove 0 values from note_ids")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique, nil
}

// batchNotes fetches multiple notes for the caller in one round trip,
// preserving first-seen request order. Missing IDs and IDs owned by other
// tenants are silently omitted.
func (n *notesServer) batchNotes(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	var request batchNotesRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	uniqueIds, err := NormalizeBatchNoteIds(request.NoteIds)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	notes, err := n.db.GetNotes(r.Context(), userId, uniqueIds)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if notes == nil {
		notes = []Note{}
	}
	httpx.WriteJSON(w, http.StatusOK, batchNotesResponse{Notes: notes})
}
