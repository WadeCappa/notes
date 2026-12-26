package graph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/notes"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
)

func newTestMux(db *EdgeData, noteData *notes.NoteData) *http.ServeMux {
	mux := http.NewServeMux()
	Routes(mux, db, noteData)
	return mux
}

func doRequest(
	mux *http.ServeMux,
	method string,
	target string,
	body string,
	userId *auth.UserId,
) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if userId != nil {
		req = req.WithContext(auth.NewContext(req.Context(), *userId))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func decodeErrorBody(t *testing.T, rec *httptest.ResponseRecorder) (errMsg string, hint string) {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
		Hint  string `json:"hint"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to decode error JSON %q: %v", rec.Body.String(), err)
	}
	return payload.Error, payload.Hint
}

func TestGetRelations(t *testing.T) {
	mux := newTestMux(NewEdgeData(nil), nil)
	rec := doRequest(mux, http.MethodGet, "/v1/relations", "", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json")
	}
	var resp getRelationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	want := model.RelationNames()
	if !slices.Equal(resp.Relations, want) {
		t.Errorf("relations = %v, want %v", resp.Relations, want)
	}
}

func TestLinkNotesValidation(t *testing.T) {
	mux := newTestMux(NewEdgeData(nil), nil)
	uid := auth.UserId(1001)

	tests := []struct {
		name       string
		userId     *auth.UserId
		body       string
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "missing user",
			userId:     nil,
			body:       `{"from":1,"to":2,"relation":"relates_to"}`,
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "internal error",
		},
		{
			name:       "bad JSON",
			userId:     &uid,
			body:       `{not json`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "malformed request body",
		},
		{
			name:       "unknown field",
			userId:     &uid,
			body:       `{"from":1,"to":2,"relation":"relates_to","extra":true}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "unknown field",
		},
		{
			name:       "missing from",
			userId:     &uid,
			body:       `{"to":2,"relation":"relates_to"}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "both from and to are required",
		},
		{
			name:       "missing to",
			userId:     &uid,
			body:       `{"from":1,"relation":"relates_to"}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "both from and to are required",
		},
		{
			name:       "zero from and to",
			userId:     &uid,
			body:       `{"from":0,"to":0,"relation":"relates_to"}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "both from and to are required",
		},
		{
			name:       "invalid relation",
			userId:     &uid,
			body:       `{"from":1,"to":2,"relation":"invented"}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "unknown relation",
		},
		{
			name:       "non-string relation",
			userId:     &uid,
			body:       `{"from":1,"to":2,"relation":1}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "JSON string",
		},
		{
			name:       "self-link",
			userId:     &uid,
			body:       `{"from":42,"to":42,"relation":"depends_on"}`,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "cannot be linked to itself",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(mux, http.MethodPost, "/v1/edges", tc.body, tc.userId)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			errMsg, _ := decodeErrorBody(t, rec)
			if !strings.Contains(errMsg, tc.wantSubstr) {
				t.Errorf("error = %q, want substring %q", errMsg, tc.wantSubstr)
			}
		})
	}
}

func TestUnlinkNotesValidation(t *testing.T) {
	mux := newTestMux(NewEdgeData(nil), nil)
	uid := auth.UserId(1001)

	tests := []struct {
		name       string
		userId     *auth.UserId
		target     string
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "missing user",
			userId:     nil,
			target:     "/v1/edges?from=1&to=2",
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "internal error",
		},
		{
			name:       "missing from",
			userId:     &uid,
			target:     "/v1/edges?to=2",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "from is required",
		},
		{
			name:       "non-numeric from",
			userId:     &uid,
			target:     "/v1/edges?from=abc&to=2",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "from must be a positive integer",
		},
		{
			name:       "negative from",
			userId:     &uid,
			target:     "/v1/edges?from=-5&to=2",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "from must be a positive integer",
		},
		{
			name:       "missing to",
			userId:     &uid,
			target:     "/v1/edges?from=1",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "to is required",
		},
		{
			name:       "non-numeric to",
			userId:     &uid,
			target:     "/v1/edges?from=1&to=xyz",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "to must be a positive integer",
		},
		{
			name:       "negative to",
			userId:     &uid,
			target:     "/v1/edges?from=1&to=-1",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "to must be a positive integer",
		},
		{
			name:       "invalid relation",
			userId:     &uid,
			target:     "/v1/edges?from=1&to=2&relation=bogus",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "unknown relation",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(mux, http.MethodDelete, tc.target, "", tc.userId)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			errMsg, _ := decodeErrorBody(t, rec)
			if !strings.Contains(errMsg, tc.wantSubstr) {
				t.Errorf("error = %q, want substring %q", errMsg, tc.wantSubstr)
			}
		})
	}
}

func TestGetGraphValidation(t *testing.T) {
	mux := newTestMux(NewEdgeData(nil), nil)
	uid := auth.UserId(1001)

	tests := []struct {
		name       string
		userId     *auth.UserId
		target     string
		wantStatus int
		wantSubstr string
		wantHint   string
	}{
		{
			name:       "missing user",
			userId:     nil,
			target:     "/v1/notes/1/graph",
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "internal error",
		},
		{
			name:       "non-numeric id",
			userId:     &uid,
			target:     "/v1/notes/abc/graph",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "id must be a positive integer",
		},
		{
			name:       "negative id",
			userId:     &uid,
			target:     "/v1/notes/-3/graph",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "id must be a positive integer",
		},
		{
			name:       "non-integer depth",
			userId:     &uid,
			target:     "/v1/notes/1/graph?depth=two",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "depth must be an integer",
		},
		{
			name:       "negative depth",
			userId:     &uid,
			target:     "/v1/notes/1/graph?depth=-1",
			wantStatus: http.StatusBadRequest,
			wantSubstr: "depth must be between 0 and 3",
		},
		{
			name:       "depth above MaxDepth",
			userId:     &uid,
			target:     fmt.Sprintf("/v1/notes/1/graph?depth=%d", MaxDepth+1),
			wantStatus: http.StatusBadRequest,
			wantSubstr: "depth must be between 0 and 3",
		},
		{
			name:       "invalid view compact",
			userId:     &uid,
			target:     "/v1/notes/1/graph?view=compact",
			wantStatus: http.StatusBadRequest,
			wantSubstr: `invalid view "compact"`,
			wantHint:   `valid views are "full" and "summary"`,
		},
		{
			name:       "invalid view uppercase",
			userId:     &uid,
			target:     "/v1/notes/1/graph?view=SUMMARY",
			wantStatus: http.StatusBadRequest,
			wantSubstr: `invalid view "SUMMARY"`,
			wantHint:   `valid views are "full" and "summary"`,
		},
		{
			name:       "invalid view with whitespace",
			userId:     &uid,
			target:     "/v1/notes/1/graph?view=summary%20",
			wantStatus: http.StatusBadRequest,
			wantSubstr: `invalid view "summary "`,
			wantHint:   `valid views are "full" and "summary"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(mux, http.MethodGet, tc.target, "", tc.userId)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			errMsg, hint := decodeErrorBody(t, rec)
			if !strings.Contains(errMsg, tc.wantSubstr) {
				t.Errorf("error = %q, want substring %q", errMsg, tc.wantSubstr)
			}
			if tc.wantHint != "" && hint != tc.wantHint {
				t.Errorf("hint = %q, want %q", hint, tc.wantHint)
			}
		})
	}
}

func TestGraphSummaryNodeJSONShape(t *testing.T) {
	ts := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	node := GraphSummaryNode{
		NoteId:           101,
		Namespace:        "infra",
		NamespaceId:      11,
		Title:            "Cluster topology",
		Tags:             []string{},
		Source:           "agent",
		CreatedTime:      ts,
		LastActivityTime: ts.Add(time.Minute),
		UpdatedTime:      ts.Add(2 * time.Minute),
		Archived:         true,
		AddendumCount:    3,
		BodyBytes:        128,
		Depth:            2,
	}

	raw, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("marshaling GraphSummaryNode: %v", err)
	}

	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshaling JSON object: %v", err)
	}

	if _, hasBody := fields["body"]; hasBody {
		t.Errorf("GraphSummaryNode must not include 'body': %s", raw)
	}
	if _, hasAddendums := fields["addendums"]; hasAddendums {
		t.Errorf("GraphSummaryNode must not include 'addendums': %s", raw)
	}

	wantKeys := []string{
		"addendum_count",
		"archived",
		"body_bytes",
		"created_time",
		"depth",
		"last_activity_time",
		"namespace",
		"namespace_id",
		"note_id",
		"source",
		"tags",
		"title",
		"updated_time",
	}
	gotKeys := make([]string, 0, len(fields))
	for k := range fields {
		gotKeys = append(gotKeys, k)
	}
	slices.Sort(gotKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Errorf("keys = %v, want %v", gotKeys, wantKeys)
	}

	if got := fields["addendum_count"]; got != float64(3) {
		t.Errorf("addendum_count = %v, want 3", got)
	}
	if got := fields["body_bytes"]; got != float64(128) {
		t.Errorf("body_bytes = %v, want 128", got)
	}
	if got := fields["depth"]; got != float64(2) {
		t.Errorf("depth = %v, want 2", got)
	}
	tags, ok := fields["tags"].([]any)
	if !ok || len(tags) != 0 {
		t.Errorf("tags = %#v, want empty JSON array []", fields["tags"])
	}

	emptyResp, err := json.Marshal(graphSummaryResponse{
		Root:  101,
		Nodes: []GraphSummaryNode{},
		Edges: []Edge{},
	})
	if err != nil {
		t.Fatalf("marshaling empty graphSummaryResponse: %v", err)
	}
	if got := string(emptyResp); got != `{"root":101,"nodes":[],"edges":[]}` {
		t.Errorf("empty graphSummaryResponse = %s, want {\"root\":101,\"nodes\":[],\"edges\":[]}", got)
	}
}

func TestWalkNeighborhoodGuards(t *testing.T) {
	checks := []string{
		"owned_edges as not materialized (",
		"array[$1::bigint] as path",
		"w.path || e.to_id",
		"not (e.to_id = any(w.path))",
	}
	for _, want := range checks {
		if !strings.Contains(walkNeighborhood, want) {
			t.Errorf("walkNeighborhood missing %q:\n%s", want, walkNeighborhood)
		}
	}
}

func TestGetNodeSummariesEmpty(t *testing.T) {
	ed := NewEdgeData(nil)
	got, err := ed.GetNodeSummaries(context.Background(), 1, nil)
	if err != nil {
		t.Fatalf("GetNodeSummaries(nil) unexpected error: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("GetNodeSummaries(nil) = %#v, want empty non-nil slice", got)
	}
}

func randomTestUserId(t *testing.T) auth.UserId {
	t.Helper()
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	// Keep within positive signed bigint range and far away from real user IDs.
	val := (binary.LittleEndian.Uint64(buf[:]) & ((1 << 62) - 1)) | (1 << 50)
	return auth.UserId(val)
}

func createTestNamespace(t *testing.T, ctx context.Context, pool *store.Pool, userId auth.UserId, name string) model.NamespaceId {
	t.Helper()
	nsId, err := store.CallAndReturn(ctx, pool, func(conn *pgx.Conn) (model.NamespaceId, error) {
		var id model.NamespaceId
		err := conn.QueryRow(
			ctx,
			`insert into namespaces (user_id, name) values ($1, $2) returning namespace_id`,
			userId, name,
		).Scan(&id)
		return id, err
	})
	if err != nil {
		t.Fatalf("creating namespace %q for user %d: %v", name, userId, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := pool.Call(cleanupCtx, func(conn *pgx.Conn) error {
			_, err := conn.Exec(cleanupCtx, `delete from namespaces where namespace_id = $1 and user_id = $2`, nsId, userId)
			return err
		}); err != nil {
			t.Errorf("cleaning up namespace %d for user %d: %v", nsId, userId, err)
		}
	})
	return nsId
}

func TestLivePostgresGraphCycleTenantAndViews(t *testing.T) {
	dsn := os.Getenv("NOTES_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("NOTES_TEST_POSTGRES_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("pool.Ping: %v", err)
	}

	userA := randomTestUserId(t)
	userB := randomTestUserId(t)
	if userB == userA {
		userB++
	}

	nsNameA := fmt.Sprintf("graph-test-a-%d", userA)
	nsNameB := fmt.Sprintf("graph-test-b-%d", userB)
	nsA := createTestNamespace(t, ctx, pool, userA, nsNameA)
	nsB := createTestNamespace(t, ctx, pool, userB, nsNameB)

	noteData := notes.NewNoteData(pool)
	edgeData := NewEdgeData(pool)
	mux := newTestMux(edgeData, noteData)

	// Multi-byte UTF-8 body verifies octet_length(body) counts bytes, not runes.
	bodyA := "hello 🌍 café"
	noteA, err := noteData.CreateNote(ctx, userA, nsA, "Node A", bodyA, []string{"Beta", "alpha"}, "source-a")
	if err != nil {
		t.Fatalf("CreateNote A: %v", err)
	}
	if _, err := noteData.AddAddendum(ctx, userA, noteA, "first note update"); err != nil {
		t.Fatalf("AddAddendum A#1: %v", err)
	}
	if _, err := noteData.AddAddendum(ctx, userA, noteA, "second note update"); err != nil {
		t.Fatalf("AddAddendum A#2: %v", err)
	}

	noteB, err := noteData.CreateNote(ctx, userA, nsA, "Node B", "", nil, "source-b")
	if err != nil {
		t.Fatalf("CreateNote B: %v", err)
	}

	noteC, err := noteData.CreateNote(ctx, userA, nsA, "Node C", "short", []string{"gamma"}, "source-c")
	if err != nil {
		t.Fatalf("CreateNote C: %v", err)
	}
	if _, err := noteData.AddAddendum(ctx, userA, noteC, "correction on C"); err != nil {
		t.Fatalf("AddAddendum C#1: %v", err)
	}
	if _, err := noteData.SetArchived(ctx, userA, noteC, true); err != nil {
		t.Fatalf("SetArchived C: %v", err)
	}

	noteX, err := noteData.CreateNote(ctx, userB, nsB, "Tenant B Note", "secret", nil, "source-x")
	if err != nil {
		t.Fatalf("CreateNote X: %v", err)
	}

	// Build a 3-node directed cycle: A -> B -> C -> A.
	cycleLinks := []struct {
		from     model.NoteId
		to       model.NoteId
		relation string
	}{
		{noteA, noteB, "relates_to"},
		{noteB, noteC, "depends_on"},
		{noteC, noteA, "supersedes"},
	}
	for _, link := range cycleLinks {
		body := fmt.Sprintf(`{"from":%d,"to":%d,"relation":%q}`, link.from, link.to, link.relation)
		rec := doRequest(mux, http.MethodPost, "/v1/edges", body, &userA)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("link %d->%d (%s): status=%d body=%s", link.from, link.to, link.relation, rec.Code, rec.Body.String())
		}
	}
	// Re-linking an identical edge is an idempotent no-op.
	relink := fmt.Sprintf(`{"from":%d,"to":%d,"relation":"relates_to"}`, noteA, noteB)
	if rec := doRequest(mux, http.MethodPost, "/v1/edges", relink, &userA); rec.Code != http.StatusNoContent {
		t.Fatalf("relink A->B: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Multi-tenant isolation: cross-tenant edges and reads must return 404.
	t.Run("multi-tenant rejection", func(t *testing.T) {
		crossOut := fmt.Sprintf(`{"from":%d,"to":%d,"relation":"relates_to"}`, noteA, noteX)
		if rec := doRequest(mux, http.MethodPost, "/v1/edges", crossOut, &userA); rec.Code != http.StatusNotFound {
			t.Fatalf("POST A->X status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		crossIn := fmt.Sprintf(`{"from":%d,"to":%d,"relation":"relates_to"}`, noteX, noteA)
		if rec := doRequest(mux, http.MethodPost, "/v1/edges", crossIn, &userA); rec.Code != http.StatusNotFound {
			t.Fatalf("POST X->A status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		unlinkTarget := fmt.Sprintf("/v1/edges?from=%d&to=%d&relation=relates_to", noteA, noteB)
		if rec := doRequest(mux, http.MethodDelete, unlinkTarget, "", &userB); rec.Code != http.StatusNotFound {
			t.Fatalf("DELETE A->B by userB status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if rec := doRequest(mux, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph", noteX), "", &userA); rec.Code != http.StatusNotFound {
			t.Fatalf("GET X graph by userA status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if rec := doRequest(mux, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?view=summary", noteX), "", &userA); rec.Code != http.StatusNotFound {
			t.Fatalf("GET X summary graph by userA status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
	})

	// Cycle safety at depth=3.
	t.Run("cycle safety depth 3", func(t *testing.T) {
		nodes, edges, err := edgeData.GetNeighborhood(ctx, userA, noteA, MaxDepth)
		if err != nil {
			t.Fatalf("GetNeighborhood: %v", err)
		}
		if len(nodes) != 3 {
			t.Fatalf("len(nodes) = %d, want 3; nodes=%+v", len(nodes), nodes)
		}
		if nodes[0] != (NodeDepth{NoteId: noteA, Depth: 0}) {
			t.Errorf("nodes[0] = %+v, want {NoteId:%d Depth:0}", nodes[0], noteA)
		}
		depthById := make(map[model.NoteId]int, len(nodes))
		for _, n := range nodes {
			depthById[n.NoteId] = n.Depth
		}
		if depthById[noteB] != 1 || depthById[noteC] != 1 {
			t.Errorf("depths = %v, want B=1 C=1", depthById)
		}
		if len(edges) != 3 {
			t.Fatalf("len(edges) = %d, want 3; edges=%+v", len(edges), edges)
		}

		// Depth 0 returns only the root with no edges.
		d0Nodes, d0Edges, err := edgeData.GetNeighborhood(ctx, userA, noteA, 0)
		if err != nil {
			t.Fatalf("GetNeighborhood(depth=0): %v", err)
		}
		if !slices.Equal(d0Nodes, []NodeDepth{{NoteId: noteA, Depth: 0}}) {
			t.Errorf("depth=0 nodes = %+v, want [{%d 0}]", d0Nodes, noteA)
		}
		if len(d0Edges) != 0 {
			t.Errorf("depth=0 edges = %+v, want empty", d0Edges)
		}
	})

	// Compare ?view=summary, ?view=full, and omitted view.
	t.Run("view summary vs full", func(t *testing.T) {
		summaryRec := doRequest(mux, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?depth=3&view=summary", noteA), "", &userA)
		if summaryRec.Code != http.StatusOK {
			t.Fatalf("summary status = %d, want 200; body=%s", summaryRec.Code, summaryRec.Body.String())
		}

		// Inspect raw JSON to confirm body and addendums are omitted.
		var rawSummary struct {
			Root  model.NoteId     `json:"root"`
			Nodes []map[string]any `json:"nodes"`
			Edges []Edge           `json:"edges"`
		}
		if err := json.Unmarshal(summaryRec.Body.Bytes(), &rawSummary); err != nil {
			t.Fatalf("decoding raw summary: %v", err)
		}
		if rawSummary.Root != noteA || len(rawSummary.Nodes) != 3 || len(rawSummary.Edges) != 3 {
			t.Fatalf("unexpected raw summary envelope: root=%d nodes=%d edges=%d", rawSummary.Root, len(rawSummary.Nodes), len(rawSummary.Edges))
		}
		for i, nodeObj := range rawSummary.Nodes {
			if _, ok := nodeObj["body"]; ok {
				t.Errorf("summary node[%d] must not contain 'body'", i)
			}
			if _, ok := nodeObj["addendums"]; ok {
				t.Errorf("summary node[%d] must not contain 'addendums'", i)
			}
		}

		var summaryResp graphSummaryResponse
		if err := json.Unmarshal(summaryRec.Body.Bytes(), &summaryResp); err != nil {
			t.Fatalf("decoding graphSummaryResponse: %v", err)
		}
		byId := make(map[model.NoteId]GraphSummaryNode, len(summaryResp.Nodes))
		for _, n := range summaryResp.Nodes {
			byId[n.NoteId] = n
		}
		gotA := byId[noteA]
		if gotA.Title != "Node A" || gotA.Namespace != nsNameA || gotA.NamespaceId != nsA || gotA.Source != "source-a" {
			t.Errorf("summary A metadata mismatch: %+v", gotA)
		}
		if !slices.Equal(gotA.Tags, []string{"alpha", "beta"}) {
			t.Errorf("summary A tags = %v, want [alpha beta]", gotA.Tags)
		}
		if gotA.AddendumCount != 2 || gotA.BodyBytes != len(bodyA) || gotA.Depth != 0 || gotA.Archived {
			t.Errorf("summary A stats mismatch: %+v (want addendum_count=2 body_bytes=%d depth=0 archived=false)", gotA, len(bodyA))
		}

		gotB := byId[noteB]
		if gotB.Tags == nil || len(gotB.Tags) != 0 {
			t.Errorf("summary B tags = %#v, want non-nil empty slice", gotB.Tags)
		}
		if gotB.AddendumCount != 0 || gotB.BodyBytes != 0 || gotB.Depth != 1 || gotB.Archived {
			t.Errorf("summary B stats mismatch: %+v", gotB)
		}

		gotC := byId[noteC]
		if gotC.AddendumCount != 1 || gotC.BodyBytes != len("short") || gotC.Depth != 1 || !gotC.Archived {
			t.Errorf("summary C stats mismatch: %+v", gotC)
		}

		fullRec := doRequest(mux, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?depth=3&view=full", noteA), "", &userA)
		if fullRec.Code != http.StatusOK {
			t.Fatalf("full status = %d, want 200; body=%s", fullRec.Code, fullRec.Body.String())
		}
		defaultRec := doRequest(mux, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?depth=3", noteA), "", &userA)
		if defaultRec.Code != http.StatusOK {
			t.Fatalf("default view status = %d, want 200; body=%s", defaultRec.Code, defaultRec.Body.String())
		}
		if fullRec.Body.String() != defaultRec.Body.String() {
			t.Errorf("?view=full differed from omitted view:\nfull:    %s\ndefault: %s", fullRec.Body.String(), defaultRec.Body.String())
		}

		var rawFull struct {
			Nodes []map[string]any `json:"nodes"`
		}
		if err := json.Unmarshal(fullRec.Body.Bytes(), &rawFull); err != nil {
			t.Fatalf("decoding raw full: %v", err)
		}
		for i, nodeObj := range rawFull.Nodes {
			if _, ok := nodeObj["body"]; !ok {
				t.Errorf("full node[%d] missing 'body'", i)
			}
			if _, ok := nodeObj["addendums"]; !ok {
				t.Errorf("full node[%d] missing 'addendums'", i)
			}
		}
	})

	// Direct GetNodeSummaries checks ordering, missing/cross-tenant skipping, and non-nil Tags.
	t.Run("GetNodeSummaries ordering and filtering", func(t *testing.T) {
		input := []NodeDepth{
			{NoteId: noteC, Depth: 2},
			{NoteId: noteX, Depth: 1},           // owned by userB: must be skipped
			{NoteId: 999999999999, Depth: 3},    // nonexistent: must be skipped
			{NoteId: noteB, Depth: 1},
			{NoteId: noteA, Depth: 0},
		}
		summaries, err := edgeData.GetNodeSummaries(ctx, userA, input)
		if err != nil {
			t.Fatalf("GetNodeSummaries: %v", err)
		}
		if len(summaries) != 3 {
			t.Fatalf("len(summaries) = %d, want 3; got=%+v", len(summaries), summaries)
		}
		wantOrder := []struct {
			id    model.NoteId
			depth int
		}{
			{noteC, 2},
			{noteB, 1},
			{noteA, 0},
		}
		for i, want := range wantOrder {
			if summaries[i].NoteId != want.id || summaries[i].Depth != want.depth {
				t.Errorf("summaries[%d] = (id=%d, depth=%d), want (id=%d, depth=%d)", i, summaries[i].NoteId, summaries[i].Depth, want.id, want.depth)
			}
			if summaries[i].Tags == nil {
				t.Errorf("summaries[%d].Tags is nil", i)
			}
		}
	})

	// Unlink default relation and explicit relation.
	t.Run("unlink edges", func(t *testing.T) {
		targetDefault := fmt.Sprintf("/v1/edges?from=%d&to=%d", noteA, noteB)
		if rec := doRequest(mux, http.MethodDelete, targetDefault, "", &userA); rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE default relates_to status = %d, want 204; body=%s", rec.Code, rec.Body.String())
		}
		if rec := doRequest(mux, http.MethodDelete, targetDefault, "", &userA); rec.Code != http.StatusNotFound {
			t.Fatalf("second DELETE A->B status = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		targetExplicit := fmt.Sprintf("/v1/edges?from=%d&to=%d&relation=depends_on", noteB, noteC)
		if rec := doRequest(mux, http.MethodDelete, targetExplicit, "", &userA); rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE depends_on status = %d, want 204; body=%s", rec.Code, rec.Body.String())
		}
	})
}
