package namespaces

import (
	"net/http"
	"strings"

	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
)

type namespacesServer struct {
	db *NamespaceData
}

func Routes(mux *http.ServeMux, db *NamespaceData) {
	server := &namespacesServer{db: db}
	mux.HandleFunc("GET /v1/namespaces", server.getNamespaces)
	mux.HandleFunc("POST /v1/namespaces", server.createNamespace)
}

type createNamespaceRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type createNamespaceResponse struct {
	NamespaceId model.NamespaceId `json:"namespace_id"`
	Name        string            `json:"name"`
}

func (n *namespacesServer) createNamespace(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	var request createNamespaceRequest
	if err := httpx.DecodeJSON(r, &request); err != nil {
		httpx.Fail(w, r, err)
		return
	}
	name := strings.TrimSpace(request.Name)
	if name == "" {
		httpx.Fail(w, r, httpx.BadRequest("name is required"))
		return
	}

	newNamespaceId, err := n.db.CreateNamespace(r.Context(), userId, name, request.Description)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, createNamespaceResponse{
		NamespaceId: newNamespaceId,
		Name:        name,
	})
}

type getNamespacesResponse struct {
	Namespaces []Namespace `json:"namespaces"`
}

func (n *namespacesServer) getNamespaces(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	result, err := n.db.GetNamespaces(r.Context(), userId)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}
	if result == nil {
		result = []Namespace{}
	}
	httpx.WriteJSON(w, http.StatusOK, getNamespacesResponse{Namespaces: result})
}
