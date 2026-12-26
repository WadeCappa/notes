package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/notes"
)

type fakeNote struct {
	NoteId    model.NoteId `json:"note_id"`
	UserId    auth.UserId  `json:"-"`
	Namespace string       `json:"namespace"`
	Title     string       `json:"title"`
	Body      string       `json:"body"`
	Tags      []string     `json:"tags"`
	Source    string       `json:"source"`
	Archived  bool         `json:"archived"`
	Addendums []string     `json:"addendums"`
}

type fakeEdge struct {
	UserId   auth.UserId
	From     model.NoteId
	To       model.NoteId
	Relation model.Relation
}

type fakeBackend struct {
	mu sync.Mutex

	nextNSID   model.NamespaceId
	nextNoteID model.NoteId

	namespaces map[auth.UserId][]NamespaceInfo
	notes      map[model.NoteId]*fakeNote
	edges      []fakeEdge

	lastSearchParams map[auth.UserId]SearchParams
	lastGraphParams  map[auth.UserId]GraphParams
	seenUsers        map[string][]auth.UserId

	// Optional error hooks for testing error propagation and partial failures.
	listNamespacesErr error
	createNSErr       error
	searchErr         error
	getNoteErr        error
	getNotesBatchErr  error
	createNoteErr     error
	linkErr           error
	archiveErr        error
	graphErr          error
	nilBatchResult    bool
	nilSearchResult   bool
	nilGetNote        bool
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		nextNSID:         1,
		nextNoteID:       1,
		namespaces:       make(map[auth.UserId][]NamespaceInfo),
		notes:            make(map[model.NoteId]*fakeNote),
		lastSearchParams: make(map[auth.UserId]SearchParams),
		lastGraphParams:  make(map[auth.UserId]GraphParams),
		seenUsers:        make(map[string][]auth.UserId),
	}
}

func (f *fakeBackend) recordUser(op string, userId auth.UserId) {
	f.seenUsers[op] = append(f.seenUsers[op], userId)
}

func (f *fakeBackend) seedNote(userId auth.UserId, namespace, title, body string, tags []string) model.NoteId {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextNoteID
	f.nextNoteID++
	if namespace == "" {
		namespace = "default"
	}
	f.notes[id] = &fakeNote{
		NoteId:    id,
		UserId:    userId,
		Namespace: namespace,
		Title:     title,
		Body:      body,
		Tags:      slices.Clone(tags),
		Addendums: []string{},
	}
	return id
}

func (f *fakeBackend) cloneNote(n *fakeNote) fakeNote {
	cp := *n
	cp.Tags = slices.Clone(n.Tags)
	cp.Addendums = slices.Clone(n.Addendums)
	return cp
}

func (f *fakeBackend) ListNamespaces(ctx context.Context, userId auth.UserId) ([]NamespaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("list_namespaces", userId)
	if f.listNamespacesErr != nil {
		return nil, f.listNamespacesErr
	}
	list := f.namespaces[userId]
	if list == nil {
		return nil, nil
	}
	out := make([]NamespaceInfo, len(list))
	copy(out, list)
	return out, nil
}

func (f *fakeBackend) CreateNamespace(ctx context.Context, userId auth.UserId, name, description string) (NamespaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("create_namespace", userId)
	if f.createNSErr != nil {
		return NamespaceInfo{}, f.createNSErr
	}
	for _, existing := range f.namespaces[userId] {
		if existing.Name == name {
			return NamespaceInfo{}, httpx.Conflict("namespace %q already exists", name).WithHint("use list_namespaces to inspect existing namespaces")
		}
	}
	info := NamespaceInfo{
		NamespaceId: f.nextNSID,
		Name:        name,
		Description: description,
		CreatedTime: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	f.nextNSID++
	f.namespaces[userId] = append(f.namespaces[userId], info)
	return info, nil
}

func (f *fakeBackend) SearchNotes(ctx context.Context, userId auth.UserId, params SearchParams) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("search_notes", userId)
	f.lastSearchParams[userId] = params
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	if f.nilSearchResult {
		return nil, nil
	}
	results := make([]fakeNote, 0)
	for _, n := range f.notes {
		if n.UserId != userId {
			continue
		}
		if !params.IncludeArchived && n.Archived {
			continue
		}
		if len(params.ExcludeNamespaces) > 0 && slices.Contains(params.ExcludeNamespaces, n.Namespace) {
			continue
		}
		if len(params.Namespaces) > 0 && !slices.Contains(params.Namespaces, n.Namespace) {
			continue
		}
		results = append(results, f.cloneNote(n))
	}
	return map[string]any{
		"view":    params.View,
		"limit":   params.Limit,
		"depth":   params.Depth,
		"results": results,
	}, nil
}

func (f *fakeBackend) GetNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("get_note", userId)
	if f.getNoteErr != nil {
		return nil, f.getNoteErr
	}
	if f.nilGetNote {
		return nil, nil
	}
	n, ok := f.notes[noteId]
	if !ok || n.UserId != userId {
		return nil, httpx.NotFound("no note with id %d", noteId)
	}
	return f.cloneNote(n), nil
}

func (f *fakeBackend) GetNotesBatch(ctx context.Context, userId auth.UserId, noteIds []model.NoteId) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("get_notes_batch", userId)
	if f.getNotesBatchErr != nil {
		return nil, f.getNotesBatchErr
	}
	if f.nilBatchResult {
		return nil, nil
	}
	out := make([]fakeNote, 0, len(noteIds))
	for _, id := range noteIds {
		if n, ok := f.notes[id]; ok && n.UserId == userId {
			out = append(out, f.cloneNote(n))
		}
	}
	return out, nil
}

func (f *fakeBackend) CreateNote(ctx context.Context, userId auth.UserId, namespace, title, body string, tags []string, source string) (model.NoteId, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("create_note", userId)
	if f.createNoteErr != nil {
		return 0, f.createNoteErr
	}
	id := f.nextNoteID
	f.nextNoteID++
	if namespace == "" {
		namespace = "default"
	}
	f.notes[id] = &fakeNote{
		NoteId:    id,
		UserId:    userId,
		Namespace: namespace,
		Title:     title,
		Body:      body,
		Tags:      slices.Clone(tags),
		Source:    source,
		Addendums: []string{},
	}
	return id, nil
}

func (f *fakeBackend) AddAddendum(ctx context.Context, userId auth.UserId, noteId model.NoteId, content string) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("add_addendum", userId)
	n, ok := f.notes[noteId]
	if !ok || n.UserId != userId {
		return nil, httpx.NotFound("no note with id %d", noteId)
	}
	n.Addendums = append(n.Addendums, content)
	return f.cloneNote(n), nil
}

func (f *fakeBackend) UpdateNoteTags(ctx context.Context, userId auth.UserId, noteId model.NoteId, tags []string) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("update_note_tags", userId)
	n, ok := f.notes[noteId]
	if !ok || n.UserId != userId {
		return nil, httpx.NotFound("no note with id %d", noteId)
	}
	if tags == nil {
		tags = []string{}
	}
	n.Tags = slices.Clone(tags)
	return f.cloneNote(n), nil
}

func (f *fakeBackend) ArchiveNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("archive_note", userId)
	if f.archiveErr != nil {
		return nil, f.archiveErr
	}
	n, ok := f.notes[noteId]
	if !ok || n.UserId != userId {
		return nil, httpx.NotFound("no note with id %d", noteId)
	}
	n.Archived = true
	return f.cloneNote(n), nil
}

func (f *fakeBackend) RestoreNote(ctx context.Context, userId auth.UserId, noteId model.NoteId) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("restore_note", userId)
	n, ok := f.notes[noteId]
	if !ok || n.UserId != userId {
		return nil, httpx.NotFound("no note with id %d", noteId)
	}
	n.Archived = false
	return f.cloneNote(n), nil
}

func (f *fakeBackend) LinkNotes(ctx context.Context, userId auth.UserId, from, to model.NoteId, relation model.Relation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("link_notes", userId)
	if f.linkErr != nil {
		return f.linkErr
	}
	nFrom, ok1 := f.notes[from]
	nTo, ok2 := f.notes[to]
	if !ok1 || !ok2 || nFrom.UserId != userId || nTo.UserId != userId {
		return httpx.NotFound("one of note %d or %d does not exist", from, to)
	}
	edge := fakeEdge{UserId: userId, From: from, To: to, Relation: relation}
	if !slices.Contains(f.edges, edge) {
		f.edges = append(f.edges, edge)
	}
	return nil
}

func (f *fakeBackend) UnlinkNotes(ctx context.Context, userId auth.UserId, from, to model.NoteId, relation model.Relation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("unlink_notes", userId)
	for i, edge := range f.edges {
		if edge.UserId == userId && edge.From == from && edge.To == to && edge.Relation == relation {
			f.edges = slices.Delete(f.edges, i, i+1)
			return nil
		}
	}
	return httpx.NotFound("no %s edge from note %d to note %d", relation, from, to)
}

func (f *fakeBackend) GetNoteGraph(ctx context.Context, userId auth.UserId, params GraphParams) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordUser("get_note_graph", userId)
	f.lastGraphParams[userId] = params
	if f.graphErr != nil {
		return nil, f.graphErr
	}
	n, ok := f.notes[params.NoteId]
	if !ok || n.UserId != userId {
		return nil, httpx.NotFound("no note with id %d", params.NoteId)
	}
	return map[string]any{
		"root":  params.NoteId,
		"depth": params.Depth,
		"view":  params.View,
	}, nil
}

type staticAuthenticator struct {
	tokens map[string]auth.UserId
}

func (a staticAuthenticator) GetUserId(ctx context.Context, header string) (auth.UserId, error) {
	tok := auth.TrimBearer(header)
	if id, ok := a.tokens[tok]; ok {
		return id, nil
	}
	return 0, auth.ErrBadToken
}

func newTestMux(backend Backend) *http.ServeMux {
	mux := http.NewServeMux()
	Routes(mux, backend)
	return mux
}

func postMCP(t *testing.T, handler http.Handler, userId auth.UserId, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if userId != 0 {
		req = req.WithContext(auth.NewContext(req.Context(), userId))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func callRPC(t *testing.T, handler http.Handler, userId auth.UserId, id any, method string, params any) (*httptest.ResponseRecorder, rpcResponse) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if id != nil {
		payload["id"] = id
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	rec := postMCP(t, handler, userId, string(raw))
	var resp rpcResponse
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", rec.Body.String(), err)
		}
	}
	return rec, resp
}

func callTool(t *testing.T, handler http.Handler, userId auth.UserId, name string, args any) (toolResult, *rpcError) {
	t.Helper()
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	rec, resp := callRPC(t, handler, userId, 1, "tools/call", params)
	if rec.Code != http.StatusOK {
		t.Fatalf("tool %s: status = %d, want 200 (body=%s)", name, rec.Code, rec.Body.String())
	}
	if resp.Error != nil {
		return toolResult{}, resp.Error
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("re-marshal tool result: %v", err)
	}
	var tr toolResult
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatalf("unmarshal tool result %s: %v", string(raw), err)
	}
	if len(tr.Content) != 1 || tr.Content[0].Type != "text" {
		t.Fatalf("tool %s: unexpected content %+v", name, tr.Content)
	}
	return tr, nil
}

func decodeToolJSON[T any](t *testing.T, tr toolResult) T {
	t.Helper()
	if tr.IsError {
		t.Fatalf("expected success tool result, got isError=true: %s", tr.Content[0].Text)
	}
	var out T
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal tool text %q: %v", tr.Content[0].Text, err)
	}
	return out
}

func TestHTTPMethodsAndAuth(t *testing.T) {
	backend := newFakeBackend()
	mux := newTestMux(backend)

	t.Run("GET returns 405 with Allow POST, DELETE", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "POST, DELETE" {
			t.Fatalf("Allow header = %q, want %q", got, "POST, DELETE")
		}
	})

	t.Run("DELETE returns 204", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
	})

	t.Run("POST without UserId fails 500", func(t *testing.T) {
		rec := postMCP(t, mux, 0, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("RequireUser integration", func(t *testing.T) {
		protected := httpx.RequireUser(staticAuthenticator{tokens: map[string]auth.UserId{"good": 7}}, mux)

		unauth := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		unauthRec := httptest.NewRecorder()
		protected.ServeHTTP(unauthRec, unauth)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth status = %d, want 401", unauthRec.Code)
		}

		authed := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		authed.Header.Set("Authorization", "Bearer good")
		authedRec := httptest.NewRecorder()
		protected.ServeHTTP(authedRec, authed)
		if authedRec.Code != http.StatusOK {
			t.Fatalf("authed status = %d, want 200", authedRec.Code)
		}
	})
}

func TestInitializeNotificationsAndPing(t *testing.T) {
	mux := newTestMux(newFakeBackend())

	versions := []struct {
		req  string
		want string
	}{
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"2024-11-05", "2024-11-05"},
		{"2099-01-01", "2025-03-26"},
		{"", "2025-03-26"},
	}
	for _, tc := range versions {
		t.Run("version_"+tc.req, func(t *testing.T) {
			params := map[string]any{}
			if tc.req != "" {
				params["protocolVersion"] = tc.req
			}
			rec, resp := callRPC(t, mux, 1, "init-1", "initialize", params)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if resp.Error != nil {
				t.Fatalf("unexpected error: %+v", resp.Error)
			}
			if string(resp.ID) != `"init-1"` {
				t.Fatalf("id = %s, want %q", resp.ID, "init-1")
			}
			raw, _ := json.Marshal(resp.Result)
			var initRes initializeResult
			if err := json.Unmarshal(raw, &initRes); err != nil {
				t.Fatalf("unmarshal init result: %v", err)
			}
			if initRes.ProtocolVersion != tc.want {
				t.Fatalf("protocolVersion = %q, want %q", initRes.ProtocolVersion, tc.want)
			}
			if initRes.Capabilities.Tools == nil || initRes.Capabilities.Tools.ListChanged {
				t.Fatalf("capabilities.tools = %+v, want listChanged=false", initRes.Capabilities.Tools)
			}
			if !strings.Contains(string(raw), `"listChanged":false`) {
				t.Fatalf("expected explicit listChanged:false in %s", string(raw))
			}
			if initRes.ServerInfo.Name != "notes" || initRes.ServerInfo.Version != "1.0.0" {
				t.Fatalf("serverInfo = %+v, want notes/1.0.0", initRes.ServerInfo)
			}
			for _, snippet := range []string{"search_notes", "summary", "get_notes_batch", "exclude_namespaces", "briefings", "add_addendum", "consolidate_note"} {
				if !strings.Contains(initRes.Instructions, snippet) {
					t.Errorf("instructions missing %q: %q", snippet, initRes.Instructions)
				}
			}
		})
	}

	for _, notif := range []string{"notifications/initialized", "notifications/cancelled"} {
		t.Run(notif, func(t *testing.T) {
			rec, _ := callRPC(t, mux, 1, nil, notif, map[string]any{})
			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", rec.Code)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("body = %q, want empty", rec.Body.String())
			}
		})
	}

	t.Run("notification with id returns method not found", func(t *testing.T) {
		_, resp := callRPC(t, mux, 1, 9, "notifications/initialized", map[string]any{})
		if resp.Error == nil || resp.Error.Code != errCodeMethodNotFound {
			t.Fatalf("error = %+v, want %d", resp.Error, errCodeMethodNotFound)
		}
	})

	t.Run("ping returns empty object", func(t *testing.T) {
		rec, resp := callRPC(t, mux, 1, 42, "ping", nil)
		if rec.Code != http.StatusOK || resp.Error != nil {
			t.Fatalf("code=%d resp=%+v", rec.Code, resp)
		}
		if string(resp.ID) != "42" {
			t.Fatalf("id = %s, want 42", resp.ID)
		}
		if raw, _ := json.Marshal(resp.Result); string(raw) != "{}" {
			t.Fatalf("result = %s, want {}", string(raw))
		}
	})
}

func TestToolsListSchemas(t *testing.T) {
	mux := newTestMux(newFakeBackend())
	rec, resp := callRPC(t, mux, 1, 1, "tools/list", map[string]any{"cursor": "ignored"})
	if rec.Code != http.StatusOK || resp.Error != nil {
		t.Fatalf("code=%d resp=%+v", rec.Code, resp)
	}
	raw, _ := json.Marshal(resp.Result)
	var list toolsListResult
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}

	wantNames := []string{
		"list_namespaces",
		"create_namespace",
		"search_notes",
		"get_note",
		"get_notes_batch",
		"create_note",
		"add_addendum",
		"update_note_tags",
		"archive_note",
		"restore_note",
		"link_notes",
		"unlink_notes",
		"get_note_graph",
		"consolidate_note",
	}
	if len(list.Tools) != len(wantNames) {
		t.Fatalf("got %d tools, want %d", len(list.Tools), len(wantNames))
	}

	gotMap := make(map[string]toolDefinition, len(list.Tools))
	for _, tool := range list.Tools {
		gotMap[tool.Name] = tool
		if tool.Description == "" {
			t.Errorf("tool %s missing description", tool.Name)
		}
		if tool.InputSchema.Type != "object" {
			t.Errorf("tool %s schema type = %q, want object", tool.Name, tool.InputSchema.Type)
		}
		if tool.InputSchema.Properties == nil {
			t.Errorf("tool %s schema properties is nil", tool.Name)
		}
		if tool.InputSchema.AdditionalProperties {
			t.Errorf("tool %s additionalProperties = true, want false", tool.Name)
		}
		// Ensure the serialized JSON explicitly carries "additionalProperties":false.
		schemaBytes, _ := json.Marshal(tool.InputSchema)
		if !strings.Contains(string(schemaBytes), `"additionalProperties":false`) {
			t.Errorf("tool %s schema missing explicit additionalProperties:false: %s", tool.Name, string(schemaBytes))
		}
	}
	for _, name := range wantNames {
		if _, ok := gotMap[name]; !ok {
			t.Errorf("missing tool %q", name)
		}
	}

	// Spot-check enum alignment with model.RelationNames().
	linkRel := gotMap["link_notes"].InputSchema.Properties["relation"].(map[string]any)["enum"].([]any)
	wantRels := model.RelationNames()
	if len(linkRel) != len(wantRels) {
		t.Fatalf("link_notes relation enum = %v, want %v", linkRel, wantRels)
	}
	for i, r := range wantRels {
		if linkRel[i].(string) != r {
			t.Fatalf("link_notes relation enum[%d] = %v, want %q", i, linkRel[i], r)
		}
	}
}

func TestAllFourteenToolsAndTenantScoping(t *testing.T) {
	const (
		userA auth.UserId = 101
		userB auth.UserId = 202
	)
	backend := newFakeBackend()
	mux := newTestMux(backend)

	// 1. list_namespaces (empty -> [] not null)
	tr, rpcErr := callTool(t, mux, userA, "list_namespaces", nil)
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %+v", rpcErr)
	}
	if tr.Content[0].Text != `{"namespaces":[]}` {
		t.Fatalf("empty list_namespaces = %s, want {\"namespaces\":[]}", tr.Content[0].Text)
	}

	// 2. create_namespace
	tr, rpcErr = callTool(t, mux, userA, "create_namespace", map[string]any{"name": "  ops  ", "description": "runbooks"})
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %+v", rpcErr)
	}
	nsA := decodeToolJSON[NamespaceInfo](t, tr)
	if nsA.Name != "ops" || nsA.Description != "runbooks" {
		t.Fatalf("created namespace = %+v", nsA)
	}
	// Duplicate returns isError:true with hint.
	tr, rpcErr = callTool(t, mux, userA, "create_namespace", map[string]any{"name": "ops"})
	if rpcErr != nil || !tr.IsError || !strings.Contains(tr.Content[0].Text, "already exists") || !strings.Contains(tr.Content[0].Text, "hint:") {
		t.Fatalf("duplicate namespace result = (%+v, %+v)", tr, rpcErr)
	}
	// userB can create the same namespace name independently.
	tr, _ = callTool(t, mux, userB, "create_namespace", map[string]any{"name": "ops"})
	_ = decodeToolJSON[NamespaceInfo](t, tr)

	// 3. create_note
	tr, _ = callTool(t, mux, userA, "create_note", map[string]any{
		"namespace": "ops",
		"title":     "  Deploy pipeline notes  ",
		"body":      "Step 1",
		"tags":      []string{"deploy"},
		"source":    "chat",
	})
	noteA1 := decodeToolJSON[createNoteResult](t, tr).NoteId
	tr, _ = callTool(t, mux, userA, "create_note", map[string]any{
		"title": "Default namespace note",
		"body":  "Step 2",
	})
	noteA2 := decodeToolJSON[createNoteResult](t, tr).NoteId
	noteB1 := backend.seedNote(userB, "ops", "Tenant B secret", "private", []string{"secret"})

	// 4. get_note (happy path + cross-tenant 404)
	tr, _ = callTool(t, mux, userA, "get_note", map[string]any{"note_id": noteA1})
	gotA1 := decodeToolJSON[fakeNote](t, tr)
	if gotA1.Title != "Deploy pipeline notes" || gotA1.Namespace != "ops" {
		t.Fatalf("get_note = %+v", gotA1)
	}
	tr, rpcErr = callTool(t, mux, userA, "get_note", map[string]any{"note_id": noteB1})
	if rpcErr != nil || !tr.IsError || !strings.Contains(tr.Content[0].Text, fmt.Sprintf("no note with id %d", noteB1)) {
		t.Fatalf("cross-tenant get_note = (%+v, %+v)", tr, rpcErr)
	}

	// 5. get_notes_batch (cross-tenant ID omitted cleanly)
	tr, _ = callTool(t, mux, userA, "get_notes_batch", map[string]any{"note_ids": []model.NoteId{noteA1, noteB1, noteA2}})
	batch := decodeToolJSON[[]fakeNote](t, tr)
	if len(batch) != 2 {
		t.Fatalf("batch len = %d, want 2 (%+v)", len(batch), batch)
	}

	// 6. search_notes defaults (view="summary", limit=15, depth=1, include_archived=false)
	tr, _ = callTool(t, mux, userA, "search_notes", map[string]any{"query": "  deploy  "})
	_ = decodeToolJSON[map[string]any](t, tr)
	gotSearch := backend.lastSearchParams[userA]
	if gotSearch.Query != "deploy" || gotSearch.View != "summary" || gotSearch.Limit != 15 || gotSearch.Depth != 1 || gotSearch.IncludeArchived {
		t.Fatalf("default search params = %+v", gotSearch)
	}
	// search_notes explicit parameters including exclude_namespaces and depth=0
	tr, _ = callTool(t, mux, userA, "search_notes", map[string]any{
		"query":              "",
		"namespaces":         []string{"ops"},
		"exclude_namespaces": []string{"briefings"},
		"tags":               []string{"deploy"},
		"depth":              0,
		"limit":              5,
		"view":               "compact",
		"include_archived":   true,
	})
	_ = decodeToolJSON[map[string]any](t, tr)
	gotSearch = backend.lastSearchParams[userA]
	if gotSearch.Depth != 0 || gotSearch.Limit != 5 || gotSearch.View != "compact" || !gotSearch.IncludeArchived ||
		!reflect.DeepEqual(gotSearch.ExcludeNamespaces, []string{"briefings"}) ||
		!reflect.DeepEqual(gotSearch.Namespaces, []string{"ops"}) ||
		!reflect.DeepEqual(gotSearch.Tags, []string{"deploy"}) {
		t.Fatalf("explicit search params = %+v", gotSearch)
	}
	// Ensure userB query scopes to userB.
	tr, _ = callTool(t, mux, userB, "search_notes", map[string]any{"view": "full"})
	_ = decodeToolJSON[map[string]any](t, tr)
	if backend.lastSearchParams[userB].View != "full" {
		t.Fatalf("userB search params = %+v", backend.lastSearchParams[userB])
	}

	// 7. add_addendum
	tr, _ = callTool(t, mux, userA, "add_addendum", map[string]any{"note_id": noteA1, "content": "Corrected step 1"})
	gotA1 = decodeToolJSON[fakeNote](t, tr)
	if !reflect.DeepEqual(gotA1.Addendums, []string{"Corrected step 1"}) {
		t.Fatalf("addendums = %+v", gotA1.Addendums)
	}

	// 8. update_note_tags (replace and clear with [])
	tr, _ = callTool(t, mux, userA, "update_note_tags", map[string]any{"note_id": noteA1, "tags": []string{"prod", "deploy"}})
	gotA1 = decodeToolJSON[fakeNote](t, tr)
	if !reflect.DeepEqual(gotA1.Tags, []string{"prod", "deploy"}) {
		t.Fatalf("tags = %+v", gotA1.Tags)
	}
	tr, _ = callTool(t, mux, userA, "update_note_tags", map[string]any{"note_id": noteA1, "tags": []string{}})
	gotA1 = decodeToolJSON[fakeNote](t, tr)
	if len(gotA1.Tags) != 0 {
		t.Fatalf("expected cleared tags, got %+v", gotA1.Tags)
	}

	// 9. archive_note & 10. restore_note
	tr, _ = callTool(t, mux, userA, "archive_note", map[string]any{"note_id": noteA1})
	if !decodeToolJSON[fakeNote](t, tr).Archived {
		t.Fatalf("expected archived=true")
	}
	tr, _ = callTool(t, mux, userA, "restore_note", map[string]any{"note_id": noteA1})
	if decodeToolJSON[fakeNote](t, tr).Archived {
		t.Fatalf("expected archived=false")
	}

	// 11. link_notes
	tr, _ = callTool(t, mux, userA, "link_notes", map[string]any{"from": noteA1, "to": noteA2, "relation": "relates_to"})
	linked := decodeToolJSON[linkResult](t, tr)
	if linked.From != noteA1 || linked.To != noteA2 || linked.Relation != "relates_to" {
		t.Fatalf("link result = %+v", linked)
	}
	// Cross-tenant link fails cleanly.
	tr, rpcErr = callTool(t, mux, userA, "link_notes", map[string]any{"from": noteA1, "to": noteB1, "relation": "depends_on"})
	if rpcErr != nil || !tr.IsError {
		t.Fatalf("cross-tenant link = (%+v, %+v)", tr, rpcErr)
	}

	// 12. unlink_notes (default relation="relates_to")
	tr, _ = callTool(t, mux, userA, "unlink_notes", map[string]any{"from": noteA1, "to": noteA2})
	unlinked := decodeToolJSON[unlinkResult](t, tr)
	if !unlinked.Unlinked || unlinked.Relation != "relates_to" {
		t.Fatalf("unlink result = %+v", unlinked)
	}
	// Re-link with explicit relation and unlink explicitly.
	_, _ = callTool(t, mux, userA, "link_notes", map[string]any{"from": noteA1, "to": noteA2, "relation": "depends_on"})
	tr, _ = callTool(t, mux, userA, "unlink_notes", map[string]any{"from": noteA1, "to": noteA2, "relation": "depends_on"})
	unlinked = decodeToolJSON[unlinkResult](t, tr)
	if !unlinked.Unlinked || unlinked.Relation != "depends_on" {
		t.Fatalf("explicit unlink result = %+v", unlinked)
	}

	// 13. get_note_graph defaults (depth=1, view="summary") and explicit values
	tr, _ = callTool(t, mux, userA, "get_note_graph", map[string]any{"note_id": noteA1})
	_ = decodeToolJSON[map[string]any](t, tr)
	if backend.lastGraphParams[userA] != (GraphParams{NoteId: noteA1, Depth: 1, View: "summary"}) {
		t.Fatalf("default graph params = %+v", backend.lastGraphParams[userA])
	}
	tr, _ = callTool(t, mux, userA, "get_note_graph", map[string]any{"note_id": noteA1, "depth": 0, "view": "full"})
	_ = decodeToolJSON[map[string]any](t, tr)
	if backend.lastGraphParams[userA] != (GraphParams{NoteId: noteA1, Depth: 0, View: "full"}) {
		t.Fatalf("explicit graph params = %+v", backend.lastGraphParams[userA])
	}

	// 14. consolidate_note (covered further in TestConsolidateNote)
	tr, _ = callTool(t, mux, userA, "consolidate_note", map[string]any{
		"old_note_ids": []model.NoteId{noteA1, noteA2},
		"namespace":    "ops",
		"title":        "Consolidated ops note",
		"body":         "Merged content",
	})
	cons := decodeToolJSON[consolidateNoteResult](t, tr)
	if cons.NoteId == 0 || !reflect.DeepEqual(cons.SupersededIds, []model.NoteId{noteA1, noteA2}) || !reflect.DeepEqual(cons.ArchivedIds, []model.NoteId{noteA1, noteA2}) {
		t.Fatalf("consolidate result = %+v", cons)
	}

	// Verify userB cannot call mutating ops on userA's notes.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"add_addendum", map[string]any{"note_id": noteA1, "content": "x"}},
		{"update_note_tags", map[string]any{"note_id": noteA1, "tags": []string{"x"}}},
		{"archive_note", map[string]any{"note_id": noteA1}},
		{"restore_note", map[string]any{"note_id": noteA1}},
		{"get_note_graph", map[string]any{"note_id": noteA1}},
	} {
		tr, rpcErr := callTool(t, mux, userB, tc.name, tc.args)
		if rpcErr != nil || !tr.IsError {
			t.Errorf("cross-tenant %s = (%+v, %+v), want isError:true", tc.name, tr, rpcErr)
		}
	}

	// Verify every backend operation saw the expected tenant userId.
	for _, op := range []string{
		"list_namespaces", "create_namespace", "search_notes", "get_note",
		"get_notes_batch", "create_note", "add_addendum", "update_note_tags",
		"archive_note", "restore_note", "link_notes", "unlink_notes", "get_note_graph",
	} {
		if len(backend.seenUsers[op]) == 0 {
			t.Errorf("backend op %s was never called", op)
		}
		if slices.Contains(backend.seenUsers[op], 0) {
			t.Errorf("backend op %s received zero userId", op)
		}
	}
	if !slices.Contains(backend.seenUsers["create_namespace"], userB) || !slices.Contains(backend.seenUsers["search_notes"], userB) {
		t.Fatalf("expected userB propagation in seenUsers: %+v", backend.seenUsers)
	}
}

func TestConsolidateNote(t *testing.T) {
	const (
		userA auth.UserId = 1
		userB auth.UserId = 2
	)

	t.Run("happy path dedupes ids, links supersedes, and archives by default", func(t *testing.T) {
		backend := newFakeBackend()
		mux := newTestMux(backend)
		id1 := backend.seedNote(userA, "default", "old 1", "body 1", nil)
		id2 := backend.seedNote(userA, "default", "old 2", "body 2", nil)

		tr, rpcErr := callTool(t, mux, userA, "consolidate_note", map[string]any{
			"old_note_ids": []model.NoteId{id2, id1, id2},
			"title":        "Merged",
			"body":         "Combined body",
			"tags":         []string{"merged"},
			"source":       "agent",
		})
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		res := decodeToolJSON[consolidateNoteResult](t, tr)
		wantIDs := []model.NoteId{id2, id1}
		if !reflect.DeepEqual(res.SupersededIds, wantIDs) || !reflect.DeepEqual(res.ArchivedIds, wantIDs) {
			t.Fatalf("result = %+v, want superseded/archived %v", res, wantIDs)
		}
		if len(backend.edges) != 2 {
			t.Fatalf("edges = %+v, want 2 supersedes edges", backend.edges)
		}
		for i, oldId := range wantIDs {
			wantEdge := fakeEdge{UserId: userA, From: res.NoteId, To: oldId, Relation: model.Supersedes}
			if backend.edges[i] != wantEdge {
				t.Fatalf("edge[%d] = %+v, want %+v", i, backend.edges[i], wantEdge)
			}
			if !backend.notes[oldId].Archived {
				t.Fatalf("old note %d should be archived", oldId)
			}
		}
		if backend.notes[res.NoteId].Archived {
			t.Fatalf("new note %d should remain active", res.NoteId)
		}
	})

	t.Run("archive_old false creates and links without archiving", func(t *testing.T) {
		backend := newFakeBackend()
		mux := newTestMux(backend)
		id1 := backend.seedNote(userA, "default", "old 1", "body 1", nil)

		tr, rpcErr := callTool(t, mux, userA, "consolidate_note", map[string]any{
			"old_note_ids": []model.NoteId{id1},
			"title":        "Merged",
			"body":         "Combined",
			"archive_old":  false,
		})
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		res := decodeToolJSON[consolidateNoteResult](t, tr)
		if !strings.Contains(tr.Content[0].Text, `"archived_ids":[]`) {
			t.Fatalf("expected non-null empty archived_ids in %s", tr.Content[0].Text)
		}
		if len(res.ArchivedIds) != 0 {
			t.Fatalf("archived_ids = %v, want empty", res.ArchivedIds)
		}
		if backend.notes[id1].Archived {
			t.Fatalf("old note %d should not be archived", id1)
		}
		if len(backend.edges) != 1 || backend.edges[0].Relation != model.Supersedes {
			t.Fatalf("edges = %+v, want 1 supersedes edge", backend.edges)
		}
	})

	t.Run("missing or cross-tenant old_note_id fails before creating anything", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			badID  model.NoteId
			seedFn func(*fakeBackend) model.NoteId
		}{
			{"missing", 999, nil},
			{"other_tenant", 0, func(b *fakeBackend) model.NoteId { return b.seedNote(userB, "default", "b", "secret", nil) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				backend := newFakeBackend()
				mux := newTestMux(backend)
				goodID := backend.seedNote(userA, "default", "a", "mine", nil)
				badID := tc.badID
				if tc.seedFn != nil {
					badID = tc.seedFn(backend)
				}
				initialNotes := len(backend.notes)

				tr, rpcErr := callTool(t, mux, userA, "consolidate_note", map[string]any{
					"old_note_ids": []model.NoteId{goodID, badID},
					"title":        "Should not exist",
					"body":         "Should not exist",
				})
				if rpcErr != nil || !tr.IsError {
					t.Fatalf("expected isError:true, got (%+v, %+v)", tr, rpcErr)
				}
				if len(backend.notes) != initialNotes {
					t.Fatalf("note count changed from %d to %d; replacement note was created before validation failed", initialNotes, len(backend.notes))
				}
				if len(backend.edges) != 0 {
					t.Fatalf("unexpected edges created: %+v", backend.edges)
				}
				if len(backend.seenUsers["create_note"]) != 0 {
					t.Fatalf("CreateNote should not have been called")
				}
				if backend.notes[goodID].Archived {
					t.Fatalf("good note should not have been archived")
				}
			})
		}
	})

	t.Run("partial failure after create reports created note id", func(t *testing.T) {
		backend := newFakeBackend()
		backend.linkErr = httpx.BadRequest("edge limit reached").WithHint("retry linking manually")
		mux := newTestMux(backend)
		id1 := backend.seedNote(userA, "default", "old", "body", nil)

		tr, rpcErr := callTool(t, mux, userA, "consolidate_note", map[string]any{
			"old_note_ids": []model.NoteId{id1},
			"title":        "New",
			"body":         "Body",
		})
		if rpcErr != nil || !tr.IsError {
			t.Fatalf("got (%+v, %+v), want isError:true", tr, rpcErr)
		}
		if !strings.Contains(tr.Content[0].Text, "new note 2 was created") || !strings.Contains(tr.Content[0].Text, "retry linking manually") {
			t.Fatalf("unexpected message: %s", tr.Content[0].Text)
		}

		// Internal error after create becomes -32603 without leaking internal detail.
		backend2 := newFakeBackend()
		backend2.archiveErr = errors.New("db password exploded")
		mux2 := newTestMux(backend2)
		id2 := backend2.seedNote(userA, "default", "old", "body", nil)
		_, rpcErr = callTool(t, mux2, userA, "consolidate_note", map[string]any{
			"old_note_ids": []model.NoteId{id2},
			"title":        "New",
			"body":         "Body",
		})
		if rpcErr == nil || rpcErr.Code != errCodeInternal || rpcErr.Message != "internal error" {
			t.Fatalf("rpcErr = %+v, want -32603 internal error", rpcErr)
		}
	})
}

func TestValidationAndProtocolErrors(t *testing.T) {
	backend := newFakeBackend()
	mux := newTestMux(backend)

	t.Run("parse and invalid request errors", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			code int
		}{
			{"empty body", "", errCodeParse},
			{"invalid json", `{bad`, errCodeParse},
			{"trailing garbage", `{"jsonrpc":"2.0","id":1,"method":"ping"} trailing`, errCodeParse},
			{"primitive root", `"hello"`, errCodeInvalidRequest},
			{"empty batch", `[]`, errCodeInvalidRequest},
			{"wrong jsonrpc", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, errCodeInvalidRequest},
			{"missing method", `{"jsonrpc":"2.0","id":1}`, errCodeInvalidRequest},
			{"null id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, errCodeInvalidRequest},
			{"bool id", `{"jsonrpc":"2.0","id":true,"method":"ping"}`, errCodeInvalidRequest},
			{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, errCodeMethodNotFound},
			{"bad initialize params", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":[]}`, errCodeInvalidParams},
			{"missing tools/call params", `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`, errCodeInvalidParams},
			{"missing tool name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, errCodeInvalidParams},
			{"non-object arguments", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_namespaces","arguments":[]}}`, errCodeInvalidParams},
			{"unknown tool", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"purge_note","arguments":{"note_id":1}}}`, errCodeInvalidParams},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := postMCP(t, mux, 1, tc.body)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
				var resp rpcResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal %q: %v", rec.Body.String(), err)
				}
				if resp.Error == nil || resp.Error.Code != tc.code {
					t.Fatalf("error = %+v, want code %d", resp.Error, tc.code)
				}
			})
		}
	})

	t.Run("oversized body returns 413", func(t *testing.T) {
		big := strings.Repeat("a", maxBodyBytes+1)
		rec := postMCP(t, mux, 1, big)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
	})

	t.Run("oversized batch returns -32600", func(t *testing.T) {
		items := make([]string, maxBatchSize+1)
		for i := range items {
			items[i] = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
		}
		rec := postMCP(t, mux, 1, "["+strings.Join(items, ",")+"]")
		var resp rpcResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Error == nil || resp.Error.Code != errCodeInvalidRequest {
			t.Fatalf("error = %+v, want -32600", resp.Error)
		}
	})

	t.Run("tool argument validation and unknown fields", func(t *testing.T) {
		tooMany := make([]model.NoteId, 101)
		for i := range tooMany {
			tooMany[i] = model.NoteId(i + 1)
		}
		tooManyConsolidate := make([]model.NoteId, 21)
		for i := range tooManyConsolidate {
			tooManyConsolidate[i] = model.NoteId(i + 1)
		}

		cases := []struct {
			name string
			tool string
			args any
		}{
			{"unknown field list_namespaces", "list_namespaces", map[string]any{"bogus": 1}},
			{"unknown field search_notes", "search_notes", map[string]any{"extra": true}},
			{"missing namespace name", "create_namespace", map[string]any{"name": "   "}},
			{"search depth negative", "search_notes", map[string]any{"depth": -1}},
			{"search depth too high", "search_notes", map[string]any{"depth": 4}},
			{"search limit zero", "search_notes", map[string]any{"limit": 0}},
			{"search limit too high", "search_notes", map[string]any{"limit": 101}},
			{"search invalid view", "search_notes", map[string]any{"view": "raw"}},
			{"get_note zero", "get_note", map[string]any{"note_id": 0}},
			{"get_notes_batch empty", "get_notes_batch", map[string]any{"note_ids": []int{}}},
			{"get_notes_batch zero item", "get_notes_batch", map[string]any{"note_ids": []int{1, 0}}},
			{"get_notes_batch too many", "get_notes_batch", map[string]any{"note_ids": tooMany}},
			{"create_note missing title", "create_note", map[string]any{"body": "x"}},
			{"add_addendum empty content", "add_addendum", map[string]any{"note_id": 1, "content": "  "}},
			{"update_note_tags missing tags", "update_note_tags", map[string]any{"note_id": 1}},
			{"archive_note zero", "archive_note", map[string]any{"note_id": 0}},
			{"restore_note zero", "restore_note", map[string]any{"note_id": 0}},
			{"link_notes self", "link_notes", map[string]any{"from": 1, "to": 1, "relation": "relates_to"}},
			{"link_notes missing relation", "link_notes", map[string]any{"from": 1, "to": 2}},
			{"link_notes invalid relation", "link_notes", map[string]any{"from": 1, "to": 2, "relation": "friends_with"}},
			{"unlink_notes invalid relation", "unlink_notes", map[string]any{"from": 1, "to": 2, "relation": "nope"}},
			{"get_note_graph invalid depth", "get_note_graph", map[string]any{"note_id": 1, "depth": 4}},
			{"get_note_graph invalid view", "get_note_graph", map[string]any{"note_id": 1, "view": "compact"}},
			{"consolidate empty ids", "consolidate_note", map[string]any{"old_note_ids": []int{}, "title": "t", "body": "b"}},
			{"consolidate zero id", "consolidate_note", map[string]any{"old_note_ids": []int{0}, "title": "t", "body": "b"}},
			{"consolidate too many ids", "consolidate_note", map[string]any{"old_note_ids": tooManyConsolidate, "title": "t", "body": "b"}},
			{"consolidate missing title", "consolidate_note", map[string]any{"old_note_ids": []int{1}, "body": "b"}},
			{"consolidate missing body", "consolidate_note", map[string]any{"old_note_ids": []int{1}, "title": "t", "body": "   "}},
			{"create_note title too long", "create_note", map[string]any{"title": strings.Repeat("a", notes.MaxTitleBytes+1)}},
			{"create_note body too long", "create_note", map[string]any{"title": "t", "body": strings.Repeat("b", notes.MaxBodyBytes+1)}},
			{"create_note too many tags", "create_note", map[string]any{"title": "t", "tags": make([]string, notes.MaxTags+1)}},
			{"create_note tag too long", "create_note", map[string]any{"title": "t", "tags": []string{strings.Repeat("g", notes.MaxTagBytes+1)}}},
			{"add_addendum content too long", "add_addendum", map[string]any{"note_id": 1, "content": strings.Repeat("c", notes.MaxAddendumBytes+1)}},
			{"update_note_tags too many tags", "update_note_tags", map[string]any{"note_id": 1, "tags": make([]string, notes.MaxTags+1)}},
			{"update_note_tags tag too long", "update_note_tags", map[string]any{"note_id": 1, "tags": []string{strings.Repeat("g", notes.MaxTagBytes+1)}}},
			{"consolidate title too long", "consolidate_note", map[string]any{"old_note_ids": []int{1}, "title": strings.Repeat("a", notes.MaxTitleBytes+1), "body": "b"}},
			{"consolidate body too long", "consolidate_note", map[string]any{"old_note_ids": []int{1}, "title": "t", "body": strings.Repeat("b", notes.MaxBodyBytes+1)}},
			{"consolidate too many tags", "consolidate_note", map[string]any{"old_note_ids": []int{1}, "title": "t", "body": "b", "tags": make([]string, notes.MaxTags+1)}},
			{"consolidate tag too long", "consolidate_note", map[string]any{"old_note_ids": []int{1}, "title": "t", "body": "b", "tags": []string{strings.Repeat("g", notes.MaxTagBytes+1)}}},
			{"negative note_id", "get_note", map[string]any{"note_id": -5}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tr, rpcErr := callTool(t, mux, 1, tc.tool, tc.args)
				if rpcErr != nil {
					t.Fatalf("expected tool isError, got rpcErr: %+v", rpcErr)
				}
				if !tr.IsError {
					t.Fatalf("expected isError=true, got success: %s", tr.Content[0].Text)
				}
			})
		}
	})

	t.Run("httpx hint, 500 error, and non-httpx internal error handling", func(t *testing.T) {
		b := newFakeBackend()
		b.searchErr = httpx.BadRequest("bad query syntax").WithHint("use simple keywords")
		b.listNamespacesErr = errors.New("sensitive postgres DSN")
		b.graphErr = &httpx.Error{Status: http.StatusInternalServerError, Message: "internal boom"}
		b.nilBatchResult = true
		m := newTestMux(b)

		tr, rpcErr := callTool(t, m, 1, "search_notes", map[string]any{"query": "x"})
		if rpcErr != nil || !tr.IsError || !strings.Contains(tr.Content[0].Text, "bad query syntax") || !strings.Contains(tr.Content[0].Text, "use simple keywords") {
			t.Fatalf("search error result = (%+v, %+v)", tr, rpcErr)
		}

		_, rpcErr = callTool(t, m, 1, "list_namespaces", nil)
		if rpcErr == nil || rpcErr.Code != errCodeInternal || strings.Contains(rpcErr.Message, "postgres") {
			t.Fatalf("internal error leaked or wrong code: %+v", rpcErr)
		}

		_, rpcErr = callTool(t, m, 1, "get_note_graph", map[string]any{"note_id": 1})
		if rpcErr == nil || rpcErr.Code != errCodeInternal || rpcErr.Message != "internal error" {
			t.Fatalf("500 httpx.Error = %+v, want -32603 internal error", rpcErr)
		}

		tr, rpcErr = callTool(t, m, 1, "get_notes_batch", map[string]any{"note_ids": []int{1}})
		if rpcErr != nil || tr.IsError || tr.Content[0].Text != "[]" {
			t.Fatalf("nil batch result = (%+v, %+v), want []", tr, rpcErr)
		}

		b.searchErr = nil
		b.nilSearchResult = true
		tr, rpcErr = callTool(t, m, 1, "search_notes", map[string]any{})
		if rpcErr != nil || tr.IsError || tr.Content[0].Text != "[]" {
			t.Fatalf("nil search result = (%+v, %+v), want []", tr, rpcErr)
		}

		typedNil := typedNilSliceBackend{fakeBackend: newFakeBackend()}
		tm := newTestMux(typedNil)
		tr, rpcErr = callTool(t, tm, 1, "search_notes", map[string]any{})
		if rpcErr != nil || tr.IsError || tr.Content[0].Text != "[]" {
			t.Fatalf("typed nil search result = (%+v, %+v), want []", tr, rpcErr)
		}
		tr, rpcErr = callTool(t, tm, 1, "get_notes_batch", map[string]any{"note_ids": []int{1}})
		if rpcErr != nil || tr.IsError || tr.Content[0].Text != "[]" {
			t.Fatalf("typed nil batch result = (%+v, %+v), want []", tr, rpcErr)
		}
	})
}

type typedNilSliceBackend struct {
	*fakeBackend
}

func (b typedNilSliceBackend) SearchNotes(context.Context, auth.UserId, SearchParams) (any, error) {
	var results []fakeNote
	return results, nil
}

func (b typedNilSliceBackend) GetNotesBatch(context.Context, auth.UserId, []model.NoteId) (any, error) {
	var results []fakeNote
	return results, nil
}

func TestBatchRequests(t *testing.T) {
	backend := newFakeBackend()
	mux := newTestMux(backend)

	t.Run("mixed calls, errors, and notifications", func(t *testing.T) {
		batch := `[
			{"jsonrpc":"2.0","id":1,"method":"ping"},
			{"jsonrpc":"2.0","method":"notifications/initialized"},
			{"jsonrpc":"2.0","id":"two","method":"does/not/exist"},
			"not-an-object",
			{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"create_note","arguments":{"title":"From batch","body":"hi"}}}
		]`
		rec := postMCP(t, mux, 55, batch)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var responses []rpcResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &responses); err != nil {
			t.Fatalf("unmarshal batch response %q: %v", rec.Body.String(), err)
		}
		if len(responses) != 4 {
			t.Fatalf("got %d responses, want 4: %s", len(responses), rec.Body.String())
		}
		if string(responses[0].ID) != "1" || responses[0].Error != nil {
			t.Fatalf("responses[0] = %+v", responses[0])
		}
		if string(responses[1].ID) != `"two"` || responses[1].Error == nil || responses[1].Error.Code != errCodeMethodNotFound {
			t.Fatalf("responses[1] = %+v", responses[1])
		}
		if string(responses[2].ID) != "null" || responses[2].Error == nil || responses[2].Error.Code != errCodeInvalidRequest {
			t.Fatalf("responses[2] = %+v", responses[2])
		}
		if string(responses[3].ID) != "3" || responses[3].Error != nil {
			t.Fatalf("responses[3] = %+v", responses[3])
		}
	})

	t.Run("notifications only batch returns 202 empty body", func(t *testing.T) {
		batch := `[
			{"jsonrpc":"2.0","method":"notifications/initialized"},
			{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}
		]`
		rec := postMCP(t, mux, 55, batch)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", rec.Code)
		}
		if body, _ := io.ReadAll(rec.Result().Body); len(bytes.TrimSpace(body)) != 0 {
			t.Fatalf("body = %q, want empty", string(body))
		}
	})
}

func TestConcurrentRequests(t *testing.T) {
	backend := newFakeBackend()
	mux := newTestMux(backend)

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid := auth.UserId(1 + (i % 3))

			// initialize
			rec, resp := callRPC(t, mux, uid, i, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
			if rec.Code != http.StatusOK || resp.Error != nil {
				errs <- fmt.Errorf("worker %d initialize: code=%d err=%+v", i, rec.Code, resp.Error)
				return
			}

			// create two notes and consolidate them
			tr1, rpcErr := callTool(t, mux, uid, "create_note", map[string]any{
				"title": fmt.Sprintf("note-%d-a", i),
				"body":  "alpha",
			})
			if rpcErr != nil || tr1.IsError {
				errs <- fmt.Errorf("worker %d create a: %+v %+v", i, tr1, rpcErr)
				return
			}
			idA := decodeToolJSON[createNoteResult](t, tr1).NoteId

			tr2, rpcErr := callTool(t, mux, uid, "create_note", map[string]any{
				"title": fmt.Sprintf("note-%d-b", i),
				"body":  "beta",
			})
			if rpcErr != nil || tr2.IsError {
				errs <- fmt.Errorf("worker %d create b: %+v %+v", i, tr2, rpcErr)
				return
			}
			idB := decodeToolJSON[createNoteResult](t, tr2).NoteId

			trC, rpcErr := callTool(t, mux, uid, "consolidate_note", map[string]any{
				"old_note_ids": []model.NoteId{idA, idB},
				"title":        fmt.Sprintf("merged-%d", i),
				"body":         "alpha + beta",
			})
			if rpcErr != nil || trC.IsError {
				errs <- fmt.Errorf("worker %d consolidate: %+v %+v", i, trC, rpcErr)
				return
			}

			// search and tools/list
			trS, rpcErr := callTool(t, mux, uid, "search_notes", map[string]any{"query": "merged"})
			if rpcErr != nil || trS.IsError {
				errs <- fmt.Errorf("worker %d search: %+v %+v", i, trS, rpcErr)
				return
			}
			if _, rErr := callRPC(t, mux, uid, "list", "tools/list", nil); rErr.Error != nil {
				errs <- fmt.Errorf("worker %d tools/list: %+v", i, rErr.Error)
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// Each of 16 workers created 2 source notes + 1 consolidated note = 48 notes and 32 supersedes edges.
	if len(backend.notes) != workers*3 {
		t.Fatalf("notes count = %d, want %d", len(backend.notes), workers*3)
	}
	if len(backend.edges) != workers*2 {
		t.Fatalf("edges count = %d, want %d", len(backend.edges), workers*2)
	}
}
