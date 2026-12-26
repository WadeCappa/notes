package namespaces

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
)

func testUserPair(t *testing.T) (auth.UserId, auth.UserId) {
	t.Helper()
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("reading random test user id: %v", err)
	}
	// Keep well within positive signed bigint range and avoid collisions with
	// real authmaster ids or concurrent test runs.
	base := auth.UserId(9_000_000_000_000 + (binary.LittleEndian.Uint64(buf[:]) % 1_000_000_000_000)*2)
	return base, base + 1
}

func TestNamespaceJSONSerialization(t *testing.T) {
	created := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		ns   Namespace
		want map[string]any
	}{
		{
			name: "zero counts serialized explicitly",
			ns: Namespace{
				NamespaceId:   101,
				Name:          "empty",
				Description:   "no notes yet",
				CreatedTime:   created,
				NoteCount:     0,
				ArchivedCount: 0,
			},
			want: map[string]any{
				"namespace_id":   float64(101),
				"name":           "empty",
				"description":    "no notes yet",
				"created_time":   "2026-12-26T05:00:00Z",
				"note_count":     float64(0),
				"archived_count": float64(0),
			},
		},
		{
			name: "nonzero active and archived counts",
			ns: Namespace{
				NamespaceId:   102,
				Name:          "backend",
				Description:   "service notes",
				CreatedTime:   created,
				NoteCount:     7,
				ArchivedCount: 3,
			},
			want: map[string]any{
				"namespace_id":   float64(102),
				"name":           "backend",
				"description":    "service notes",
				"created_time":   "2026-12-26T05:00:00Z",
				"note_count":     float64(7),
				"archived_count": float64(3),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.ns)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("json.Unmarshal failed: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("JSON = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestResolveFilterNamesEmptyFastPath(t *testing.T) {
	// Nil pool proves neither call hits Postgres.
	db := NewNamespaceData(nil)
	cases := []struct {
		name    string
		include []string
		exclude []string
	}{
		{name: "both nil", include: nil, exclude: nil},
		{name: "both empty slices", include: []string{}, exclude: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc, exc, emptyMatch, err := db.ResolveFilterNames(context.Background(), 1, tc.include, tc.exclude)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if inc != nil || exc != nil || emptyMatch {
				t.Fatalf("got (%v, %v, %v), want (nil, nil, false)", inc, exc, emptyMatch)
			}
		})
	}
}

func TestDedupeNames(t *testing.T) {
	got := dedupeNames([]string{"b", "a", "b"}, []string{"a", "c", "b", "c"})
	want := []string{"b", "a", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dedupeNames = %v, want %v", got, want)
	}
}

func TestResolveFilterMap(t *testing.T) {
	found := map[string]model.NamespaceId{
		"backend": 101,
		"infra":   102,
		"archive": 103,
	}
	foundWithDefault := map[string]model.NamespaceId{
		"default": 100,
		"backend": 101,
	}

	cases := []struct {
		name        string
		include     []string
		exclude     []string
		found       map[string]model.NamespaceId
		wantInc     []model.NamespaceId
		wantExc     []model.NamespaceId
		wantEmpty   bool
		wantStatus  int
		wantErrPart string
	}{
		{
			name:    "both empty",
			found:   found,
			wantInc: nil,
			wantExc: nil,
		},
		{
			name:      "only default missing yields emptyMatch",
			include:   []string{DefaultName},
			found:     found,
			wantEmpty: true,
		},
		{
			name:      "duplicate default missing yields emptyMatch",
			include:   []string{DefaultName, DefaultName},
			exclude:   []string{"backend"},
			found:     found,
			wantEmpty: true,
		},
		{
			name:    "backend and missing default returns backend only",
			include: []string{"backend", DefaultName},
			found:   found,
			wantInc: []model.NamespaceId{101},
		},
		{
			name:    "default present is resolved and deduplicated",
			include: []string{DefaultName, "backend", DefaultName},
			found:   foundWithDefault,
			wantInc: []model.NamespaceId{100, 101},
		},
		{
			name:        "missing custom alongside missing default returns 400",
			include:     []string{DefaultName, "missing"},
			found:       found,
			wantStatus:  http.StatusBadRequest,
			wantErrPart: "missing",
		},
		{
			name:        "multiple missing deduplicated in order",
			include:     []string{"backend", "beta", "beta", "alpha"},
			found:       found,
			wantStatus:  http.StatusBadRequest,
			wantErrPart: "[beta alpha]",
		},
		{
			name:        "empty string in include is rejected",
			include:     []string{""},
			found:       found,
			wantStatus:  http.StatusBadRequest,
			wantErrPart: "unknown namespace(s)",
		},
		{
			name:    "unknown exclude only is ignored with nil slices",
			exclude: []string{"does-not-exist"},
			found:   found,
			wantInc: nil,
			wantExc: nil,
		},
		{
			name:    "exclude deduplicates and ignores unknown",
			exclude: []string{"archive", "nope", "infra", "archive"},
			found:   found,
			wantInc: nil,
			wantExc: []model.NamespaceId{103, 102},
		},
		{
			name:    "include and exclude preserve order and deduplicate independently",
			include: []string{"infra", "backend", "infra"},
			exclude: []string{"archive", "missing", "infra", "archive"},
			found:   found,
			wantInc: []model.NamespaceId{102, 101},
			wantExc: []model.NamespaceId{103, 102},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc, exc, emptyMatch, err := resolveFilterMap(tc.include, tc.exclude, tc.found)
			if tc.wantStatus != 0 {
				var apiErr *httpx.Error
				if !errors.As(err, &apiErr) {
					t.Fatalf("err = %v, want *httpx.Error", err)
				}
				if apiErr.Status != tc.wantStatus {
					t.Fatalf("status = %d, want %d", apiErr.Status, tc.wantStatus)
				}
				if !strings.Contains(apiErr.Message, tc.wantErrPart) {
					t.Fatalf("message = %q, want substring %q", apiErr.Message, tc.wantErrPart)
				}
				if apiErr.Hint == "" {
					t.Fatalf("expected non-empty hint on error %v", apiErr)
				}
				if inc != nil || exc != nil || emptyMatch {
					t.Fatalf("expected zero results on error, got (%v, %v, %v)", inc, exc, emptyMatch)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if emptyMatch != tc.wantEmpty {
				t.Fatalf("emptyMatch = %v, want %v", emptyMatch, tc.wantEmpty)
			}
			if tc.wantInc == nil && inc != nil {
				t.Fatalf("includeIds = %#v, want nil", inc)
			}
			if tc.wantExc == nil && exc != nil {
				t.Fatalf("excludeIds = %#v, want nil", exc)
			}
			if !reflect.DeepEqual(inc, tc.wantInc) {
				t.Fatalf("includeIds = %v, want %v", inc, tc.wantInc)
			}
			if !reflect.DeepEqual(exc, tc.wantExc) {
				t.Fatalf("excludeIds = %v, want %v", exc, tc.wantExc)
			}
		})
	}
}

func TestNamespaceHandlersValidation(t *testing.T) {
	mux := http.NewServeMux()
	Routes(mux, NewNamespaceData(nil))

	t.Run("GET /v1/namespaces without user context fails closed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/namespaces", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusInternalServerError, rec.Body.String())
		}
	})

	createCases := []struct {
		name       string
		withUser   bool
		body       string
		wantStatus int
	}{
		{
			name:       "missing user context",
			withUser:   false,
			body:       `{"name":"backend"}`,
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "malformed JSON",
			withUser:   true,
			body:       `{not-json`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown field rejected",
			withUser:   true,
			body:       `{"name":"backend","extra":true}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty name",
			withUser:   true,
			body:       `{"name":""}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "whitespace name",
			withUser:   true,
			body:       `{"name":"   \t\n"}`,
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range createCases {
		t.Run("POST /v1/namespaces "+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/namespaces", strings.NewReader(tc.body))
			if tc.withUser {
				req = req.WithContext(auth.NewContext(req.Context(), 42))
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestLiveNamespacesCountsAndResolveFilterNames(t *testing.T) {
	dsn := os.Getenv("NOTES_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("NOTES_TEST_POSTGRES_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(pool.Close)

	userA, userB := testUserPair(t)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := pool.Raw().Exec(cleanupCtx, `delete from namespaces where user_id = any($1::bigint[])`, []auth.UserId{userA, userB}); err != nil {
			t.Errorf("cleaning up test namespaces: %v", err)
		}
	})

	db := NewNamespaceData(pool)
	mux := http.NewServeMux()
	Routes(mux, db)

	// Empty tenant: GET returns [] and ResolveFilterNames(["default"]) sets emptyMatch.
	req := httptest.NewRequest(http.MethodGet, "/v1/namespaces", nil)
	req = req.WithContext(auth.NewContext(ctx, userA))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET empty namespaces status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"namespaces":[]`) {
		t.Fatalf("expected empty namespaces array, got %s", rec.Body.String())
	}

	inc, exc, emptyMatch, err := db.ResolveFilterNames(ctx, userA, []string{DefaultName}, nil)
	if err != nil || !emptyMatch || inc != nil || exc != nil {
		t.Fatalf("ResolveFilterNames([default]) = (%v, %v, %v, %v), want (nil, nil, true, nil)", inc, exc, emptyMatch, err)
	}

	userAEmpty, err := db.CreateNamespace(ctx, userA, "empty", "no notes")
	if err != nil {
		t.Fatalf("CreateNamespace(userA, empty): %v", err)
	}
	userABackend, err := db.CreateNamespace(ctx, userA, "backend", "service notes")
	if err != nil {
		t.Fatalf("CreateNamespace(userA, backend): %v", err)
	}
	userBBackend, err := db.CreateNamespace(ctx, userB, "backend", "other user")
	if err != nil {
		t.Fatalf("CreateNamespace(userB, backend): %v", err)
	}
	userBSecret, err := db.CreateNamespace(ctx, userB, "secret", "private")
	if err != nil {
		t.Fatalf("CreateNamespace(userB, secret): %v", err)
	}
	_ = userBSecret

	insertNote := func(userId auth.UserId, nsId model.NamespaceId, title string, archived bool) {
		t.Helper()
		var q string
		if archived {
			q = `insert into notes (user_id, namespace_id, title, body, archived_time) values ($1, $2, $3, 'body', now())`
		} else {
			q = `insert into notes (user_id, namespace_id, title, body) values ($1, $2, $3, 'body')`
		}
		if _, err := pool.Raw().Exec(ctx, q, userId, nsId, title); err != nil {
			t.Fatalf("inserting note %q: %v", title, err)
		}
	}
	insertNote(userA, userABackend, "active 1", false)
	insertNote(userA, userABackend, "active 2", false)
	insertNote(userA, userABackend, "archived 1", true)
	insertNote(userB, userBBackend, "other active 1", false)
	insertNote(userB, userBBackend, "other active 2", false)
	insertNote(userB, userBBackend, "other archived 1", true)

	// Verify GET /v1/namespaces counts and multi-tenant isolation.
	req = httptest.NewRequest(http.MethodGet, "/v1/namespaces", nil)
	req = req.WithContext(auth.NewContext(ctx, userA))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET namespaces status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp getNamespacesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshaling namespaces response: %v", err)
	}
	if len(resp.Namespaces) != 2 {
		t.Fatalf("got %d namespaces, want 2: %+v", len(resp.Namespaces), resp.Namespaces)
	}
	// Ordered alphabetically by name: "backend" before "empty".
	if resp.Namespaces[0].NamespaceId != userABackend || resp.Namespaces[0].NoteCount != 2 || resp.Namespaces[0].ArchivedCount != 1 {
		t.Fatalf("backend namespace = %+v, want id=%d note_count=2 archived_count=1", resp.Namespaces[0], userABackend)
	}
	if resp.Namespaces[1].NamespaceId != userAEmpty || resp.Namespaces[1].NoteCount != 0 || resp.Namespaces[1].ArchivedCount != 0 {
		t.Fatalf("empty namespace = %+v, want id=%d note_count=0 archived_count=0", resp.Namespaces[1], userAEmpty)
	}

	userBList, err := db.GetNamespaces(ctx, userB)
	if err != nil {
		t.Fatalf("GetNamespaces(userB): %v", err)
	}
	if len(userBList) != 2 || userBList[0].NoteCount != 2 || userBList[0].ArchivedCount != 1 || userBList[1].NoteCount != 0 || userBList[1].ArchivedCount != 0 {
		t.Fatalf("userB namespaces = %+v, unexpected counts", userBList)
	}

	// ["backend", "default"] when default doesn't exist yet -> [userABackend].
	inc, exc, emptyMatch, err = db.ResolveFilterNames(ctx, userA, []string{"backend", DefaultName}, nil)
	if err != nil || emptyMatch || exc != nil || !reflect.DeepEqual(inc, []model.NamespaceId{userABackend}) {
		t.Fatalf("ResolveFilterNames([backend, default]) = (%v, %v, %v, %v)", inc, exc, emptyMatch, err)
	}

	// Other tenant's namespace in include -> 400 (does not leak existence).
	_, _, _, err = db.ResolveFilterNames(ctx, userA, []string{"secret"}, nil)
	var apiErr *httpx.Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("ResolveFilterNames([secret]) err = %v, want 400", err)
	}

	// Unknown and other-tenant names in exclude -> silently ignored.
	inc, exc, emptyMatch, err = db.ResolveFilterNames(ctx, userA, nil, []string{"secret", "missing"})
	if err != nil || emptyMatch || inc != nil || exc != nil {
		t.Fatalf("ResolveFilterNames(exclude=[secret, missing]) = (%v, %v, %v, %v), want (nil, nil, false, nil)", inc, exc, emptyMatch, err)
	}

	// Mixed include + exclude resolved in one query with dedup.
	inc, exc, emptyMatch, err = db.ResolveFilterNames(ctx, userA, []string{"backend", "backend"}, []string{"empty", "secret", "empty"})
	if err != nil || emptyMatch || !reflect.DeepEqual(inc, []model.NamespaceId{userABackend}) || !reflect.DeepEqual(exc, []model.NamespaceId{userAEmpty}) {
		t.Fatalf("ResolveFilterNames(mixed) = (%v, %v, %v, %v)", inc, exc, emptyMatch, err)
	}

	// Once default exists for userA, ["default"] resolves normally.
	userADefault, err := db.EnsureDefault(ctx, userA)
	if err != nil {
		t.Fatalf("EnsureDefault(userA): %v", err)
	}
	inc, exc, emptyMatch, err = db.ResolveFilterNames(ctx, userA, []string{DefaultName, DefaultName}, nil)
	if err != nil || emptyMatch || exc != nil || !reflect.DeepEqual(inc, []model.NamespaceId{userADefault}) {
		t.Fatalf("ResolveFilterNames([default, default]) after EnsureDefault = (%v, %v, %v, %v)", inc, exc, emptyMatch, err)
	}
}
