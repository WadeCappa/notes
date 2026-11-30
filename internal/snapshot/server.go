package snapshot

import (
	"net/http"

	"github.com/WadeCappa/notes/internal/httpx"
)

type snapshotServer struct {
	snapshotter *Snapshotter
}

// Routes exposes taking and listing snapshots. Both act on the whole store
// rather than one tenant's notes, so the caller must mount them behind the
// operator token — a user token must never reach them, or one tenant could read
// how large every other tenant's store is and write backups of it on demand.
//
// Restoring is deliberately absent even for an operator: it rewrites every
// tenant at once, which should require shell access rather than any HTTP
// credential.
func Routes(mux *http.ServeMux, snapshotter *Snapshotter) {
	server := &snapshotServer{snapshotter: snapshotter}
	mux.HandleFunc("GET /v1/snapshots", server.getSnapshots)
	mux.HandleFunc("POST /v1/snapshots", server.createSnapshot)
}

type getSnapshotsResponse struct {
	Snapshots []Info `json:"snapshots"`
}

func (s *snapshotServer) getSnapshots(w http.ResponseWriter, r *http.Request) {
	infos, err := s.snapshotter.List()
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, getSnapshotsResponse{Snapshots: infos})
}

func (s *snapshotServer) createSnapshot(w http.ResponseWriter, r *http.Request) {
	info, err := s.snapshotter.Create(r.Context())
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, info)
}
