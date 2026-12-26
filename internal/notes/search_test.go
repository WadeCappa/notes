package notes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/namespaces"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBuildSoftORQuery(t *testing.T) {
	manyWords := make([]string, 30)
	for i := range manyWords {
		manyWords[i] = fmt.Sprintf("word%d", i+1)
	}
	wantManyWords := strings.Join(manyWords[:maxSoftORTokens], " OR ")

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "whitespace only", input: "   \t\n ", want: ""},
		{name: "punctuation only", input: "... --- /// ::: ___", want: ""},
		{name: "single word", input: "proxy", want: ""},
		{name: "duplicate single word", input: "Proxy proxy PROXY", want: ""},
		{name: "multi word plain", input: "deploy release pipeline canary rollback", want: "deploy OR release OR pipeline OR canary OR rollback"},
		{name: "explicit uppercase OR", input: "foo OR bar", want: ""},
		{name: "leading uppercase OR", input: "OR foo bar", want: ""},
		{name: "trailing uppercase OR", input: "foo bar OR", want: ""},
		{name: "lowercase or skipped cleanly", input: "foo or bar", want: "foo OR bar"},
		{name: "word containing OR", input: "ORDER BY", want: "ORDER OR BY"},
		{name: "single word containing OR", input: "orange", want: ""},
		{name: "quoted phrase", input: `"exact phrase"`, want: ""},
		{name: "mixed quoted phrase", input: `proxy "root cert"`, want: ""},
		{name: "leading negation", input: "-deprecated", want: ""},
		{name: "trailing negation", input: "proxy -deprecated", want: ""},
		{name: "numeric negation", input: "port -8080", want: ""},
		{name: "double dash negation", input: "proxy --deprecated", want: ""},
		{name: "standalone dash separator", input: "foo - bar", want: "foo OR bar"},
		{name: "standalone double dash separator", input: "foo -- bar", want: "foo OR bar"},
		{name: "arrow separator", input: "foo -> bar", want: "foo OR bar"},
		{name: "dotted identifier", input: "app.tls.ca_bundle", want: "app OR tls OR ca OR bundle"},
		{name: "hyphenated identifier", input: "worker-pool", want: "worker OR pool"},
		{name: "hyphen and dot filename", input: "service-root.pem", want: "service OR root OR pem"},
		{name: "file path", input: "internal/notes/search.go", want: "internal OR notes OR search OR go"},
		{name: "colon and underscore", input: "host:port_123", want: "host OR port OR 123"},
		{name: "case insensitive dedupe", input: "Foo foo bar BAR baz", want: "Foo OR bar OR baz"},
		{name: "unicode letters", input: "café résumé", want: "café OR résumé"},
		{name: "capped at 24 unique tokens", input: strings.Join(manyWords, " "), want: wantManyWords},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildSoftORQuery(tc.input); got != tc.want {
				t.Errorf("buildSoftORQuery(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseSearchView(t *testing.T) {
	tests := []struct {
		raw  string
		want SearchView
	}{
		{raw: "", want: ViewFull},
		{raw: "   ", want: ViewFull},
		{raw: "full", want: ViewFull},
		{raw: " full ", want: ViewFull},
		{raw: "summary", want: ViewSummary},
		{raw: "compact", want: ViewCompact},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("valid_%q", tc.raw), func(t *testing.T) {
			got, err := ParseSearchView(tc.raw)
			if err != nil {
				t.Fatalf("ParseSearchView(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("ParseSearchView(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}

	for _, raw := range []string{"invalid", "FULL", "brief", "stub"} {
		t.Run(fmt.Sprintf("invalid_%q", raw), func(t *testing.T) {
			_, err := ParseSearchView(raw)
			var apiErr *httpx.Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("ParseSearchView(%q) err = %v, want *httpx.Error", raw, err)
			}
			if apiErr.Status != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", apiErr.Status, http.StatusBadRequest)
			}
			for _, v := range []string{"full", "summary", "compact"} {
				if !strings.Contains(apiErr.Hint, v) {
					t.Errorf("hint %q missing %q", apiErr.Hint, v)
				}
			}
		})
	}
}

func TestSearchResultMarshalJSON(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	viaID := model.NoteId(101)
	viaRel := model.Supersedes

	t.Run("full view preserves empty body and empty addendums array", func(t *testing.T) {
		res := SearchResult{
			Note: Note{
				NoteId:           201,
				Namespace:        "infra",
				NamespaceId:      11,
				Title:            "Empty note",
				Body:             "",
				Tags:             []string{"pki"},
				Source:           "agent",
				CreatedTime:      now,
				LastActivityTime: now,
				UpdatedTime:      now,
				Archived:         false,
				Addendums:        nil,
			},
			AddendumCount: 0,
			BodyBytes:     0,
			Score:         0.25,
			Depth:         0,
			omitContent:   false,
		}

		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if body, ok := m["body"]; !ok || body != "" {
			t.Errorf("body = (%#v, %v), want (\"\", true)", body, ok)
		}
		addendums, ok := m["addendums"].([]any)
		if !ok || len(addendums) != 0 {
			t.Errorf("addendums = %#v (ok=%v), want []", m["addendums"], ok)
		}
		for _, omitted := range []string{"snippet", "superseded_by", "via_note_id", "via_relation"} {
			if _, exists := m[omitted]; exists {
				t.Errorf("expected %q to be omitted, got %#v", omitted, m[omitted])
			}
		}

		// Ensure existing Note-shaped clients can still unmarshal directly.
		var decoded Note
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshaling SearchResult into Note failed: %v", err)
		}
		if decoded.NoteId != 201 || decoded.Namespace != "infra" || len(decoded.Addendums) != 0 {
			t.Errorf("decoded Note = %+v", decoded)
		}
	})

	t.Run("summary view omits body and addendums while keeping metadata", func(t *testing.T) {
		res := SearchResult{
			Note: Note{
				NoteId:           202,
				Namespace:        "infra",
				NamespaceId:      11,
				Title:            "Proxy PKI",
				Body:             "secret body that must not be serialized",
				Tags:             []string{"proxy", "pki"},
				Source:           "session-1",
				CreatedTime:      now,
				LastActivityTime: now,
				UpdatedTime:      now,
				Archived:         true,
				Addendums:        []Addendum{{AddendumId: 1, Content: "hidden", CreatedTime: now}},
			},
			AddendumCount: 1,
			BodyBytes:     len("secret body that must not be serialized"),
			Snippet:       "<<Proxy>> PKI cert details",
			SupersededBy:  []model.NoteId{303, 304},
			Score:         0.75,
			Depth:         0,
			omitContent:   true,
		}

		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if _, exists := m["body"]; exists {
			t.Errorf("summary JSON unexpectedly included body: %#v", m["body"])
		}
		if _, exists := m["addendums"]; exists {
			t.Errorf("summary JSON unexpectedly included addendums: %#v", m["addendums"])
		}
		for _, wantKey := range []string{
			"note_id", "namespace", "namespace_id", "title", "tags", "source",
			"created_time", "last_activity_time", "updated_time", "archived",
			"addendum_count", "body_bytes", "snippet", "superseded_by", "score", "depth",
		} {
			if _, exists := m[wantKey]; !exists {
				t.Errorf("summary JSON missing key %q: %s", wantKey, string(raw))
			}
		}
		if got := int(m["addendum_count"].(float64)); got != 1 {
			t.Errorf("addendum_count = %d, want 1", got)
		}
		if got := int(m["body_bytes"].(float64)); got != res.BodyBytes {
			t.Errorf("body_bytes = %d, want %d", got, res.BodyBytes)
		}
		if got := m["snippet"].(string); got != res.Snippet {
			t.Errorf("snippet = %q, want %q", got, res.Snippet)
		}
		if !reflect.DeepEqual(m["superseded_by"], []any{float64(303), float64(304)}) {
			t.Errorf("superseded_by = %#v, want [303 304]", m["superseded_by"])
		}
	})

	t.Run("compact depth>0 stub omits content and keeps via metadata", func(t *testing.T) {
		res := SearchResult{
			Note: Note{
				NoteId:           203,
				Namespace:        "ops",
				NamespaceId:      12,
				Title:            "Neighbor",
				Body:             "neighbor body",
				Tags:             []string{},
				Source:           "agent",
				CreatedTime:      now,
				LastActivityTime: now,
				UpdatedTime:      now,
			},
			AddendumCount: 2,
			BodyBytes:     13,
			Snippet:       "neighbor snippet",
			ViaNoteId:     &viaID,
			ViaRelation:   &viaRel,
			Score:         0.125,
			Depth:         1,
			omitContent:   true,
		}

		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if _, exists := m["body"]; exists {
			t.Errorf("compact stub unexpectedly included body")
		}
		if _, exists := m["addendums"]; exists {
			t.Errorf("compact stub unexpectedly included addendums")
		}
		if got := uint64(m["via_note_id"].(float64)); got != uint64(viaID) {
			t.Errorf("via_note_id = %d, want %d", got, viaID)
		}
		if got := m["via_relation"].(string); got != viaRel.String() {
			t.Errorf("via_relation = %q, want %q", got, viaRel.String())
		}
		if got := int(m["depth"].(float64)); got != 1 {
			t.Errorf("depth = %d, want 1", got)
		}
	})
	t.Run("nil tags serialize as empty array in full and summary views", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			omitContent bool
		}{
			{name: "full", omitContent: false},
			{name: "summary", omitContent: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := SearchResult{
					Note: Note{
						NoteId:           204,
						Namespace:        "infra",
						NamespaceId:      11,
						Title:            "No tags",
						Body:             "body",
						Tags:             nil,
						CreatedTime:      now,
						LastActivityTime: now,
						UpdatedTime:      now,
					},
					omitContent: tc.omitContent,
				}
				raw, err := json.Marshal(res)
				if err != nil {
					t.Fatalf("json.Marshal failed: %v", err)
				}
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatalf("json.Unmarshal failed: %v", err)
				}
				tags, ok := m["tags"].([]any)
				if !ok || len(tags) != 0 {
					t.Errorf("tags = %#v (ok=%v), want []", m["tags"], ok)
				}
			})
		}
	})
}

func TestNormalizeSearchQuery(t *testing.T) {
	t.Run("trims whitespace and collapses whitespace-only query to browse", func(t *testing.T) {
		got := normalizeSearchQuery(SearchQuery{
			Query:               "   \t\n  ",
			NamespaceIds:        []model.NamespaceId{},
			ExcludeNamespaceIds: []model.NamespaceId{},
			Tags:                []string{"  ", ""},
		})
		if got.Query != "" {
			t.Errorf("Query = %q, want empty", got.Query)
		}
		if got.Limit != DefaultLimit {
			t.Errorf("Limit = %d, want %d", got.Limit, DefaultLimit)
		}
		if got.View != ViewFull {
			t.Errorf("View = %q, want %q", got.View, ViewFull)
		}
		if got.NamespaceIds != nil {
			t.Errorf("NamespaceIds = %#v, want nil", got.NamespaceIds)
		}
		if got.ExcludeNamespaceIds != nil {
			t.Errorf("ExcludeNamespaceIds = %#v, want nil", got.ExcludeNamespaceIds)
		}
		if got.Tags != nil {
			t.Errorf("Tags = %#v, want nil", got.Tags)
		}
	})

	t.Run("trims surrounding whitespace on text query", func(t *testing.T) {
		got := normalizeSearchQuery(SearchQuery{
			Query: "  proxy   cert  ",
			Limit: 25,
			View:  ViewSummary,
			Tags:  []string{"PKI", "infra"},
		})
		if got.Query != "proxy   cert" {
			t.Errorf("Query = %q, want %q", got.Query, "proxy   cert")
		}
		if got.Limit != 25 || got.View != ViewSummary {
			t.Errorf("Limit=%d View=%q, want 25 and %q", got.Limit, got.View, ViewSummary)
		}
		if !reflect.DeepEqual(got.Tags, []string{"infra", "pki"}) {
			t.Errorf("Tags = %v, want [infra pki]", got.Tags)
		}
	})
}

func TestSearchHandlerValidation(t *testing.T) {
	server := &notesServer{}

	tests := []struct {
		name       string
		body       string
		withUser   bool
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "missing user context",
			body:       `{"query":"test"}`,
			withUser:   false,
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "internal error",
		},
		{
			name:       "malformed JSON",
			body:       `{not json`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "malformed request body",
		},
		{
			name:       "unknown JSON field",
			body:       `{"query":"test","unknown_field":true}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "unknown_field",
		},
		{
			name:       "invalid view",
			body:       `{"query":"test","view":"brief"}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "full, summary, compact",
		},
		{
			name:       "depth negative",
			body:       `{"query":"test","depth":-1}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "depth must be between 0 and 3",
		},
		{
			name:       "depth above max",
			body:       `{"query":"test","depth":4}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "depth must be between 0 and 3",
		},
		{
			name:       "limit zero",
			body:       `{"query":"test","limit":0}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "limit must be between 1 and 100",
		},
		{
			name:       "limit negative",
			body:       `{"query":"test","limit":-5}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "limit must be between 1 and 100",
		},
		{
			name:       "limit above max",
			body:       `{"query":"test","limit":101}`,
			withUser:   true,
			wantStatus: http.StatusBadRequest,
			wantSubstr: "limit must be between 1 and 100",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/search", bytes.NewBufferString(tc.body))
			if tc.withUser {
				req = req.WithContext(auth.NewContext(req.Context(), 42))
			}
			rec := httptest.NewRecorder()
			server.search(rec, req)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantSubstr) {
				t.Errorf("body %q does not contain %q", rec.Body.String(), tc.wantSubstr)
			}
		})
	}
}

const legacySchemaSQL = `
create extension if not exists pg_trgm;
create extension if not exists btree_gin;
create sequence namespace_ids start 101;
create table namespaces (
	namespace_id  bigint primary key default nextval('namespace_ids'),
	user_id       bigint not null,
	name          text not null,
	description   text not null default '',
	created_time  timestamptz not null default now(),
	unique (user_id, name)
);
create sequence note_ids start 101;
create table notes (
	note_id            bigint primary key default nextval('note_ids'),
	user_id            bigint not null,
	namespace_id       bigint not null references namespaces(namespace_id) on delete cascade,
	title              text not null,
	body               text not null default '',
	tags               text[] not null default '{}',
	source             text not null default '',
	created_time       timestamptz not null default now(),
	updated_time       timestamptz not null default now(),
	last_activity_time timestamptz not null default now(),
	archived_time      timestamptz,
	search             tsvector generated always as (
		setweight(to_tsvector('english', title), 'A') ||
		setweight(to_tsvector('english', body), 'B') ||
		setweight(array_to_tsvector(tags), 'C')
	) stored
);
create index note_search on notes using gin (user_id, search);
create index note_tags on notes using gin (user_id, tags);
create index note_title_trgm on notes using gin (user_id, title gin_trgm_ops);
create index note_by_namespace on notes (user_id, namespace_id, last_activity_time desc);
create index note_by_user on notes (user_id, last_activity_time desc);
create table note_edges (
	src_note_id  bigint not null references notes(note_id) on delete cascade,
	dst_note_id  bigint not null references notes(note_id) on delete cascade,
	relation     smallint not null,
	created_time timestamptz not null default now(),
	primary key (src_note_id, dst_note_id, relation),
	check (src_note_id <> dst_note_id)
);
create index edge_by_dst on note_edges (dst_note_id, relation);
create sequence addendum_ids start 101;
create table note_addendums (
	addendum_id  bigint primary key default nextval('addendum_ids'),
	user_id      bigint not null,
	note_id      bigint not null references notes(note_id) on delete cascade,
	content      text not null,
	created_time timestamptz not null default now(),
	search       tsvector generated always as (to_tsvector('english', content)) stored
);
create index addendum_by_note on note_addendums (note_id, created_time);
create index addendum_search on note_addendums using gin (user_id, search);
`

func openSchemaPool(t *testing.T, ctx context.Context, dsn, schemaName string) *store.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig failed: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schemaName + ",public"
	rawPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig failed: %v", err)
	}
	pool := store.NewPool(rawPool)
	t.Cleanup(pool.Close)
	return pool
}

func TestSearchIntegrationPostgres(t *testing.T) {
	dsn := os.Getenv("NOTES_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("NOTES_TEST_POSTGRES_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connecting to postgres: %v", err)
	}
	// Register Close before schema drops so LIFO cleanup drops schemas before
	// closing adminConn.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = adminConn.Close(cleanupCtx)
	})

	if _, err := adminConn.Exec(ctx, `
		create extension if not exists pg_trgm with schema public;
		create extension if not exists btree_gin with schema public;
	`); err != nil {
		t.Fatalf("pre-installing extensions in public: %v", err)
	}

	schemaName := fmt.Sprintf("notes_search_v2_%d", time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("create schema %s", pgx.Identifier{schemaName}.Sanitize())); err != nil {
		t.Fatalf("creating test schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := adminConn.Exec(cleanupCtx, fmt.Sprintf("drop schema if exists %s cascade", pgx.Identifier{schemaName}.Sanitize())); err != nil {
			t.Errorf("dropping test schema %s: %v", schemaName, err)
		}
	})

	pool := openSchemaPool(t, ctx, dsn, schemaName)

	// 1. Validate schema.sql applies cleanly on a separate empty schema.
	freshSchema := schemaName + "_fresh"
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("create schema %s", pgx.Identifier{freshSchema}.Sanitize())); err != nil {
		t.Fatalf("creating fresh test schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := adminConn.Exec(cleanupCtx, fmt.Sprintf("drop schema if exists %s cascade", pgx.Identifier{freshSchema}.Sanitize())); err != nil {
			t.Errorf("dropping fresh test schema %s: %v", freshSchema, err)
		}
	})
	freshPool := openSchemaPool(t, ctx, dsn, freshSchema)
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "schema.sql"))
	if err != nil {
		t.Fatalf("reading schema.sql: %v", err)
	}
	if err := freshPool.Call(ctx, func(conn *pgx.Conn) error {
		_, execErr := conn.Exec(ctx, string(schemaBytes))
		return execErr
	}); err != nil {
		t.Fatalf("applying schema.sql: %v", err)
	}

	// 2. Apply legacy schema, seed a pre-migration row, and run migration twice.
	migrationBytes, err := os.ReadFile(filepath.Join("..", "..", "migrations", "001_search_efficiency.sql"))
	if err != nil {
		t.Fatalf("reading migration: %v", err)
	}
	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, legacySchemaSQL); err != nil {
			return fmt.Errorf("applying legacy schema: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	nsData := namespaces.NewNamespaceData(pool)
	noteData := NewNoteData(pool)
	const userA auth.UserId = 9001
	const userB auth.UserId = 9002

	nsInfra, err := nsData.CreateNamespace(ctx, userA, "infra", "infrastructure")
	if err != nil {
		t.Fatalf("create infra ns: %v", err)
	}
	nsReleases, err := nsData.CreateNamespace(ctx, userA, "releases", "deployments")
	if err != nil {
		t.Fatalf("create releases ns: %v", err)
	}
	nsPrivate, err := nsData.CreateNamespace(ctx, userA, "private", "excluded")
	if err != nil {
		t.Fatalf("create private ns: %v", err)
	}
	nsOtherUser, err := nsData.CreateNamespace(ctx, userB, "infra", "other tenant")
	if err != nil {
		t.Fatalf("create userB ns: %v", err)
	}

	idPKI, err := noteData.CreateNote(ctx, userA, nsInfra, "service-root.pem", "Installed under app.tls.ca_bundle via worker-pool", []string{"pki"}, "test")
	if err != nil {
		t.Fatalf("create pki note: %v", err)
	}
	if _, err := noteData.AddAddendum(ctx, userA, idPKI, "Refactored internal/notes/search.go helper"); err != nil {
		t.Fatalf("add addendum to pki note: %v", err)
	}

	// Run migration twice to prove idempotency and preservation of existing rows.
	for attempt := 1; attempt <= 2; attempt++ {
		if err := pool.Call(ctx, func(conn *pgx.Conn) error {
			_, execErr := conn.Exec(ctx, string(migrationBytes))
			return execErr
		}); err != nil {
			t.Fatalf("migration run %d failed: %v", attempt, err)
		}
	}

	// Confirm partial indexes exist and generated columns include regexp_replace.
	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		for _, table := range []string{"notes", "note_addendums"} {
			var expr string
			if err := conn.QueryRow(ctx, `
				select pg_get_expr(d.adbin, d.adrelid)
				from pg_attribute a
				join pg_attrdef d on d.adrelid = a.attrelid and d.adnum = a.attnum
				where a.attrelid = $1::regclass and a.attname = 'search' and not a.attisdropped`,
				table,
			).Scan(&expr); err != nil {
				return fmt.Errorf("checking %s.search expr: %w", table, err)
			}
			if !strings.Contains(expr, "regexp_replace") {
				return fmt.Errorf("%s.search missing regexp_replace: %s", table, expr)
			}
		}
		for _, idx := range []string{"note_active_by_user", "note_active_by_namespace"} {
			var found bool
			if err := conn.QueryRow(ctx, `
				select exists (
					select 1 from pg_indexes where schemaname = $1 and indexname = $2
				)`, schemaName, idx).Scan(&found); err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("missing index %s", idx)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Seed remaining fixtures.
	idReleasePartial, err := noteData.CreateNote(ctx, userA, nsReleases, "Canary rollout", "Deployed canary release pipeline to staging", nil, "test")
	if err != nil {
		t.Fatalf("create partial release note: %v", err)
	}
	idReleaseFull, err := noteData.CreateNote(ctx, userA, nsReleases, "Deploy release pipeline", "Full deploy release pipeline canary rollback plan confirmed", nil, "test")
	if err != nil {
		t.Fatalf("create full release note: %v", err)
	}
	idOld, err := noteData.CreateNote(ctx, userA, nsInfra, "Old proxy config", "legacy reverse proxy TLS certificate notes", nil, "test")
	if err != nil {
		t.Fatalf("create old note: %v", err)
	}
	idNew, err := noteData.CreateNote(ctx, userA, nsInfra, "New proxy config", "replacement reverse proxy TLS certificate notes", nil, "test")
	if err != nil {
		t.Fatalf("create new note: %v", err)
	}
	idArchivedSup, err := noteData.CreateNote(ctx, userA, nsInfra, "Archived draft", "abandoned proxy draft", nil, "test")
	if err != nil {
		t.Fatalf("create archived draft: %v", err)
	}
	if _, err := noteData.SetArchived(ctx, userA, idArchivedSup, true); err != nil {
		t.Fatalf("archive draft: %v", err)
	}
	idPrivate, err := noteData.CreateNote(ctx, userA, nsPrivate, "Private release", "deploy release pipeline canary rollback secret", nil, "test")
	if err != nil {
		t.Fatalf("create private note: %v", err)
	}
	idNeighbor, err := noteData.CreateNote(ctx, userA, nsInfra, "Cycle target", "unrelated operational runbook content", nil, "test")
	if err != nil {
		t.Fatalf("create neighbor note: %v", err)
	}
	idUserB, err := noteData.CreateNote(ctx, userB, nsOtherUser, "Other user note", "service bundle deploy release pipeline canary rollback", nil, "test")
	if err != nil {
		t.Fatalf("create userB note: %v", err)
	}

	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		stmts := []struct {
			src, dst model.NoteId
			rel      model.Relation
		}{
			{idNew, idOld, model.Supersedes},
			{idArchivedSup, idOld, model.Supersedes},
			{idPKI, idNeighbor, model.DependsOn},
			{idNeighbor, idPKI, model.RelatesTo}, // intentional 2-cycle
			{idPKI, idPrivate, model.RelatesTo},  // crosses into excluded namespace
			{idUserB, idOld, model.Supersedes},   // cross-tenant edge should be ignored
		}
		for _, e := range stmts {
			if _, err := conn.Exec(ctx,
				`insert into note_edges (src_note_id, dst_note_id, relation) values ($1, $2, $3)`,
				e.src, e.dst, e.rel); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("inserting edges: %v", err)
	}

	// Identifier split on title/body and addendum.
	splitHits, err := noteData.Search(ctx, userA, SearchQuery{Query: "service bundle", Depth: 0, Limit: 10})
	if err != nil {
		t.Fatalf("identifier split search: %v", err)
	}
	if len(splitHits) == 0 || splitHits[0].NoteId != idPKI {
		t.Fatalf("expected idPKI (%d) as top hit for 'service bundle', got %+v", idPKI, splitHits)
	}
	addHits, err := noteData.Search(ctx, userA, SearchQuery{Query: "search go", Depth: 0, Limit: 10})
	if err != nil {
		t.Fatalf("addendum identifier split search: %v", err)
	}
	if len(addHits) == 0 || addHits[0].NoteId != idPKI {
		t.Fatalf("expected idPKI (%d) for addendum 'search go', got %+v", idPKI, addHits)
	}

	// Soft-OR partial recall + full match outranking partial match + exclude_namespaces.
	orHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query:               "deploy release pipeline canary rollback",
		ExcludeNamespaceIds: []model.NamespaceId{nsPrivate},
		Depth:               0,
		Limit:               10,
	})
	if err != nil {
		t.Fatalf("soft-OR search: %v", err)
	}
	if len(orHits) != 2 {
		t.Fatalf("expected 2 non-excluded soft-OR hits, got %d: %+v", len(orHits), orHits)
	}
	if orHits[0].NoteId != idReleaseFull || orHits[1].NoteId != idReleasePartial {
		t.Fatalf("unexpected soft-OR ranking: got [%d, %d], want [%d, %d]",
			orHits[0].NoteId, orHits[1].NoteId, idReleaseFull, idReleasePartial)
	}

	// ViewSummary omits body/addendums, computes body_bytes, addendum_count, snippet.
	summaryHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query: "service bundle",
		Depth: 0,
		Limit: 10,
		View:  ViewSummary,
	})
	if err != nil {
		t.Fatalf("summary search: %v", err)
	}
	if len(summaryHits) == 0 {
		t.Fatalf("expected summary hit")
	}
	rawSummary, err := json.Marshal(summaryHits[0])
	if err != nil {
		t.Fatalf("marshal summary hit: %v", err)
	}
	var sm map[string]any
	if err := json.Unmarshal(rawSummary, &sm); err != nil {
		t.Fatalf("unmarshal summary hit: %v", err)
	}
	if _, ok := sm["body"]; ok {
		t.Errorf("summary view returned body field")
	}
	if _, ok := sm["addendums"]; ok {
		t.Errorf("summary view returned addendums field")
	}
	if summaryHits[0].AddendumCount != 1 {
		t.Errorf("addendum_count = %d, want 1", summaryHits[0].AddendumCount)
	}
	if wantBytes := len("Installed under app.tls.ca_bundle via worker-pool"); summaryHits[0].BodyBytes != wantBytes {
		t.Errorf("body_bytes = %d, want %d", summaryHits[0].BodyBytes, wantBytes)
	}
	if summaryHits[0].Snippet == "" {
		t.Errorf("expected non-empty snippet in summary view")
	}

	// ViewCompact + cycle-safe graph expansion + exclude_namespaces during walk.
	compactHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query:               "service bundle",
		ExcludeNamespaceIds: []model.NamespaceId{nsPrivate},
		Depth:               MaxDepth,
		Limit:               10,
		View:                ViewCompact,
	})
	if err != nil {
		t.Fatalf("compact search: %v", err)
	}
	seen := make(map[model.NoteId]SearchResult)
	for _, h := range compactHits {
		if h.NoteId == idPrivate {
			t.Errorf("excluded private note leaked through graph expansion")
		}
		if h.NoteId == idUserB {
			t.Errorf("cross-tenant note leaked")
		}
		if _, dup := seen[h.NoteId]; dup {
			t.Errorf("duplicate note_id %d returned from cyclic walk", h.NoteId)
		}
		seen[h.NoteId] = h
	}
	direct, ok := seen[idPKI]
	if !ok || direct.Depth != 0 || direct.Body == "" || len(direct.Addendums) != 1 {
		t.Fatalf("unexpected compact depth=0 result: %+v", direct)
	}
	neighbor, ok := seen[idNeighbor]
	if !ok || neighbor.Depth != 1 || neighbor.ViaNoteId == nil || *neighbor.ViaNoteId != idPKI || neighbor.ViaRelation == nil {
		t.Fatalf("unexpected compact depth=1 neighbor: %+v", neighbor)
	}
	rawNeighbor, err := json.Marshal(neighbor)
	if err != nil {
		t.Fatalf("marshal neighbor: %v", err)
	}
	var nm map[string]any
	if err := json.Unmarshal(rawNeighbor, &nm); err != nil {
		t.Fatalf("unmarshal neighbor: %v", err)
	}
	if _, exists := nm["body"]; exists {
		t.Errorf("compact depth=1 unexpectedly included body")
	}
	if _, exists := nm["addendums"]; exists {
		t.Errorf("compact depth=1 unexpectedly included addendums")
	}

	// Supersedes penalty and superseded_by (only active same-tenant superseding notes).
	supHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query: "proxy certificate",
		Depth: 0,
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("supersedes search: %v", err)
	}
	var oldHit, newHit *SearchResult
	for i := range supHits {
		switch supHits[i].NoteId {
		case idOld:
			oldHit = &supHits[i]
		case idNew:
			newHit = &supHits[i]
		}
	}
	if oldHit == nil || newHit == nil {
		t.Fatalf("expected both old and new proxy notes, got %+v", supHits)
	}
	if !reflect.DeepEqual(oldHit.SupersededBy, []model.NoteId{idNew}) {
		t.Errorf("oldHit.SupersededBy = %v, want [%d]", oldHit.SupersededBy, idNew)
	}
	if oldHit.Score >= newHit.Score {
		t.Errorf("expected superseded note score (%v) < active replacement score (%v)", oldHit.Score, newHit.Score)
	}

	// Browse path also returns superseded_by and honors exclude_namespaces.
	browseHits, err := noteData.Search(ctx, userA, SearchQuery{
		ExcludeNamespaceIds: []model.NamespaceId{nsPrivate},
		Limit:               20,
		View:                ViewSummary,
	})
	if err != nil {
		t.Fatalf("browse search: %v", err)
	}
	foundOldBrowse := false
	for _, h := range browseHits {
		if h.NoteId == idPrivate {
			t.Errorf("excluded private note leaked in browse")
		}
		if h.Snippet != "" {
			t.Errorf("expected empty snippet when browsing, got %q", h.Snippet)
		}
		if h.NoteId == idOld {
			foundOldBrowse = true
			if !reflect.DeepEqual(h.SupersededBy, []model.NoteId{idNew}) {
				t.Errorf("browse old.SupersededBy = %v, want [%d]", h.SupersededBy, idNew)
			}
		}
	}
	if !foundOldBrowse {
		t.Errorf("expected idOld in browse results")
	}

	// Verify EXPLAIN confirms seedable is inlined (not materialized).
	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		rows, err := conn.Query(ctx, "EXPLAIN "+searchNotes,
			"service bundle", nil, nil, false, 1, 10, userA, nil, "service OR bundle", false, false)
		if err != nil {
			return err
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			plan.WriteString(line)
			plan.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if strings.Contains(plan.String(), "CTE Scan on seedable") {
			return fmt.Errorf("seedable was materialized unexpectedly:\n%s", plan.String())
		}
		return nil
	}); err != nil {
		t.Fatalf("EXPLAIN check failed: %v", err)
	}

	// HTTP handler namespace resolution edge cases.
	server := &notesServer{db: noteData, namespaces: nsData}
	callSearch := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/search", bytes.NewBufferString(body))
		req = req.WithContext(auth.NewContext(req.Context(), userA))
		rec := httptest.NewRecorder()
		server.search(rec, req)
		return rec
	}

	// Missing "default" namespace returns 200 {"results":[]}.
	rec := callSearch(`{"query":"anything","namespaces":["default"]}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"results":[]}` {
		t.Errorf("missing default ns: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown custom namespace returns 400 with hint.
	rec = callSearch(`{"query":"anything","namespaces":["nonexistent"]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "hint") {
		t.Errorf("unknown custom ns: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown exclude_namespaces entry is silently ignored.
	rec = callSearch(`{"query":"service bundle","exclude_namespaces":["nonexistent","private"],"view":"summary"}`)
	if rec.Code != http.StatusOK {
		t.Errorf("unknown exclude ns: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Weak direct match linked from a strong direct match stays depth=0 (full
	// body in ViewCompact) while preserving the higher propagated max score.
	idStrong, err := noteData.CreateNote(ctx, userA, nsInfra, "zephyrite kalium quartzite", "zephyrite kalium quartzite mineral crystal lattice", []string{"zephyrite"}, "test")
	if err != nil {
		t.Fatalf("create strong direct match note: %v", err)
	}
	idWeak, err := noteData.CreateNote(ctx, userA, nsInfra, "Unrelated lab memo", "Briefly mentions zephyrite once among hardware racks cables power supplies and cooling fans.", nil, "test")
	if err != nil {
		t.Fatalf("create weak direct match note: %v", err)
	}
	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `insert into note_edges (src_note_id, dst_note_id, relation) values ($1, $2, $3)`,
			idStrong, idWeak, model.RelatesTo)
		return err
	}); err != nil {
		t.Fatalf("linking strong to weak note: %v", err)
	}

	depth0DirectHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query: "zephyrite kalium quartzite",
		Depth: 0,
		Limit: 10,
		View:  ViewCompact,
	})
	if err != nil {
		t.Fatalf("depth=0 direct match search: %v", err)
	}
	var strong0, weak0 *SearchResult
	for i := range depth0DirectHits {
		switch depth0DirectHits[i].NoteId {
		case idStrong:
			strong0 = &depth0DirectHits[i]
		case idWeak:
			weak0 = &depth0DirectHits[i]
		}
	}
	if strong0 == nil || weak0 == nil {
		t.Fatalf("expected both strong and weak direct hits at depth=0, got %+v", depth0DirectHits)
	}
	if weak0.Score >= strong0.Score*0.5 {
		t.Fatalf("test setup invalid: weak standalone score (%v) must be < strong*0.5 (%v)", weak0.Score, strong0.Score*0.5)
	}

	depth1DirectHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query: "zephyrite kalium quartzite",
		Depth: 1,
		Limit: 10,
		View:  ViewCompact,
	})
	if err != nil {
		t.Fatalf("depth=1 direct match search: %v", err)
	}
	var strong1, weak1 *SearchResult
	for i := range depth1DirectHits {
		switch depth1DirectHits[i].NoteId {
		case idStrong:
			strong1 = &depth1DirectHits[i]
		case idWeak:
			weak1 = &depth1DirectHits[i]
		}
	}
	if strong1 == nil || weak1 == nil {
		t.Fatalf("expected both strong and weak hits at depth=1, got %+v", depth1DirectHits)
	}
	if weak1.Depth != 0 {
		t.Errorf("weak direct match flipped to depth=%d, want 0", weak1.Depth)
	}
	if weak1.ViaNoteId != nil || weak1.ViaRelation != nil {
		t.Errorf("weak direct match has via metadata (%v, %v), want nil", weak1.ViaNoteId, weak1.ViaRelation)
	}
	if wantScore := strong0.Score * 0.5; math.Abs(weak1.Score-wantScore) > 1e-12 {
		t.Errorf("weak1.Score = %v, want preserved max score %v", weak1.Score, wantScore)
	}
	if weak1.Body == "" {
		t.Errorf("ViewCompact omitted body of weak direct match at depth=0")
	}
	rawWeak1, err := json.Marshal(*weak1)
	if err != nil {
		t.Fatalf("marshal weak1: %v", err)
	}
	var wm map[string]any
	if err := json.Unmarshal(rawWeak1, &wm); err != nil {
		t.Fatalf("unmarshal weak1: %v", err)
	}
	if _, ok := wm["body"]; !ok {
		t.Errorf("ViewCompact JSON for weak direct match missing body")
	}
	if _, ok := wm["addendums"]; !ok {
		t.Errorf("ViewCompact JSON for weak direct match missing addendums")
	}

	// 2-hop graph expansion must not bridge through excluded namespaces or archived notes.
	idBridgeSeed, err := noteData.CreateNote(ctx, userA, nsInfra, "Bridge anchor", "bridgeanchor origin note", nil, "test")
	if err != nil {
		t.Fatalf("create bridge seed: %v", err)
	}
	idExcludedBridge, err := noteData.CreateNote(ctx, userA, nsPrivate, "Excluded middle", "hidden midpoint note", nil, "test")
	if err != nil {
		t.Fatalf("create excluded bridge: %v", err)
	}
	idBeyondExcluded, err := noteData.CreateNote(ctx, userA, nsInfra, "Beyond excluded", "reachable only via private namespace", nil, "test")
	if err != nil {
		t.Fatalf("create beyond excluded: %v", err)
	}
	idArchivedBridge, err := noteData.CreateNote(ctx, userA, nsInfra, "Archived middle", "archived midpoint note", nil, "test")
	if err != nil {
		t.Fatalf("create archived bridge: %v", err)
	}
	if _, err := noteData.SetArchived(ctx, userA, idArchivedBridge, true); err != nil {
		t.Fatalf("archive middle note: %v", err)
	}
	idBeyondArchived, err := noteData.CreateNote(ctx, userA, nsInfra, "Beyond archived", "reachable only via archived note", nil, "test")
	if err != nil {
		t.Fatalf("create beyond archived: %v", err)
	}
	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		edges := [][2]model.NoteId{
			{idBridgeSeed, idExcludedBridge},
			{idExcludedBridge, idBeyondExcluded},
			{idBridgeSeed, idArchivedBridge},
			{idArchivedBridge, idBeyondArchived},
		}
		for _, e := range edges {
			if _, err := conn.Exec(ctx, `insert into note_edges (src_note_id, dst_note_id, relation) values ($1, $2, $3)`,
				e[0], e[1], model.RelatesTo); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("inserting bridge edges: %v", err)
	}

	filteredBridgeHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query:               "bridgeanchor",
		ExcludeNamespaceIds: []model.NamespaceId{nsPrivate},
		IncludeArchived:     false,
		Depth:               MaxDepth,
		Limit:               20,
	})
	if err != nil {
		t.Fatalf("filtered bridge search: %v", err)
	}
	if len(filteredBridgeHits) != 1 || filteredBridgeHits[0].NoteId != idBridgeSeed {
		t.Fatalf("expected only idBridgeSeed (%d) without bridging, got %+v", idBridgeSeed, filteredBridgeHits)
	}

	unfilteredBridgeHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query:           "bridgeanchor",
		IncludeArchived: true,
		Depth:           MaxDepth,
		Limit:           20,
	})
	if err != nil {
		t.Fatalf("unfiltered bridge search: %v", err)
	}
	unfilteredSeen := make(map[model.NoteId]int, len(unfilteredBridgeHits))
	for _, h := range unfilteredBridgeHits {
		unfilteredSeen[h.NoteId] = h.Depth
	}
	if unfilteredSeen[idBeyondExcluded] != 2 || unfilteredSeen[idBeyondArchived] != 2 {
		t.Fatalf("expected both 2-hop targets when unfiltered, got depths %+v", unfilteredSeen)
	}

	// Stop-word-only query with ViewSummary does not error.
	stopHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query: "the and of",
		Depth: 0,
		Limit: 10,
		View:  ViewSummary,
	})
	if err != nil {
		t.Fatalf("stop-word-only summary search failed: %v", err)
	}
	for _, h := range stopHits {
		if _, err := json.Marshal(h); err != nil {
			t.Fatalf("marshaling stop-word summary hit %d failed: %v", h.NoteId, err)
		}
	}

	// Whitespace-only query in NoteData.Search routes cleanly to browse path.
	wsBrowseHits, err := noteData.Search(ctx, userA, SearchQuery{
		Query:               "   \t\n ",
		ExcludeNamespaceIds: []model.NamespaceId{nsPrivate},
		Limit:               20,
		View:                ViewSummary,
	})
	if err != nil {
		t.Fatalf("whitespace-only browse search failed: %v", err)
	}
	if len(wsBrowseHits) == 0 {
		t.Fatalf("expected browse results for whitespace-only query")
	}
	for _, h := range wsBrowseHits {
		if h.NoteId == idPrivate {
			t.Errorf("excluded private note leaked in whitespace browse")
		}
		if h.Snippet != "" {
			t.Errorf("expected empty snippet in whitespace browse, got %q", h.Snippet)
		}
	}
}
