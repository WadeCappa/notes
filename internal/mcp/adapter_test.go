package mcp

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/graph"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/namespaces"
	"github.com/WadeCappa/notes/internal/notes"
	"github.com/WadeCappa/notes/internal/store"
)

func testAdapterUserPair(t *testing.T) (auth.UserId, auth.UserId) {
	t.Helper()
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("reading random test user id: %v", err)
	}
	base := auth.UserId(9_000_000_000_000 + (binary.LittleEndian.Uint64(buf[:])%1_000_000_000_000)*2)
	return base, base + 1
}

func assertBadRequest(t *testing.T, err error) {
	t.Helper()
	var apiErr *httpx.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *httpx.Error", err)
	}
	if apiErr.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (err=%v)", apiErr.Status, apiErr)
	}
}

func TestAdapterValidation(t *testing.T) {
	adapter := NewAdapter(nil, nil, nil)
	ctx := context.Background()
	const uid auth.UserId = 42

	t.Run("CreateNamespace empty name", func(t *testing.T) {
		_, err := adapter.CreateNamespace(ctx, uid, "   ", "desc")
		assertBadRequest(t, err)
	})

	t.Run("SearchNotes validation", func(t *testing.T) {
		_, err := adapter.SearchNotes(ctx, uid, SearchParams{View: "bogus"})
		assertBadRequest(t, err)
		_, err = adapter.SearchNotes(ctx, uid, SearchParams{Depth: -1})
		assertBadRequest(t, err)
		_, err = adapter.SearchNotes(ctx, uid, SearchParams{Depth: notes.MaxDepth + 1})
		assertBadRequest(t, err)
		_, err = adapter.SearchNotes(ctx, uid, SearchParams{Limit: -1})
		assertBadRequest(t, err)
		_, err = adapter.SearchNotes(ctx, uid, SearchParams{Limit: notes.MaxLimit + 1})
		assertBadRequest(t, err)
	})

	t.Run("GetNotesBatch validation", func(t *testing.T) {
		_, err := adapter.GetNotesBatch(ctx, uid, nil)
		assertBadRequest(t, err)
		_, err = adapter.GetNotesBatch(ctx, uid, []model.NoteId{})
		assertBadRequest(t, err)
		_, err = adapter.GetNotesBatch(ctx, uid, []model.NoteId{1, 0})
		assertBadRequest(t, err)
		tooMany := make([]model.NoteId, notes.MaxBatchNotes+1)
		for i := range tooMany {
			tooMany[i] = model.NoteId(i + 1)
		}
		_, err = adapter.GetNotesBatch(ctx, uid, tooMany)
		assertBadRequest(t, err)
	})

	t.Run("CreateNote field limits", func(t *testing.T) {
		cases := []struct {
			name  string
			title string
			body  string
			tags  []string
		}{
			{"empty title", "   ", "body", nil},
			{"title over limit", strings.Repeat("a", notes.MaxTitleBytes+1), "body", nil},
			{"body over limit", "title", strings.Repeat("b", notes.MaxBodyBytes+1), nil},
			{"too many tags", "title", "body", make([]string, notes.MaxTags+1)},
			{"tag over limit", "title", "body", []string{strings.Repeat("t", notes.MaxTagBytes+1)}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := adapter.CreateNote(ctx, uid, "", tc.title, tc.body, tc.tags, "")
				assertBadRequest(t, err)
			})
		}
	})

	t.Run("AddAddendum limits", func(t *testing.T) {
		_, err := adapter.AddAddendum(ctx, uid, 1, "  ")
		assertBadRequest(t, err)
		_, err = adapter.AddAddendum(ctx, uid, 1, strings.Repeat("c", notes.MaxAddendumBytes+1))
		assertBadRequest(t, err)
	})

	t.Run("UpdateNoteTags limits", func(t *testing.T) {
		_, err := adapter.UpdateNoteTags(ctx, uid, 1, make([]string, notes.MaxTags+1))
		assertBadRequest(t, err)
		_, err = adapter.UpdateNoteTags(ctx, uid, 1, []string{strings.Repeat("t", notes.MaxTagBytes+1)})
		assertBadRequest(t, err)
	})

	t.Run("GetNoteGraph validation", func(t *testing.T) {
		_, err := adapter.GetNoteGraph(ctx, uid, GraphParams{NoteId: 0})
		assertBadRequest(t, err)
		_, err = adapter.GetNoteGraph(ctx, uid, GraphParams{NoteId: 1, Depth: -1})
		assertBadRequest(t, err)
		_, err = adapter.GetNoteGraph(ctx, uid, GraphParams{NoteId: 1, Depth: graph.MaxDepth + 1})
		assertBadRequest(t, err)
		_, err = adapter.GetNoteGraph(ctx, uid, GraphParams{NoteId: 1, View: "compact"})
		assertBadRequest(t, err)
	})
}

func TestLiveAdapterEndToEnd(t *testing.T) {
	dsn := os.Getenv("NOTES_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("NOTES_TEST_POSTGRES_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(pool.Close)

	userA, userB := testAdapterUserPair(t)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := pool.Raw().Exec(cleanupCtx, `delete from namespaces where user_id = any($1::bigint[])`, []auth.UserId{userA, userB}); err != nil {
			t.Errorf("cleaning up test namespaces: %v", err)
		}
	})

	nsData := namespaces.NewNamespaceData(pool)
	noteData := notes.NewNoteData(pool)
	edgeData := graph.NewEdgeData(pool)
	adapter := NewAdapter(noteData, nsData, edgeData)
	mux := newTestMux(adapter)

	// Empty ListNamespaces returns non-nil empty slice.
	nsList, err := adapter.ListNamespaces(ctx, userA)
	if err != nil {
		t.Fatalf("ListNamespaces empty: %v", err)
	}
	if nsList == nil || len(nsList) != 0 {
		t.Fatalf("ListNamespaces empty = %#v, want non-nil empty slice", nsList)
	}

	// Create namespace for userB and a note inside it so we can verify
	// searching only "default" for userA returns empty (and never leaks userB).
	if _, err := adapter.CreateNamespace(ctx, userB, "secret", "tenant b"); err != nil {
		t.Fatalf("CreateNamespace(userB): %v", err)
	}
	noteB, err := adapter.CreateNote(ctx, userB, "secret", "Tenant B private note", "top secret", []string{"secret"}, "test")
	if err != nil {
		t.Fatalf("CreateNote(userB): %v", err)
	}

	// Also create a non-default namespace and note for userA so we prove
	// searching only "default" before it exists returns [] instead of all userA notes.
	nsOps, err := adapter.CreateNamespace(ctx, userA, "  ops  ", "runbooks")
	if err != nil {
		t.Fatalf("CreateNamespace(userA ops): %v", err)
	}
	if nsOps.Name != "ops" || nsOps.Description != "runbooks" || nsOps.CreatedTime.IsZero() {
		t.Fatalf("unexpected CreateNamespace result: %+v", nsOps)
	}
	if _, err := adapter.CreateNamespace(ctx, userA, "ops", "dup"); err == nil {
		t.Fatalf("expected conflict creating duplicate namespace")
	} else {
		var apiErr *httpx.Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
			t.Fatalf("duplicate namespace err = %v, want 409 conflict", err)
		}
	}

	opsNoteID, err := adapter.CreateNote(ctx, userA, "ops", "Deploy rollback runbook", "revert release tag", []string{"deploy"}, "chat")
	if err != nil {
		t.Fatalf("CreateNote(ops): %v", err)
	}

	// Searching only "default" before default exists must return {"results":[]}, not opsNoteID.
	tr, rpcErr := callTool(t, mux, userA, "search_notes", map[string]any{"namespaces": []string{"default"}})
	if rpcErr != nil || tr.IsError {
		t.Fatalf("search missing default = (%+v, %+v)", tr, rpcErr)
	}
	if tr.Content[0].Text != `{"results":[]}` {
		t.Fatalf("search missing default = %s, want {\"results\":[]}", tr.Content[0].Text)
	}

	// Create note in default namespace (lazy EnsureDefault) and a briefings note.
	defaultNoteID, err := adapter.CreateNote(ctx, userA, "", "Default postgres config", "pool max conns 16", []string{"db"}, "chat")
	if err != nil {
		t.Fatalf("CreateNote(default): %v", err)
	}
	if _, err := adapter.CreateNamespace(ctx, userA, "briefings", "daily briefs"); err != nil {
		t.Fatalf("CreateNamespace(briefings): %v", err)
	}
	briefNoteID, err := adapter.CreateNote(ctx, userA, "briefings", "Daily briefing postgres", "daily noise", nil, "cron")
	if err != nil {
		t.Fatalf("CreateNote(briefings): %v", err)
	}

	// Archive one note in ops to verify ListNamespaces counts.
	if _, err := adapter.ArchiveNote(ctx, userA, opsNoteID); err != nil {
		t.Fatalf("ArchiveNote(ops): %v", err)
	}
	nsList, err = adapter.ListNamespaces(ctx, userA)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	countsByName := make(map[string][2]int, len(nsList))
	for _, ns := range nsList {
		countsByName[ns.Name] = [2]int{ns.NoteCount, ns.ArchivedCount}
	}
	if !reflect.DeepEqual(countsByName["ops"], [2]int{0, 1}) ||
		!reflect.DeepEqual(countsByName["default"], [2]int{1, 0}) ||
		!reflect.DeepEqual(countsByName["briefings"], [2]int{1, 0}) {
		t.Fatalf("unexpected namespace counts: %+v", countsByName)
	}
	if _, err := adapter.RestoreNote(ctx, userA, opsNoteID); err != nil {
		t.Fatalf("RestoreNote(ops): %v", err)
	}

	// GetNote returns httpx.NotFound for missing and cross-tenant IDs.
	for _, badID := range []model.NoteId{999_999_999_999, noteB} {
		_, err := adapter.GetNote(ctx, userA, badID)
		var apiErr *httpx.Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			t.Fatalf("GetNote(%d) err = %v, want 404 NotFound", badID, err)
		}
	}

	// GetNotesBatch deduplicates, preserves order, omits missing/cross-tenant IDs, and returns {"notes":[]}.
	tr, rpcErr = callTool(t, mux, userA, "get_notes_batch", map[string]any{
		"note_ids": []model.NoteId{defaultNoteID, noteB, opsNoteID, defaultNoteID},
	})
	if rpcErr != nil || tr.IsError {
		t.Fatalf("get_notes_batch = (%+v, %+v)", tr, rpcErr)
	}
	batchResp := decodeToolJSON[batchNotesResponse](t, tr)
	if len(batchResp.Notes) != 2 || batchResp.Notes[0].NoteId != defaultNoteID || batchResp.Notes[1].NoteId != opsNoteID {
		t.Fatalf("batch response = %+v", batchResp)
	}
	tr, rpcErr = callTool(t, mux, userA, "get_notes_batch", map[string]any{"note_ids": []model.NoteId{noteB}})
	if rpcErr != nil || tr.IsError || tr.Content[0].Text != `{"notes":[]}` {
		t.Fatalf("empty batch response = (%+v, %+v), want {\"notes\":[]}", tr, rpcErr)
	}

	// SearchNotes with exclude_namespaces hides briefings note and defaults to summary view.
	tr, rpcErr = callTool(t, mux, userA, "search_notes", map[string]any{
		"query":              "postgres",
		"exclude_namespaces": []string{"briefings"},
	})
	if rpcErr != nil || tr.IsError {
		t.Fatalf("search_notes = (%+v, %+v)", tr, rpcErr)
	}
	var searchMap struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &searchMap); err != nil {
		t.Fatalf("decode search_notes: %v", err)
	}
	if len(searchMap.Results) != 1 || model.NoteId(searchMap.Results[0]["note_id"].(float64)) != defaultNoteID {
		t.Fatalf("unexpected search results: %s", tr.Content[0].Text)
	}
	if _, hasBody := searchMap.Results[0]["body"]; hasBody {
		t.Fatalf("summary view unexpectedly included body: %s", tr.Content[0].Text)
	}
	// Verify briefNoteID is excluded even in browse mode.
	tr, rpcErr = callTool(t, mux, userA, "search_notes", map[string]any{
		"exclude_namespaces": []string{"briefings"},
		"view":               "full",
	})
	if rpcErr != nil || tr.IsError {
		t.Fatalf("browse search = (%+v, %+v)", tr, rpcErr)
	}
	browseResp := decodeToolJSON[searchNotesResponse](t, tr)
	for _, r := range browseResp.Results {
		if r.NoteId == briefNoteID {
			t.Fatalf("excluded briefing note %d appeared in browse results", briefNoteID)
		}
	}

	// AddAddendum & UpdateNoteTags.
	if _, err := adapter.AddAddendum(ctx, userA, defaultNoteID, "raised pool max conns to 24"); err != nil {
		t.Fatalf("AddAddendum: %v", err)
	}
	updated, err := adapter.UpdateNoteTags(ctx, userA, defaultNoteID, []string{"Postgres", "Pool"})
	if err != nil {
		t.Fatalf("UpdateNoteTags: %v", err)
	}
	updatedNote := updated.(notes.Note)
	if !reflect.DeepEqual(updatedNote.Tags, []string{"pool", "postgres"}) || len(updatedNote.Addendums) != 1 {
		t.Fatalf("updated note = %+v", updatedNote)
	}

	// Isolated graph returns non-nil empty edges slice.
	tr, rpcErr = callTool(t, mux, userA, "get_note_graph", map[string]any{"note_id": opsNoteID})
	if rpcErr != nil || tr.IsError {
		t.Fatalf("isolated graph = (%+v, %+v)", tr, rpcErr)
	}
	if !strings.Contains(tr.Content[0].Text, `"edges":[]`) {
		t.Fatalf("expected non-null empty edges in %s", tr.Content[0].Text)
	}

	// Link, inspect summary & full graphs, unlink.
	if err := adapter.LinkNotes(ctx, userA, opsNoteID, defaultNoteID, model.DependsOn); err != nil {
		t.Fatalf("LinkNotes: %v", err)
	}
	sumRaw, err := adapter.GetNoteGraph(ctx, userA, GraphParams{NoteId: opsNoteID, Depth: 1, View: "summary"})
	if err != nil {
		t.Fatalf("GetNoteGraph summary: %v", err)
	}
	sumGraph := sumRaw.(graphSummaryResponse)
	if sumGraph.Root != opsNoteID || len(sumGraph.Nodes) != 2 || len(sumGraph.Edges) != 1 {
		t.Fatalf("summary graph = %+v", sumGraph)
	}
	fullRaw, err := adapter.GetNoteGraph(ctx, userA, GraphParams{NoteId: opsNoteID, Depth: 1, View: "full"})
	if err != nil {
		t.Fatalf("GetNoteGraph full: %v", err)
	}
	fullGraph := fullRaw.(graphResponse)
	if fullGraph.Root != opsNoteID || len(fullGraph.Nodes) != 2 || len(fullGraph.Edges) != 1 {
		t.Fatalf("full graph = %+v", fullGraph)
	}
	if err := adapter.UnlinkNotes(ctx, userA, opsNoteID, defaultNoteID, model.DependsOn); err != nil {
		t.Fatalf("UnlinkNotes: %v", err)
	}

	// consolidate_note rejects cross-tenant old_note_id before creating any orphan note.
	tr, rpcErr = callTool(t, mux, userA, "consolidate_note", map[string]any{
		"old_note_ids": []model.NoteId{opsNoteID, noteB},
		"title":        "Should not exist",
		"body":         "Should not exist",
	})
	if rpcErr != nil || !tr.IsError {
		t.Fatalf("cross-tenant consolidate = (%+v, %+v), want isError:true", tr, rpcErr)
	}
	afterFail, err := adapter.SearchNotes(ctx, userA, SearchParams{IncludeArchived: true, Limit: 50, View: "summary"})
	if err != nil {
		t.Fatalf("SearchNotes after failed consolidate: %v", err)
	}
	if len(afterFail.(searchNotesResponse).Results) != 3 {
		t.Fatalf("expected 3 notes after failed consolidate, got %d", len(afterFail.(searchNotesResponse).Results))
	}

	// consolidate_note happy path creates replacement, links supersedes, and archives old notes.
	tr, rpcErr = callTool(t, mux, userA, "consolidate_note", map[string]any{
		"old_note_ids": []model.NoteId{opsNoteID, defaultNoteID},
		"namespace":    "ops",
		"title":        "Consolidated deploy and postgres note",
		"body":         "Revert release tag and pool max conns 24",
		"tags":         []string{"consolidated"},
	})
	if rpcErr != nil || tr.IsError {
		t.Fatalf("consolidate_note = (%+v, %+v)", tr, rpcErr)
	}
	cons := decodeToolJSON[consolidateNoteResult](t, tr)
	if !reflect.DeepEqual(cons.SupersededIds, []model.NoteId{opsNoteID, defaultNoteID}) ||
		!reflect.DeepEqual(cons.ArchivedIds, []model.NoteId{opsNoteID, defaultNoteID}) {
		t.Fatalf("consolidate result = %+v", cons)
	}
	gRaw, err := adapter.GetNoteGraph(ctx, userA, GraphParams{NoteId: cons.NoteId, Depth: 1, View: "summary"})
	if err != nil {
		t.Fatalf("GetNoteGraph after consolidate: %v", err)
	}
	g := gRaw.(graphSummaryResponse)
	if len(g.Edges) != 2 || g.Edges[0].Relation != model.Supersedes || g.Edges[1].Relation != model.Supersedes {
		t.Fatalf("expected 2 supersedes edges, got %+v", g.Edges)
	}
	oldNoteRaw, err := adapter.GetNote(ctx, userA, opsNoteID)
	if err != nil {
		t.Fatalf("GetNote(old ops): %v", err)
	}
	if !oldNoteRaw.(notes.Note).Archived {
		t.Fatalf("expected superseded note %d to be archived", opsNoteID)
	}
}
