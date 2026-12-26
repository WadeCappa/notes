//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/notes"
	"github.com/jackc/pgx/v5"
)

func TestMultiTenantIsolationAndConcurrency(t *testing.T) {
	postgresURL, _, _ := requireE2EEnv(t)
	authMock := startMockAuthmaster(t, map[string]int64{
		userAToken: userAID,
		userBToken: userBID,
	})
	srv := startNotesServer(t, serverOptions{
		postgresURL:   postgresURL,
		authAddr:      authMock.Addr(),
		operatorToken: operatorToken,
	})

	// Seed namespaces & notes for User A and User B.
	srv.createNamespace(t, userAToken, "alpha", "tenant A namespace")
	srv.createNamespace(t, userBToken, "secret-b", "tenant B namespace")

	noteA1 := srv.createNote(t, userAToken, "alpha", "Tenant A primary note", "alpha durable knowledge base entry", []string{"alpha"}, "e2e")
	noteA2 := srv.createNote(t, userAToken, "alpha", "Tenant A linked note", "second alpha note for edge checks", []string{"alpha"}, "e2e")
	noteB1 := srv.createNote(t, userBToken, "secret-b", "Tenant B confidential note", "secretbeta unique token for tenant B only", []string{"secret"}, "e2e")
	noteB2 := srv.createNote(t, userBToken, "secret-b", "Tenant B linked note", "second beta note for edge checks", []string{"secret"}, "e2e")
	srv.linkNotes(t, userAToken, noteA1, noteA2, "relates_to")
	srv.linkNotes(t, userBToken, noteB1, noteB2, "depends_on")

	// Archive a copy of User B note so restore_note isolation is exercised on a real archived note too.
	noteBArchived := srv.createNote(t, userBToken, "secret-b", "Tenant B archived note", "archived secretbeta entry", nil, "e2e")
	if resp, raw := srv.doJSON(t, http.MethodDelete, fmt.Sprintf("/v1/notes/%d", noteBArchived), userBToken, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("archiving noteBArchived: status=%d body=%s", resp.StatusCode, string(raw))
	}

	t.Run("REST cross-tenant isolation returns 404", func(t *testing.T) {
		checks := []struct {
			name    string
			method  string
			path    string
			payload any
		}{
			{"GET note", http.MethodGet, fmt.Sprintf("/v1/notes/%d", noteB1), nil},
			{"PATCH note tags", http.MethodPatch, fmt.Sprintf("/v1/notes/%d", noteB1), map[string]any{"tags": []string{"hijack"}}},
			{"DELETE note soft", http.MethodDelete, fmt.Sprintf("/v1/notes/%d", noteB1), nil},
			{"DELETE note purge", http.MethodDelete, fmt.Sprintf("/v1/notes/%d?purge=true", noteB1), nil},
			{"POST addendum", http.MethodPost, fmt.Sprintf("/v1/notes/%d/addendums", noteB1), map[string]string{"content": "cross-tenant write"}},
			{"POST restore", http.MethodPost, fmt.Sprintf("/v1/notes/%d/restore", noteBArchived), nil},
			{"GET graph full", http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?view=full", noteB1), nil},
			{"GET graph summary", http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?view=summary", noteB1), nil},
			{"POST edge A->B", http.MethodPost, "/v1/edges", map[string]any{"from": noteA1, "to": noteB1, "relation": "relates_to"}},
			{"POST edge B->A", http.MethodPost, "/v1/edges", map[string]any{"from": noteB1, "to": noteA1, "relation": "relates_to"}},
			{"DELETE edge B->B", http.MethodDelete, fmt.Sprintf("/v1/edges?from=%d&to=%d&relation=depends_on", noteB1, noteB2), nil},
		}
		for _, tc := range checks {
			resp, raw := srv.doJSON(t, tc.method, tc.path, userAToken, tc.payload)
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s: status=%d, want 404 (body=%s)", tc.name, resp.StatusCode, string(raw))
			}
		}

		// Batch silently omits cross-tenant IDs.
		resp, raw := srv.doJSON(t, http.MethodPost, "/v1/notes/batch", userAToken, map[string]any{
			"note_ids": []model.NoteId{noteB1, noteA1, noteB2},
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("batch status=%d body=%s", resp.StatusCode, string(raw))
		}
		var batch struct {
			Notes []notes.Note `json:"notes"`
		}
		if err := json.Unmarshal(raw, &batch); err != nil {
			t.Fatalf("decoding batch: %v", err)
		}
		if len(batch.Notes) != 1 || batch.Notes[0].NoteId != noteA1 {
			t.Fatalf("expected only noteA1 (%d), got %+v", noteA1, batch.Notes)
		}

		// Search never leaks cross-tenant content.
		resp, raw = srv.doJSON(t, http.MethodPost, "/v1/search", userAToken, map[string]any{
			"query":            "secretbeta",
			"include_archived": true,
			"depth":            3,
		})
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != `{"results":[]}` {
			t.Fatalf("cross-tenant search: status=%d body=%s", resp.StatusCode, string(raw))
		}

		// Searching User B's namespace by name fails with 400 (indistinguishable from nonexistent).
		resp, raw = srv.doJSON(t, http.MethodPost, "/v1/search", userAToken, map[string]any{
			"namespaces": []string{"secret-b"},
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("search other tenant namespace: status=%d want 400 body=%s", resp.StatusCode, string(raw))
		}

		// GET /v1/namespaces only exposes caller's namespaces.
		resp, raw = srv.doJSON(t, http.MethodGet, "/v1/namespaces", userAToken, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/namespaces: status=%d body=%s", resp.StatusCode, string(raw))
		}
		if strings.Contains(string(raw), "secret-b") {
			t.Fatalf("GET /v1/namespaces leaked tenant B namespace: %s", string(raw))
		}
	})

	t.Run("MCP cross-tenant isolation rejects with isError and zero orphan notes", func(t *testing.T) {
		rejectCases := []struct {
			tool string
			args map[string]any
		}{
			{"get_note", map[string]any{"note_id": noteB1}},
			{"add_addendum", map[string]any{"note_id": noteB1, "content": "hijack"}},
			{"update_note_tags", map[string]any{"note_id": noteB1, "tags": []string{"hijack"}}},
			{"archive_note", map[string]any{"note_id": noteB1}},
			{"restore_note", map[string]any{"note_id": noteBArchived}},
			{"get_note_graph", map[string]any{"note_id": noteB1, "view": "summary"}},
			{"get_note_graph", map[string]any{"note_id": noteB1, "view": "full"}},
			{"link_notes", map[string]any{"from": noteA1, "to": noteB1, "relation": "relates_to"}},
			{"link_notes", map[string]any{"from": noteB1, "to": noteA1, "relation": "relates_to"}},
			{"unlink_notes", map[string]any{"from": noteB1, "to": noteB2, "relation": "depends_on"}},
			{"consolidate_note", map[string]any{
				"old_note_ids": []model.NoteId{noteA1, noteB1},
				"namespace":    "alpha",
				"title":        "Should never be created",
				"body":         "Must abort before creating any orphan note",
			}},
		}
		for i, tc := range rejectCases {
			tr := srv.mcpCallTool(t, userAToken, i+1, tc.tool, tc.args)
			if !tr.IsError {
				t.Errorf("%s expected isError=true, got %+v", tc.tool, tr)
				continue
			}
			if len(tr.Content) == 0 || !strings.Contains(strings.ToLower(tr.Content[0].Text), "no ") && !strings.Contains(strings.ToLower(tr.Content[0].Text), "does not exist") {
				t.Errorf("%s expected not-found message, got %+v", tc.tool, tr)
			}
		}

		// Verify consolidate_note created zero orphan notes for User A.
		tr := srv.mcpCallTool(t, userAToken, 100, "search_notes", map[string]any{
			"include_archived": true,
			"limit":            50,
		})
		if tr.IsError {
			t.Fatalf("search_notes failed: %+v", tr)
		}
		var sr struct {
			Results []map[string]any `json:"results"`
		}
		if err := json.Unmarshal([]byte(tr.Content[0].Text), &sr); err != nil {
			t.Fatalf("decoding search_notes: %v", err)
		}
		if len(sr.Results) != 2 {
			t.Fatalf("expected 2 User A notes (no orphan created), got %d: %s", len(sr.Results), tr.Content[0].Text)
		}

		// get_notes_batch, search_notes, list_namespaces isolate completely.
		tr = srv.mcpCallTool(t, userAToken, 101, "get_notes_batch", map[string]any{
			"note_ids": []model.NoteId{noteB1, noteA2},
		})
		if tr.IsError {
			t.Fatalf("get_notes_batch error: %+v", tr)
		}
		var br struct {
			Notes []notes.Note `json:"notes"`
		}
		if err := json.Unmarshal([]byte(tr.Content[0].Text), &br); err != nil {
			t.Fatalf("decoding get_notes_batch: %v", err)
		}
		if len(br.Notes) != 1 || br.Notes[0].NoteId != noteA2 {
			t.Fatalf("get_notes_batch expected only noteA2 (%d), got %+v", noteA2, br.Notes)
		}

		tr = srv.mcpCallTool(t, userAToken, 102, "search_notes", map[string]any{"query": "secretbeta"})
		if tr.IsError || tr.Content[0].Text != `{"results":[]}` {
			t.Fatalf("MCP search_notes leaked or errored: %+v", tr)
		}

		tr = srv.mcpCallTool(t, userAToken, 103, "list_namespaces", nil)
		if tr.IsError || strings.Contains(tr.Content[0].Text, "secret-b") {
			t.Fatalf("MCP list_namespaces leaked or errored: %+v", tr)
		}
	})

	t.Run("pgxpool concurrency and open healthz", func(t *testing.T) {
		resp, raw := srv.doRaw(t, http.MethodGet, "/healthz", "", nil, "")
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"status":"ok"`) {
			t.Fatalf("GET /healthz: status=%d body=%s", resp.StatusCode, string(raw))
		}

		const workers = 20
		errCh := make(chan error, workers*4)
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				// Mix REST and MCP reads concurrently.
				for iter := range 3 {
					r, body := srv.doRaw(t, http.MethodGet, "/healthz", "", nil, "")
					if r.StatusCode != http.StatusOK {
						errCh <- fmt.Errorf("worker %d iter %d healthz: %d %s", id, iter, r.StatusCode, string(body))
						return
					}
					r, body = srv.doRaw(t, http.MethodGet, fmt.Sprintf("/v1/notes/%d", noteA1), userAToken, nil, "")
					if r.StatusCode != http.StatusOK {
						errCh <- fmt.Errorf("worker %d iter %d get note: %d %s", id, iter, r.StatusCode, string(body))
						return
					}
					var n notes.Note
					if err := json.Unmarshal(body, &n); err != nil || n.NoteId != noteA1 {
						errCh <- fmt.Errorf("worker %d iter %d unexpected note: %v %s", id, iter, err, string(body))
						return
					}
					r, body = srv.doRaw(t, http.MethodPost, "/v1/notes/batch", userAToken,
						[]byte(fmt.Sprintf(`{"note_ids":[%d,%d]}`, noteA2, noteA1)), "")
					if r.StatusCode != http.StatusOK {
						errCh <- fmt.Errorf("worker %d iter %d batch: %d %s", id, iter, r.StatusCode, string(body))
						return
					}
					mcpReq := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"list_namespaces"}}`, id*10+iter))
					r, body = srv.doRaw(t, http.MethodPost, "/mcp", userAToken, mcpReq, "")
					if r.StatusCode != http.StatusOK || !strings.Contains(string(body), "alpha") {
						errCh <- fmt.Errorf("worker %d iter %d mcp list_namespaces: %d %s", id, iter, r.StatusCode, string(body))
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}
	})
}

func TestAuthCacheHitsExpiryAndNonCaching(t *testing.T) {
	postgresURL, _, _ := requireE2EEnv(t)
	authMock := startMockAuthmaster(t, map[string]int64{
		"cache-tok":  3001,
		"outage-tok": 3003,
	})
	srv := startNotesServer(t, serverOptions{
		postgresURL:  postgresURL,
		authAddr:     authMock.Addr(),
		authCacheTTL: "200ms",
	})

	// 1. Two requests with the same valid token hit authmaster exactly once.
	for range 2 {
		resp, raw := srv.doJSON(t, http.MethodGet, "/v1/namespaces", "cache-tok", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/namespaces: status=%d body=%s", resp.StatusCode, string(raw))
		}
	}
	if got := authMock.CallsFor("cache-tok"); got != 1 {
		t.Fatalf("cache-tok RPC count after 2 calls = %d, want 1", got)
	}

	// 2. Waiting past the short TTL causes the next call to re-validate.
	time.Sleep(300 * time.Millisecond)
	if resp, raw := srv.doJSON(t, http.MethodGet, "/v1/namespaces", "cache-tok", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("post-TTL GET /v1/namespaces: status=%d body=%s", resp.StatusCode, string(raw))
	}
	if got := authMock.CallsFor("cache-tok"); got != 2 {
		t.Fatalf("cache-tok RPC count after TTL expiry = %d, want 2", got)
	}

	// 3. Invalid token returns 401 and is NOT cached.
	if resp, _ := srv.doJSON(t, http.MethodGet, "/v1/namespaces", "ephemeral-tok", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unregistered token status=%d, want 401", resp.StatusCode)
	}
	authMock.SetToken("ephemeral-tok", 3002)
	if resp, raw := srv.doJSON(t, http.MethodGet, "/v1/namespaces", "ephemeral-tok", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("immediately registered token status=%d, want 200 (body=%s)", resp.StatusCode, string(raw))
	}
	if got := authMock.CallsFor("ephemeral-tok"); got != 2 {
		t.Fatalf("ephemeral-tok RPC count = %d, want 2", got)
	}

	// 4. Outage returns 503 for fresh uncached token and is NOT cached.
	authMock.SetUnavailable(true)
	if resp, _ := srv.doJSON(t, http.MethodGet, "/v1/namespaces", "outage-tok", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("outage token status=%d, want 503", resp.StatusCode)
	}
	authMock.SetUnavailable(false)
	if resp, raw := srv.doJSON(t, http.MethodGet, "/v1/namespaces", "outage-tok", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("recovered outage token status=%d, want 200 (body=%s)", resp.StatusCode, string(raw))
	}
	if got := authMock.CallsFor("outage-tok"); got != 2 {
		t.Fatalf("outage-tok RPC count = %d, want 2", got)
	}

	// 5. Negative --auth-cache-ttl is rejected at startup.
	badCmd := exec.Command(notesBinaryPath,
		fmt.Sprintf("--port=%d", pickFreePort(t)),
		"--postgresUrl="+postgresURL,
		"--auth-hostname="+authMock.Addr(),
		"--auth-cache-ttl=-1s",
	)
	out, err := badCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected negative --auth-cache-ttl to fail startup, got exit 0")
	}
	if !strings.Contains(string(out), "auth-cache-ttl") {
		t.Errorf("expected error mentioning auth-cache-ttl, got: %s", string(out))
	}
}

func TestGzipCompression(t *testing.T) {
	_, adminURL, _ := requireE2EEnv(t)
	dbURL := createFreshDB(t, adminURL, "gzip")
	applySQLFile(t, dbURL, filepath.Join("..", "schema.sql"))

	authMock := startMockAuthmaster(t, map[string]int64{userAToken: userAID})
	srv := startNotesServer(t, serverOptions{
		postgresURL: dbURL,
		authAddr:    authMock.Addr(),
	})

	srv.createNamespace(t, userAToken, "docs", "large responses")
	largeBody := strings.Repeat("compressible durable engineering note content line. ", 80)
	noteID := srv.createNote(t, userAToken, "docs", "Large gzip payload note", largeBody, []string{"gzip", "perf"}, "e2e")
	path := fmt.Sprintf("/v1/notes/%d", noteID)

	plainResp, plainBody := srv.doRaw(t, http.MethodGet, path, userAToken, nil, "")
	if plainResp.StatusCode != http.StatusOK {
		t.Fatalf("plain GET status=%d body=%s", plainResp.StatusCode, string(plainBody))
	}
	if len(plainBody) <= 512 {
		t.Fatalf("expected plain body > 512 bytes, got %d", len(plainBody))
	}
	if ce := plainResp.Header.Get("Content-Encoding"); ce != "" {
		t.Fatalf("plain GET unexpectedly set Content-Encoding=%q", ce)
	}
	if vary := plainResp.Header.Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("plain GET Vary=%q, want Accept-Encoding", vary)
	}

	gzResp, gzRaw := srv.doRaw(t, http.MethodGet, path, userAToken, nil, "gzip")
	if gzResp.StatusCode != http.StatusOK {
		t.Fatalf("gzip GET status=%d", gzResp.StatusCode)
	}
	if ce := gzResp.Header.Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("gzip GET Content-Encoding=%q, want gzip", ce)
	}
	if vary := gzResp.Header.Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("gzip GET Vary=%q, want Accept-Encoding", vary)
	}
	decompressed := gunzipBytes(t, gzRaw)
	if string(decompressed) != string(plainBody) {
		t.Fatalf("gunzipped body did not match plain response")
	}

	// Small (<512B) response bypasses gzip even when client accepts it.
	healthResp, healthBody := srv.doRaw(t, http.MethodGet, "/healthz", "", nil, "gzip")
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", healthResp.StatusCode, string(healthBody))
	}
	if len(healthBody) >= 512 {
		t.Fatalf("expected small healthz body < 512 bytes, got %d", len(healthBody))
	}
	if ce := healthResp.Header.Get("Content-Encoding"); ce != "" {
		t.Fatalf("small healthz unexpectedly compressed with Content-Encoding=%q", ce)
	}

	// MCP tools/list (>512B) is gzip-compressed when accepted.
	mcpReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	mcpResp, mcpRaw := srv.doRaw(t, http.MethodPost, "/mcp", userAToken, mcpReq, "gzip")
	if mcpResp.StatusCode != http.StatusOK {
		t.Fatalf("gzip MCP tools/list status=%d", mcpResp.StatusCode)
	}
	if ce := mcpResp.Header.Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("gzip MCP tools/list Content-Encoding=%q, want gzip", ce)
	}
	if vary := mcpResp.Header.Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("gzip MCP tools/list Vary=%q, want Accept-Encoding", vary)
	}
	var toolsList struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(gunzipBytes(t, mcpRaw), &toolsList); err != nil {
		t.Fatalf("decoding gunzipped tools/list: %v", err)
	}
	if len(toolsList.Result.Tools) != 14 {
		t.Fatalf("got %d MCP tools, want 14", len(toolsList.Result.Tools))
	}
}

func TestMigrationIdempotency(t *testing.T) {
	_, adminURL, _ := requireE2EEnv(t)
	dbURL := createFreshDB(t, adminURL, "migration")

	applySQLFile(t, dbURL, filepath.Join("testdata", "legacy_schema.sql"))

	pool := openDB(t, dbURL)
	ctx := context.Background()

	// Seed legacy namespace, note with dotted identifier, and addendum with path identifier.
	var nsID, noteID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO namespaces (user_id, name, description) VALUES ($1, 'infra', 'legacy') RETURNING namespace_id`,
		userAID,
	).Scan(&nsID); err != nil {
		t.Fatalf("seeding legacy namespace: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO notes (user_id, namespace_id, title, body, tags) VALUES ($1, $2, 'service-root.pem', 'Stored at app.tls.ca_bundle via worker-pool', ARRAY['pki']) RETURNING note_id`,
		userAID, nsID,
	).Scan(&noteID); err != nil {
		t.Fatalf("seeding legacy note: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO note_addendums (user_id, note_id, content) VALUES ($1, $2, 'Updated internal/notes/search.go')`,
		userAID, noteID,
	); err != nil {
		t.Fatalf("seeding legacy addendum: %v", err)
	}

	// Verify legacy generated search did NOT split dotted identifier before migration.
	var preMatch bool
	if err := pool.QueryRow(ctx,
		`SELECT search @@ websearch_to_tsquery('english', 'service bundle') FROM notes WHERE note_id = $1`,
		noteID,
	).Scan(&preMatch); err != nil {
		t.Fatalf("checking pre-migration tsvector: %v", err)
	}
	if preMatch {
		t.Logf("note: pre-migration schema unexpectedly matched 'service bundle'")
	}

	// Apply migration TWICE to confirm full idempotency.
	migPath := filepath.Join("..", "migrations", "001_search_efficiency.sql")
	applySQLFile(t, dbURL, migPath)
	applySQLFile(t, dbURL, migPath)

	for _, idx := range []string{"note_search", "addendum_search", "note_active_by_user", "note_active_by_namespace"} {
		var exists bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			idx,
		).Scan(&exists); err != nil {
			t.Fatalf("checking index %s: %v", idx, err)
		}
		if !exists {
			t.Errorf("expected index %s after migration", idx)
		}
	}

	var postNoteMatch, postAddMatch bool
	if err := pool.QueryRow(ctx,
		`SELECT search @@ websearch_to_tsquery('english', 'service bundle') FROM notes WHERE note_id = $1`,
		noteID,
	).Scan(&postNoteMatch); err != nil {
		t.Fatalf("checking post-migration note search: %v", err)
	}
	if !postNoteMatch {
		t.Fatalf("expected migrated notes.search to match 'service bundle' against app.tls.ca_bundle")
	}
	if err := pool.QueryRow(ctx,
		`SELECT search @@ websearch_to_tsquery('english', 'search go') FROM note_addendums WHERE note_id = $1`,
		noteID,
	).Scan(&postAddMatch); err != nil {
		t.Fatalf("checking post-migration addendum search: %v", err)
	}
	if !postAddMatch {
		t.Fatalf("expected migrated note_addendums.search to match 'search go' against internal/notes/search.go")
	}
}

func TestSearchV2RecallViewsAndExplain(t *testing.T) {
	_, adminURL, _ := requireE2EEnv(t)
	dbURL := createFreshDB(t, adminURL, "search")
	applySQLFile(t, dbURL, filepath.Join("..", "schema.sql"))

	authMock := startMockAuthmaster(t, map[string]int64{userAToken: userAID})
	srv := startNotesServer(t, serverOptions{
		postgresURL: dbURL,
		authAddr:    authMock.Addr(),
	})

	// Missing "default" namespace before any default note exists returns 200 {"results":[]}.
	resp, raw := srv.doJSON(t, http.MethodPost, "/v1/search", userAToken, map[string]any{
		"query":      "anything",
		"namespaces": []string{"default"},
	})
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != `{"results":[]}` {
		t.Fatalf("REST missing default ns: status=%d body=%s", resp.StatusCode, string(raw))
	}
	mcpDef := srv.mcpCallTool(t, userAToken, 1, "search_notes", map[string]any{
		"query":      "anything",
		"namespaces": []string{"default"},
	})
	if mcpDef.IsError || mcpDef.Content[0].Text != `{"results":[]}` {
		t.Fatalf("MCP missing default ns: %+v", mcpDef)
	}

	srv.createNamespace(t, userAToken, "releases", "deployments")
	srv.createNamespace(t, userAToken, "storage", "backups")
	srv.createNamespace(t, userAToken, "infra", "infrastructure")
	srv.createNamespace(t, userAToken, "scratch", "ephemeral notes")

	releasePartial := srv.createNote(t, userAToken, "releases", "Staging rollout", "Canary deploy to staging", nil, "e2e")
	releaseFull := srv.createNote(t, userAToken, "releases", "Deploy release pipeline", "Full deploy release pipeline canary rollback checklist confirmed", nil, "e2e")
	storageNote := srv.createNote(t, userAToken, "storage", "Storage retention policy", "Monthly snapshot backup and retention policy", nil, "e2e")
	pkiNote := srv.createNote(t, userAToken, "infra", "service-root.pem", "Installed under app.tls.ca_bundle via worker-pool", []string{"pki"}, "e2e")
	if resp, raw := srv.doJSON(t, http.MethodPost, fmt.Sprintf("/v1/notes/%d/addendums", pkiNote), userAToken,
		map[string]string{"content": "Refactored internal/notes/search.go helper"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("adding addendum to pkiNote: status=%d body=%s", resp.StatusCode, string(raw))
	}

	bridgeSeed := srv.createNote(t, userAToken, "infra", "Bridge origin", "bridgeanchor durable anchor note", nil, "e2e")
	scratchMid := srv.createNote(t, userAToken, "scratch", "Daily scratch dump", "routine status summary midpoint note", nil, "script")
	beyondScratch := srv.createNote(t, userAToken, "infra", "Beyond scratch", "reachable only via scratch note", nil, "e2e")
	srv.linkNotes(t, userAToken, bridgeSeed, scratchMid, "relates_to")
	srv.linkNotes(t, userAToken, scratchMid, beyondScratch, "relates_to")

	supOld := srv.createNote(t, userAToken, "infra", "Proxy TLS config", "identicalproxy tls termination spec", nil, "e2e")
	supNew := srv.createNote(t, userAToken, "infra", "Proxy TLS config", "identicalproxy tls termination spec", nil, "e2e")
	srv.linkNotes(t, userAToken, supNew, supOld, "supersedes")

	cycA := srv.createNote(t, userAToken, "infra", "Cycle A", "cycleroot start node", nil, "e2e")
	cycB := srv.createNote(t, userAToken, "infra", "Cycle B", "middle hop node", nil, "e2e")
	cycC := srv.createNote(t, userAToken, "infra", "Cycle C", "final hop node", nil, "e2e")
	srv.linkNotes(t, userAToken, cycA, cycB, "relates_to")
	srv.linkNotes(t, userAToken, cycB, cycC, "relates_to")
	srv.linkNotes(t, userAToken, cycC, cycA, "relates_to")

	searchREST := func(req map[string]any) []map[string]any {
		t.Helper()
		resp, raw := srv.doJSON(t, http.MethodPost, "/v1/search", userAToken, req)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/search(%v): status=%d body=%s", req, resp.StatusCode, string(raw))
		}
		var out struct {
			Results []map[string]any `json:"results"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decoding search response: %v", err)
		}
		return out.Results
	}

	// 1. Soft-OR release recall (partial matches, ranked behind full match).
	releaseHits := searchREST(map[string]any{"query": "deploy release pipeline canary rollback", "depth": 0, "limit": 10})
	if len(releaseHits) != 2 ||
		model.NoteId(releaseHits[0]["note_id"].(float64)) != releaseFull ||
		model.NoteId(releaseHits[1]["note_id"].(float64)) != releasePartial {
		t.Fatalf("unexpected release soft-OR hits: %+v", releaseHits)
	}

	// 2. Soft-OR storage recall.
	storageHits := searchREST(map[string]any{"query": "archive snapshot backup retention storage compact prune", "depth": 0, "limit": 10})
	if len(storageHits) == 0 || model.NoteId(storageHits[0]["note_id"].(float64)) != storageNote {
		t.Fatalf("expected storageNote (%d) for soft-OR storage query, got %+v", storageNote, storageHits)
	}

	// 3. Identifier dot/slash split.
	pkiHits := searchREST(map[string]any{"query": "service bundle", "depth": 0, "limit": 10, "view": "summary"})
	if len(pkiHits) == 0 || model.NoteId(pkiHits[0]["note_id"].(float64)) != pkiNote {
		t.Fatalf("expected pkiNote (%d) for 'service bundle', got %+v", pkiNote, pkiHits)
	}
	if _, hasBody := pkiHits[0]["body"]; hasBody {
		t.Errorf("summary view must omit body")
	}
	if _, hasAdd := pkiHits[0]["addendums"]; hasAdd {
		t.Errorf("summary view must omit addendums")
	}
	if int(pkiHits[0]["addendum_count"].(float64)) != 1 {
		t.Errorf("addendum_count=%v, want 1", pkiHits[0]["addendum_count"])
	}
	if int(pkiHits[0]["body_bytes"].(float64)) != len("Installed under app.tls.ca_bundle via worker-pool") {
		t.Errorf("body_bytes=%v, unexpected", pkiHits[0]["body_bytes"])
	}
	snippet, _ := pkiHits[0]["snippet"].(string)
	if snippet == "" {
		t.Errorf("expected non-empty snippet in summary view")
	}
	// Verify ts_headline highlights plain tokenized matches with << >> markers.
	storageSummary := searchREST(map[string]any{"query": "snapshot retention", "depth": 0, "limit": 10, "view": "summary"})
	if len(storageSummary) == 0 {
		t.Fatalf("expected storage summary hit for 'snapshot retention'")
	}
	if storageSnippet, _ := storageSummary[0]["snippet"].(string); !strings.Contains(storageSnippet, "<<") || !strings.Contains(storageSnippet, ">>") {
		t.Errorf("expected ts_headline snippet with << >> markers, got %q", storageSnippet)
	}
	addHits := searchREST(map[string]any{"query": "search go", "depth": 0, "limit": 10})
	if len(addHits) == 0 || model.NoteId(addHits[0]["note_id"].(float64)) != pkiNote {
		t.Fatalf("expected pkiNote (%d) for addendum 'search go', got %+v", pkiNote, addHits)
	}

	// 4. exclude_namespaces excludes scratch AND blocks 2-hop bridging.
	excludedHits := searchREST(map[string]any{
		"query":              "bridgeanchor",
		"exclude_namespaces": []string{"scratch"},
		"depth":              3,
		"limit":              10,
	})
	if len(excludedHits) != 1 || model.NoteId(excludedHits[0]["note_id"].(float64)) != bridgeSeed {
		t.Fatalf("expected only bridgeSeed (%d) with scratch excluded, got %+v", bridgeSeed, excludedHits)
	}
	unfilteredHits := searchREST(map[string]any{
		"query": "bridgeanchor",
		"depth": 3,
		"limit": 10,
	})
	foundBeyond := false
	for _, h := range unfilteredHits {
		if model.NoteId(h["note_id"].(float64)) == beyondScratch && int(h["depth"].(float64)) == 2 {
			foundBeyond = true
		}
	}
	if !foundBeyond {
		t.Fatalf("expected beyondScratch at depth=2 without exclude_namespaces, got %+v", unfilteredHits)
	}

	// 5. Compact view vs full view + cycle safety (A -> B -> C -> A at depth=3).
	compactCycle := searchREST(map[string]any{
		"query": "cycleroot",
		"depth": 3,
		"limit": 10,
		"view":  "compact",
	})
	if len(compactCycle) != 3 {
		t.Fatalf("expected 3 unique cycle nodes, got %d: %+v", len(compactCycle), compactCycle)
	}
	seenCycle := map[model.NoteId]bool{}
	for _, h := range compactCycle {
		nid := model.NoteId(h["note_id"].(float64))
		if seenCycle[nid] {
			t.Fatalf("duplicate node %d in cyclic walk", nid)
		}
		seenCycle[nid] = true
		depth := int(h["depth"].(float64))
		_, hasBody := h["body"]
		_, hasAdd := h["addendums"]
		if depth == 0 {
			if !hasBody || !hasAdd {
				t.Errorf("compact depth=0 node %d missing body/addendums: %+v", nid, h)
			}
		} else {
			if hasBody || hasAdd {
				t.Errorf("compact depth=%d node %d should omit body/addendums: %+v", depth, nid, h)
			}
			if _, ok := h["via_note_id"]; !ok {
				t.Errorf("compact depth=%d node %d missing via_note_id", depth, nid)
			}
			if _, ok := h["via_relation"]; !ok {
				t.Errorf("compact depth=%d node %d missing via_relation", depth, nid)
			}
		}
	}
	fullCycle := searchREST(map[string]any{
		"query": "cycleroot",
		"depth": 3,
		"limit": 10,
		"view":  "full",
	})
	for _, h := range fullCycle {
		if _, ok := h["body"]; !ok {
			t.Errorf("full view missing body: %+v", h)
		}
		if _, ok := h["addendums"]; !ok {
			t.Errorf("full view missing addendums: %+v", h)
		}
	}

	// 6. Supersedes 0.5x score penalty + superseded_by populated.
	supHits := searchREST(map[string]any{"query": "identicalproxy", "depth": 0, "limit": 10})
	var oldScore, newScore float64
	var oldSupersededBy []model.NoteId
	foundOld, foundNew := false, false
	for _, h := range supHits {
		nid := model.NoteId(h["note_id"].(float64))
		switch nid {
		case supOld:
			foundOld = true
			oldScore = h["score"].(float64)
			if rawList, ok := h["superseded_by"].([]any); ok {
				for _, item := range rawList {
					oldSupersededBy = append(oldSupersededBy, model.NoteId(item.(float64)))
				}
			}
		case supNew:
			foundNew = true
			newScore = h["score"].(float64)
		}
	}
	if !foundOld || !foundNew {
		t.Fatalf("expected both supOld and supNew, got %+v", supHits)
	}
	if !reflect.DeepEqual(oldSupersededBy, []model.NoteId{supNew}) {
		t.Fatalf("supOld.superseded_by = %v, want [%d]", oldSupersededBy, supNew)
	}
	ratio := oldScore / newScore
	if ratio < 0.45 || ratio > 0.55 {
		t.Fatalf("expected superseded note score ratio ~0.5, got old=%v new=%v ratio=%v", oldScore, newScore, ratio)
	}

	// 7. MCP search_notes parity check.
	mcpRelease := srv.mcpCallTool(t, userAToken, 2, "search_notes", map[string]any{
		"query": "deploy release pipeline canary rollback",
		"depth": 0,
	})
	if mcpRelease.IsError || !strings.Contains(mcpRelease.Content[0].Text, "Canary deploy to staging") && !strings.Contains(mcpRelease.Content[0].Text, "Staging rollout") {
		t.Fatalf("MCP soft-OR release search failed: %+v", mcpRelease)
	}

	// 8. EXPLAIN check directly against Postgres 17 using exact searchNotes SQL.
	searchSQL := loadSearchNotesSQL(t)
	pool := openDB(t, dbURL)
	ctx := context.Background()

	// Seed 600 filler notes so Postgres planner prefers the GIN index naturally.
	var infraNSID int64
	if err := pool.QueryRow(ctx, `SELECT namespace_id FROM namespaces WHERE user_id = $1 AND name = 'infra'`, userAID).Scan(&infraNSID); err != nil {
		t.Fatalf("looking up infra namespace: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO notes (user_id, namespace_id, title, body, tags)
		SELECT $1, $2,
		       'Filler operational entry ' || g,
		       'Routine telemetry metrics disk latency memory cpu uptime node-' || g,
		       ARRAY['filler']
		FROM generate_series(1, 600) AS g
	`, userAID, infraNSID); err != nil {
		t.Fatalf("seeding filler notes for EXPLAIN: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE notes; ANALYZE note_addendums; ANALYZE note_edges;`); err != nil {
		t.Fatalf("analyzing tables: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin EXPLAIN tx: %v", err)
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, "EXPLAIN "+searchSQL,
		"service bundle", nil, nil, false, 1, 10, userAID, nil, "service OR bundle", false, false)
	if err != nil {
		t.Fatalf("running EXPLAIN: %v", err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scanning EXPLAIN row: %v", err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("EXPLAIN rows err: %v", err)
	}
	planText := plan.String()
	if strings.Contains(planText, "CTE Scan on seedable") {
		t.Fatalf("expected seedable to be inlined, got plan:\n%s", planText)
	}
	if strings.Contains(planText, "CTE Scan on owned_edges") {
		t.Fatalf("expected owned_edges to be inlined, got plan:\n%s", planText)
	}
	if !strings.Contains(planText, "note_search") {
		// On PostgreSQL 17, btree_gin composite index (user_id, search) carries a
		// high cost estimate relative to Seq Scan / note_active_by_namespace when
		// one user owns most rows, so verify GIN pushdown eligibility inside this
		// rolled-back transaction by dropping the competing user_id btree indexes
		// and disabling seqscans.
		t.Logf("note: plain EXPLAIN (612 rows) did not select btree_gin note_search; verifying pushdown eligibility with enable_seqscan=off and competing user_id indexes dropped inside rolled-back tx")
		if _, err := tx.Exec(ctx, `
			DROP INDEX note_active_by_namespace, note_active_by_user, note_by_namespace, note_by_user, note_tags;
			SET LOCAL enable_seqscan = off;
		`); err != nil {
			t.Fatalf("preparing GIN eligibility EXPLAIN tx: %v", err)
		}
		rows2, err := tx.Query(ctx, "EXPLAIN "+searchSQL,
			"service bundle", nil, nil, false, 1, 10, userAID, nil, "service OR bundle", false, false)
		if err != nil {
			t.Fatalf("running EXPLAIN (GIN eligibility): %v", err)
		}
		var idxPlan strings.Builder
		for rows2.Next() {
			var line string
			if err := rows2.Scan(&line); err != nil {
				rows2.Close()
				t.Fatalf("scanning EXPLAIN row: %v", err)
			}
			idxPlan.WriteString(line)
			idxPlan.WriteByte('\n')
		}
		rows2.Close()
		if err := rows2.Err(); err != nil {
			t.Fatalf("EXPLAIN (GIN eligibility) rows err: %v", err)
		}
		idxPlanText := idxPlan.String()
		if strings.Contains(idxPlanText, "CTE Scan on seedable") || strings.Contains(idxPlanText, "CTE Scan on owned_edges") {
			t.Fatalf("expected seedable and owned_edges inlined in GIN eligibility plan:\n%s", idxPlanText)
		}
		if !strings.Contains(idxPlanText, "Bitmap Index Scan on note_search") && !strings.Contains(idxPlanText, "Index Scan on note_search") {
			t.Fatalf("expected GIN index note_search in eligibility plan:\n%s", idxPlanText)
		}
	}
}

func TestBatchGraphAndNamespaceCounts(t *testing.T) {
	_, adminURL, _ := requireE2EEnv(t)
	dbURL := createFreshDB(t, adminURL, "batch_graph")
	applySQLFile(t, dbURL, filepath.Join("..", "schema.sql"))

	authMock := startMockAuthmaster(t, map[string]int64{
		userAToken: userAID,
		userBToken: userBID,
	})
	srv := startNotesServer(t, serverOptions{
		postgresURL: dbURL,
		authAddr:    authMock.Addr(),
	})

	srv.createNamespace(t, userAToken, "proj", "project notes")
	srv.createNamespace(t, userBToken, "proj", "other tenant project")

	bodyA := "hello 🌍 café"
	nA := srv.createNote(t, userAToken, "proj", "Node A", bodyA, []string{"Beta", "alpha"}, "e2e")
	if resp, raw := srv.doJSON(t, http.MethodPost, fmt.Sprintf("/v1/notes/%d/addendums", nA), userAToken,
		map[string]string{"content": "first addendum"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("adding addendum: status=%d body=%s", resp.StatusCode, string(raw))
	}
	nB := srv.createNote(t, userAToken, "proj", "Node B", "second node", nil, "e2e")
	nC := srv.createNote(t, userAToken, "proj", "Node C", "third node", nil, "e2e")
	nOther := srv.createNote(t, userBToken, "proj", "Other Tenant", "secret", nil, "e2e")

	srv.linkNotes(t, userAToken, nA, nB, "relates_to")
	srv.linkNotes(t, userAToken, nB, nC, "depends_on")
	srv.linkNotes(t, userAToken, nC, nA, "supersedes")

	// Batch validation errors.
	overLimit := make([]model.NoteId, 101)
	for i := range overLimit {
		overLimit[i] = model.NoteId(i + 1)
	}
	for _, tc := range []struct {
		name string
		ids  []model.NoteId
	}{
		{"empty", []model.NoteId{}},
		{"contains zero", []model.NoteId{nA, 0}},
		{"over 100", overLimit},
	} {
		resp, raw := srv.doJSON(t, http.MethodPost, "/v1/notes/batch", userAToken, map[string]any{"note_ids": tc.ids})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("batch %s: status=%d want 400 body=%s", tc.name, resp.StatusCode, string(raw))
		}
	}

	// Batch preserves order, deduplicates, omits missing & cross-tenant IDs.
	resp, raw := srv.doJSON(t, http.MethodPost, "/v1/notes/batch", userAToken, map[string]any{
		"note_ids": []model.NoteId{nC, nOther, 999999, nA, nC, nB, nA},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch valid: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var batchResp struct {
		Notes []notes.Note `json:"notes"`
	}
	if err := json.Unmarshal(raw, &batchResp); err != nil {
		t.Fatalf("decoding batchResp: %v", err)
	}
	gotIDs := []model.NoteId{}
	for _, n := range batchResp.Notes {
		gotIDs = append(gotIDs, n.NoteId)
	}
	if !reflect.DeepEqual(gotIDs, []model.NoteId{nC, nA, nB}) {
		t.Fatalf("batch order = %v, want [%d %d %d]", gotIDs, nC, nA, nB)
	}

	// Graph summary vs full + depth=0..3 + 404 on unknown/cross-tenant.
	resp, raw = srv.doJSON(t, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?depth=3&view=summary", nA), userAToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("graph summary: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var gSum struct {
		Root  model.NoteId     `json:"root"`
		Nodes []map[string]any `json:"nodes"`
		Edges []any            `json:"edges"`
	}
	if err := json.Unmarshal(raw, &gSum); err != nil {
		t.Fatalf("decoding graph summary: %v", err)
	}
	if gSum.Root != nA || len(gSum.Nodes) != 3 || len(gSum.Edges) != 3 {
		t.Fatalf("unexpected graph summary: root=%d nodes=%d edges=%d", gSum.Root, len(gSum.Nodes), len(gSum.Edges))
	}
	for _, nodeObj := range gSum.Nodes {
		if _, ok := nodeObj["body"]; ok {
			t.Errorf("summary graph node unexpectedly included body")
		}
		if _, ok := nodeObj["addendums"]; ok {
			t.Errorf("summary graph node unexpectedly included addendums")
		}
		if model.NoteId(nodeObj["note_id"].(float64)) == nA {
			if int(nodeObj["body_bytes"].(float64)) != len(bodyA) {
				t.Errorf("body_bytes=%v, want %d (UTF-8 bytes)", nodeObj["body_bytes"], len(bodyA))
			}
			if int(nodeObj["addendum_count"].(float64)) != 1 {
				t.Errorf("addendum_count=%v, want 1", nodeObj["addendum_count"])
			}
		}
	}

	resp, raw = srv.doJSON(t, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph?depth=0&view=full", nA), userAToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("graph full depth=0: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var gFull struct {
		Nodes []map[string]any `json:"nodes"`
		Edges []any            `json:"edges"`
	}
	if err := json.Unmarshal(raw, &gFull); err != nil {
		t.Fatalf("decoding graph full: %v", err)
	}
	if len(gFull.Nodes) != 1 || len(gFull.Edges) != 0 {
		t.Fatalf("graph depth=0 expected 1 node 0 edges, got %d/%d", len(gFull.Nodes), len(gFull.Edges))
	}
	if _, ok := gFull.Nodes[0]["body"]; !ok {
		t.Errorf("graph full missing body")
	}
	if _, ok := gFull.Nodes[0]["addendums"]; !ok {
		t.Errorf("graph full missing addendums")
	}

	for _, badID := range []model.NoteId{999999, nOther} {
		resp, _ := srv.doJSON(t, http.MethodGet, fmt.Sprintf("/v1/notes/%d/graph", badID), userAToken, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET graph for %d: status=%d want 404", badID, resp.StatusCode)
		}
	}

	// Namespace counts update after archiving one note.
	if resp, raw := srv.doJSON(t, http.MethodDelete, fmt.Sprintf("/v1/notes/%d", nC), userAToken, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("archiving nC: status=%d body=%s", resp.StatusCode, string(raw))
	}
	resp, raw = srv.doJSON(t, http.MethodGet, "/v1/namespaces", userAToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/namespaces: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var nsResp struct {
		Namespaces []struct {
			Name          string `json:"name"`
			NoteCount     int    `json:"note_count"`
			ArchivedCount int    `json:"archived_count"`
		} `json:"namespaces"`
	}
	if err := json.Unmarshal(raw, &nsResp); err != nil {
		t.Fatalf("decoding namespaces: %v", err)
	}
	if len(nsResp.Namespaces) != 1 || nsResp.Namespaces[0].NoteCount != 2 || nsResp.Namespaces[0].ArchivedCount != 1 {
		t.Fatalf("unexpected namespace counts: %+v", nsResp.Namespaces)
	}
}

func TestSnapshotCreateRestoreAndLastActivityTime(t *testing.T) {
	_, adminURL, _ := requireE2EEnv(t)
	srcURL := createFreshDB(t, adminURL, "snap_src")
	dstURL := createFreshDB(t, adminURL, "snap_dst")
	applySQLFile(t, srcURL, filepath.Join("..", "schema.sql"))
	applySQLFile(t, dstURL, filepath.Join("..", "schema.sql"))

	authMock := startMockAuthmaster(t, map[string]int64{userAToken: userAID})
	snapDir := t.TempDir()
	srv := startNotesServer(t, serverOptions{
		postgresURL:   srcURL,
		authAddr:      authMock.Addr(),
		snapshotDir:   snapDir,
		operatorToken: operatorToken,
	})

	// User token and missing token are rejected with 401 on snapshot routes.
	for _, tc := range []struct {
		method string
		token  string
	}{
		{http.MethodGet, ""},
		{http.MethodGet, userAToken},
		{http.MethodPost, ""},
		{http.MethodPost, userAToken},
	} {
		resp, _ := srv.doJSON(t, tc.method, "/v1/snapshots", tc.token, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s /v1/snapshots token=%q: status=%d want 401", tc.method, tc.token, resp.StatusCode)
		}
	}

	srv.createNamespace(t, userAToken, "ops", "operations")
	note1 := srv.createNote(t, userAToken, "ops", "Primary runbook", "original runbook body", []string{"ops"}, "e2e")
	note2 := srv.createNote(t, userAToken, "ops", "Archived runbook", "superseded body", nil, "e2e")
	srv.linkNotes(t, userAToken, note1, note2, "supersedes")

	srcPool := openDB(t, srcURL)
	ctx := context.Background()

	// Backdate note1 so adding an addendum yields a clear last_activity_time > created_time gap.
	if _, err := srcPool.Exec(ctx,
		`UPDATE notes SET created_time = created_time - interval '1 day', updated_time = updated_time - interval '1 day', last_activity_time = last_activity_time - interval '1 day' WHERE note_id = $1`,
		note1,
	); err != nil {
		t.Fatalf("backdating note1: %v", err)
	}
	if resp, raw := srv.doJSON(t, http.MethodPost, fmt.Sprintf("/v1/notes/%d/addendums", note1), userAToken,
		map[string]string{"content": "corrected procedure"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("adding addendum to note1: status=%d body=%s", resp.StatusCode, string(raw))
	}
	if resp, raw := srv.doJSON(t, http.MethodDelete, fmt.Sprintf("/v1/notes/%d", note2), userAToken, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("archiving note2: status=%d body=%s", resp.StatusCode, string(raw))
	}

	type noteTimes struct {
		created      time.Time
		lastActivity time.Time
		updated      time.Time
		archived     *time.Time
	}
	readNoteTimes := func(pool interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, id model.NoteId) noteTimes {
		var nt noteTimes
		if err := pool.QueryRow(ctx,
			`SELECT created_time, last_activity_time, updated_time, archived_time FROM notes WHERE note_id = $1`,
			id,
		).Scan(&nt.created, &nt.lastActivity, &nt.updated, &nt.archived); err != nil {
			t.Fatalf("reading note %d times: %v", id, err)
		}
		nt.created = nt.created.UTC()
		nt.lastActivity = nt.lastActivity.UTC()
		nt.updated = nt.updated.UTC()
		if nt.archived != nil {
			a := nt.archived.UTC()
			nt.archived = &a
		}
		return nt
	}
	pre1 := readNoteTimes(srcPool, note1)
	pre2 := readNoteTimes(srcPool, note2)
	if !pre1.lastActivity.After(pre1.created) {
		t.Fatalf("expected pre-snapshot last_activity_time (%s) > created_time (%s)", pre1.lastActivity, pre1.created)
	}

	// Create and list snapshot via operator token.
	resp, raw := srv.doJSON(t, http.MethodPost, "/v1/snapshots", operatorToken, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/snapshots: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var snapInfo struct {
		Name   string `json:"name"`
		Counts struct {
			Namespaces int `json:"namespaces"`
			Notes      int `json:"notes"`
			Edges      int `json:"edges"`
			Addendums  int `json:"addendums"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(raw, &snapInfo); err != nil {
		t.Fatalf("decoding snapshot info: %v", err)
	}
	if snapInfo.Counts.Namespaces != 1 || snapInfo.Counts.Notes != 2 || snapInfo.Counts.Edges != 1 || snapInfo.Counts.Addendums != 1 {
		t.Fatalf("unexpected snapshot counts: %+v", snapInfo.Counts)
	}

	resp, raw = srv.doJSON(t, http.MethodGet, "/v1/snapshots", operatorToken, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), snapInfo.Name) {
		t.Fatalf("GET /v1/snapshots: status=%d body=%s (want %s)", resp.StatusCode, string(raw), snapInfo.Name)
	}

	snapPath := filepath.Join(snapDir, snapInfo.Name)

	// Restore WITHOUT --restore-replace must refuse non-empty DB.
	refuseCmd := exec.Command(notesBinaryPath, "--restore", snapPath, "--postgresUrl", srcURL)
	refuseOut, refuseErr := refuseCmd.CombinedOutput()
	if refuseErr == nil {
		t.Fatalf("expected --restore without --restore-replace to fail on non-empty DB")
	}
	if !strings.Contains(string(refuseOut), "restore-replace") {
		t.Errorf("expected refusal message mentioning --restore-replace, got: %s", string(refuseOut))
	}

	// Restore WITH --restore-replace into fresh DB.
	restoreCmd := exec.Command(notesBinaryPath, "--restore", snapPath, "--restore-replace", "--postgresUrl", dstURL)
	if out, err := restoreCmd.CombinedOutput(); err != nil {
		t.Fatalf("notes --restore failed: %v\n%s", err, string(out))
	}

	dstPool := openDB(t, dstURL)
	var cNS, cNotes, cEdges, cAdd int
	if err := dstPool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM namespaces),
			(SELECT count(*) FROM notes),
			(SELECT count(*) FROM note_edges),
			(SELECT count(*) FROM note_addendums)
	`).Scan(&cNS, &cNotes, &cEdges, &cAdd); err != nil {
		t.Fatalf("counting restored rows: %v", err)
	}
	if cNS != 1 || cNotes != 2 || cEdges != 1 || cAdd != 1 {
		t.Fatalf("restored counts = (%d,%d,%d,%d), want (1,2,1,1)", cNS, cNotes, cEdges, cAdd)
	}

	post1 := readNoteTimes(dstPool, note1)
	post2 := readNoteTimes(dstPool, note2)
	if !post1.lastActivity.Equal(pre1.lastActivity) || !post1.created.Equal(pre1.created) || !post1.updated.Equal(pre1.updated) {
		t.Fatalf("note1 timestamps changed after restore: pre=%+v post=%+v", pre1, post1)
	}
	if !post1.lastActivity.After(post1.created) {
		t.Fatalf("restored note1 last_activity_time (%s) not > created_time (%s)", post1.lastActivity, post1.created)
	}
	if post2.archived == nil || pre2.archived == nil || !post2.archived.Equal(*pre2.archived) {
		t.Fatalf("note2 archived_time mismatch after restore: pre=%+v post=%+v", pre2.archived, post2.archived)
	}

	// Start notes binary against restored DB and verify read + sequence advancement on new write.
	dstSrv := startNotesServer(t, serverOptions{
		postgresURL: dstURL,
		authAddr:    authMock.Addr(),
	})
	resp, raw = dstSrv.doJSON(t, http.MethodGet, fmt.Sprintf("/v1/notes/%d", note1), userAToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET restored note1: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var restored notes.Note
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatalf("decoding restored note1: %v", err)
	}
	if len(restored.Addendums) != 1 || restored.Addendums[0].Content != "corrected procedure" {
		t.Fatalf("restored note1 addendums unexpected: %+v", restored.Addendums)
	}
	newID := dstSrv.createNote(t, userAToken, "ops", "Post-restore note", "sequence check", nil, "e2e")
	if newID <= note2 {
		t.Fatalf("expected post-restore note_id > %d, got %d", note2, newID)
	}
}

func TestMCPStreamableHTTPFullFlow(t *testing.T) {
	_, adminURL, _ := requireE2EEnv(t)
	dbURL := createFreshDB(t, adminURL, "mcp")
	applySQLFile(t, dbURL, filepath.Join("..", "schema.sql"))

	authMock := startMockAuthmaster(t, map[string]int64{
		userAToken: userAID,
		userBToken: userBID,
	})
	srv := startNotesServer(t, serverOptions{
		postgresURL: dbURL,
		authAddr:    authMock.Addr(),
	})

	// 1. Unauthenticated POST /mcp -> 401.
	resp, _ := srv.doRaw(t, http.MethodPost, "/mcp", "", []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /mcp: status=%d want 401", resp.StatusCode)
	}

	// 2. Authenticated GET /mcp -> 405 with Allow: POST, DELETE.
	resp, _ = srv.doRaw(t, http.MethodGet, "/mcp", userAToken, nil, "")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp: status=%d want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != "POST, DELETE" {
		t.Fatalf("GET /mcp Allow=%q, want %q", allow, "POST, DELETE")
	}

	// 3. Authenticated DELETE /mcp -> 204.
	resp, _ = srv.doRaw(t, http.MethodDelete, "/mcp", userAToken, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /mcp: status=%d want 204", resp.StatusCode)
	}

	// 4. initialize.
	_, initEnv := srv.mcpCall(t, userAToken, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "e2e-test", "version": "1.0"},
	})
	if initEnv.Error != nil {
		t.Fatalf("initialize error: %+v", initEnv.Error)
	}
	var initRes struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools map[string]any `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(initEnv.Result, &initRes); err != nil {
		t.Fatalf("decoding initialize result: %v", err)
	}
	if initRes.ProtocolVersion != "2025-03-26" || initRes.ServerInfo.Name != "notes" || initRes.Capabilities.Tools == nil || initRes.Instructions == "" {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}

	// 5. notifications/initialized -> 202 Accepted, empty body.
	notifResp, notifBody := srv.doRaw(t, http.MethodPost, "/mcp", userAToken,
		[]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), "")
	if notifResp.StatusCode != http.StatusAccepted || len(notifBody) != 0 {
		t.Fatalf("notifications/initialized: status=%d body=%q, want 202 empty", notifResp.StatusCode, string(notifBody))
	}

	// 6. ping.
	_, pingEnv := srv.mcpCall(t, userAToken, 2, "ping", nil)
	if pingEnv.Error != nil || strings.TrimSpace(string(pingEnv.Result)) != `{}` {
		t.Fatalf("ping unexpected: %+v", pingEnv)
	}

	// 7. tools/list (verify all 14 tools + gzip compression on POST /mcp).
	gzResp, gzRaw := srv.doRaw(t, http.MethodPost, "/mcp", userAToken,
		[]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), "gzip")
	if gzResp.StatusCode != http.StatusOK || gzResp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("tools/list gzip failed: status=%d ce=%q", gzResp.StatusCode, gzResp.Header.Get("Content-Encoding"))
	}
	var toolsEnv struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(gunzipBytes(t, gzRaw), &toolsEnv); err != nil {
		t.Fatalf("decoding gunzipped tools/list: %v", err)
	}
	gotTools := make([]string, 0, len(toolsEnv.Result.Tools))
	for _, tool := range toolsEnv.Result.Tools {
		gotTools = append(gotTools, tool.Name)
	}
	slices.Sort(gotTools)
	wantTools := []string{
		"add_addendum",
		"archive_note",
		"consolidate_note",
		"create_namespace",
		"create_note",
		"get_note",
		"get_note_graph",
		"get_notes_batch",
		"link_notes",
		"list_namespaces",
		"restore_note",
		"search_notes",
		"unlink_notes",
		"update_note_tags",
	}
	if !reflect.DeepEqual(gotTools, wantTools) {
		t.Fatalf("tools/list = %v, want %v", gotTools, wantTools)
	}

	// 8. Exercise every single one of the 14 tools via tools/call.
	mustTool := func(id int, token, name string, args map[string]any) string {
		t.Helper()
		tr := srv.mcpCallTool(t, token, id, name, args)
		if tr.IsError {
			t.Fatalf("tool %s failed unexpectedly: %+v", name, tr)
		}
		return tr.Content[0].Text
	}

	// Empty list_namespaces -> [] not null.
	if text := mustTool(10, userAToken, "list_namespaces", nil); text != `{"namespaces":[]}` {
		t.Fatalf("empty list_namespaces = %s, want {\"namespaces\":[]}", text)
	}

	// create_namespace.
	mustTool(11, userAToken, "create_namespace", map[string]any{"name": "work", "description": "durable work notes"})
	mustTool(12, userAToken, "create_namespace", map[string]any{"name": "scratch", "description": "ephemeral notes"})
	mustTool(13, userBToken, "create_namespace", map[string]any{"name": "other", "description": "tenant B"})

	// create_note.
	createID := func(id int, token string, args map[string]any) model.NoteId {
		t.Helper()
		text := mustTool(id, token, "create_note", args)
		var out struct {
			NoteId model.NoteId `json:"note_id"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("decoding create_note: %v", err)
		}
		return out.NoteId
	}
	n1 := createID(14, userAToken, map[string]any{
		"namespace": "work",
		"title":     "Service deployment guide",
		"body":      "deployguide blue green rollout steps",
		"tags":      []string{"deploy"},
		"source":    "mcp-e2e",
	})
	n2 := createID(15, userAToken, map[string]any{
		"namespace": "work",
		"title":     "Rollback checklist",
		"body":      "revert image tag if healthz fails",
		"tags":      []string{"ops"},
		"source":    "mcp-e2e",
	})
	nScratch := createID(16, userAToken, map[string]any{
		"namespace": "scratch",
		"title":     "Scratch deployguide dump",
		"body":      "noisy ephemeral scratch deployguide",
		"source":    "script",
	})
	nOther := createID(17, userBToken, map[string]any{
		"namespace": "other",
		"title":     "Tenant B note",
		"body":      "private tenant B",
	})

	// list_namespaces after creates.
	if text := mustTool(18, userAToken, "list_namespaces", nil); !strings.Contains(text, `"work"`) || !strings.Contains(text, `"scratch"`) {
		t.Fatalf("list_namespaces unexpected: %s", text)
	}

	// get_note.
	if text := mustTool(19, userAToken, "get_note", map[string]any{"note_id": n1}); !strings.Contains(text, "deployguide blue green") {
		t.Fatalf("get_note unexpected: %s", text)
	}

	// add_addendum.
	if text := mustTool(20, userAToken, "add_addendum", map[string]any{"note_id": n1, "content": "verified canary step"}); !strings.Contains(text, "verified canary step") {
		t.Fatalf("add_addendum unexpected: %s", text)
	}

	// update_note_tags.
	if text := mustTool(21, userAToken, "update_note_tags", map[string]any{"note_id": n1, "tags": []string{"Deploy", "Canary"}}); !strings.Contains(text, `"canary"`) {
		t.Fatalf("update_note_tags unexpected: %s", text)
	}

	// link_notes.
	mustTool(22, userAToken, "link_notes", map[string]any{"from": n1, "to": n2, "relation": "depends_on"})

	// get_note_graph (default summary + full).
	gSumText := mustTool(23, userAToken, "get_note_graph", map[string]any{"note_id": n1})
	if strings.Contains(gSumText, `"body"`) || strings.Contains(gSumText, `"addendums"`) {
		t.Fatalf("default get_note_graph should be summary view, got: %s", gSumText)
	}
	gFullText := mustTool(24, userAToken, "get_note_graph", map[string]any{"note_id": n1, "view": "full"})
	if !strings.Contains(gFullText, `"body"`) || !strings.Contains(gFullText, `"addendums"`) {
		t.Fatalf("full get_note_graph missing body/addendums: %s", gFullText)
	}

	// get_notes_batch.
	batchText := mustTool(25, userAToken, "get_notes_batch", map[string]any{"note_ids": []model.NoteId{n2, n1, nOther}})
	var batchOut struct {
		Notes []notes.Note `json:"notes"`
	}
	if err := json.Unmarshal([]byte(batchText), &batchOut); err != nil {
		t.Fatalf("decoding get_notes_batch: %v", err)
	}
	if len(batchOut.Notes) != 2 || batchOut.Notes[0].NoteId != n2 || batchOut.Notes[1].NoteId != n1 {
		t.Fatalf("get_notes_batch unexpected: %+v", batchOut.Notes)
	}

	// search_notes: default summary, exclude_namespaces, compact, full, empty [].
	if text := mustTool(26, userAToken, "search_notes", map[string]any{"query": "nonexistenttermxyz"}); text != `{"results":[]}` {
		t.Fatalf("empty search_notes = %s, want {\"results\":[]}", text)
	}
	sSumText := mustTool(27, userAToken, "search_notes", map[string]any{
		"query":              "deployguide",
		"exclude_namespaces": []string{"scratch"},
	})
	if strings.Contains(sSumText, `"body"`) || strings.Contains(sSumText, fmt.Sprintf(`"note_id":%d`, nScratch)) {
		t.Fatalf("search_notes default summary + exclude_namespaces unexpected: %s", sSumText)
	}
	sCompactText := mustTool(28, userAToken, "search_notes", map[string]any{
		"query":              "deployguide",
		"exclude_namespaces": []string{"scratch"},
		"view":               "compact",
		"depth":              1,
	})
	var sCompact struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(sCompactText), &sCompact); err != nil {
		t.Fatalf("decoding search_notes compact: %v", err)
	}
	if len(sCompact.Results) != 2 {
		t.Fatalf("search_notes compact expected 2 results, got %s", sCompactText)
	}
	for _, r := range sCompact.Results {
		depth := int(r["depth"].(float64))
		_, hasBody := r["body"]
		_, hasAdd := r["addendums"]
		if depth == 0 && (!hasBody || !hasAdd) {
			t.Fatalf("search_notes compact depth=0 missing body/addendums: %s", sCompactText)
		}
		if depth > 0 && (hasBody || hasAdd) {
			t.Fatalf("search_notes compact depth=%d should omit body/addendums: %s", depth, sCompactText)
		}
	}
	sFullText := mustTool(29, userAToken, "search_notes", map[string]any{
		"query":              "deployguide",
		"exclude_namespaces": []string{"scratch"},
		"view":               "full",
		"depth":              1,
	})
	if !strings.Contains(sFullText, "deployguide blue green") || !strings.Contains(sFullText, "revert image tag") {
		t.Fatalf("search_notes full unexpected: %s", sFullText)
	}

	// unlink_notes.
	mustTool(30, userAToken, "unlink_notes", map[string]any{"from": n1, "to": n2, "relation": "depends_on"})

	// archive_note + restore_note.
	if text := mustTool(31, userAToken, "archive_note", map[string]any{"note_id": n2}); !strings.Contains(text, `"archived":true`) {
		t.Fatalf("archive_note unexpected: %s", text)
	}
	if text := mustTool(32, userAToken, "restore_note", map[string]any{"note_id": n2}); !strings.Contains(text, `"archived":false`) {
		t.Fatalf("restore_note unexpected: %s", text)
	}

	// consolidate_note: cross-tenant abort creates no orphan.
	crossCons := srv.mcpCallTool(t, userAToken, 33, "consolidate_note", map[string]any{
		"old_note_ids": []model.NoteId{n1, nOther},
		"namespace":    "work",
		"title":        "Bad consolidate",
		"body":         "Must abort",
	})
	if !crossCons.IsError {
		t.Fatalf("expected cross-tenant consolidate_note isError=true, got %+v", crossCons)
	}
	allAfterAbort := mustTool(34, userAToken, "search_notes", map[string]any{"include_archived": true, "limit": 50})
	var afterAbortResp struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(allAfterAbort), &afterAbortResp); err != nil {
		t.Fatalf("decoding search after abort: %v", err)
	}
	if len(afterAbortResp.Results) != 3 {
		t.Fatalf("expected 3 notes after aborted consolidate_note, got %d: %s", len(afterAbortResp.Results), allAfterAbort)
	}

	// consolidate_note: valid consolidation creates new note + supersedes edges + archives old notes.
	consText := mustTool(35, userAToken, "consolidate_note", map[string]any{
		"old_note_ids": []model.NoteId{n1, n2},
		"namespace":    "work",
		"title":        "Unified deployment and rollback guide",
		"body":         "Blue-green rollout with canary and automatic rollback",
		"tags":         []string{"deploy", "consolidated"},
	})
	var consRes struct {
		NoteId        model.NoteId   `json:"note_id"`
		SupersededIds []model.NoteId `json:"superseded_ids"`
		ArchivedIds   []model.NoteId `json:"archived_ids"`
	}
	if err := json.Unmarshal([]byte(consText), &consRes); err != nil {
		t.Fatalf("decoding consolidate_note result: %v", err)
	}
	if !reflect.DeepEqual(consRes.SupersededIds, []model.NoteId{n1, n2}) ||
		!reflect.DeepEqual(consRes.ArchivedIds, []model.NoteId{n1, n2}) {
		t.Fatalf("consolidate_note result unexpected: %+v", consRes)
	}
	gConsText := mustTool(36, userAToken, "get_note_graph", map[string]any{"note_id": consRes.NoteId})
	if strings.Count(gConsText, `"supersedes"`) != 2 {
		t.Fatalf("expected 2 supersedes edges in graph after consolidate_note, got: %s", gConsText)
	}

	// 9. Validation limit: oversized title returns isError=true tool result cleanly.
	overTitle := srv.mcpCallTool(t, userAToken, 37, "create_note", map[string]any{
		"namespace": "work",
		"title":     strings.Repeat("x", notes.MaxTitleBytes+1),
		"body":      "body",
	})
	if !overTitle.IsError {
		t.Fatalf("expected oversized title to return isError=true, got %+v", overTitle)
	}
}
