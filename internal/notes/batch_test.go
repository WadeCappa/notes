package notes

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
	"github.com/WadeCappa/notes/internal/namespaces"
	"github.com/WadeCappa/notes/internal/store"
)

func testUserPair(t *testing.T) (auth.UserId, auth.UserId) {
	t.Helper()
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("reading random test user id: %v", err)
	}
	base := auth.UserId(9_000_000_000_000 + (binary.LittleEndian.Uint64(buf[:]) % 1_000_000_000_000)*2)
	return base, base + 1
}

func makeSequentialIds(count int) []model.NoteId {
	ids := make([]model.NoteId, count)
	for i := range count {
		ids[i] = model.NoteId(i + 1)
	}
	return ids
}

func TestNormalizeBatchNoteIds(t *testing.T) {
	hundred := makeSequentialIds(MaxBatchNotes)
	hundredAndOne := makeSequentialIds(MaxBatchNotes + 1)
	hundredAndOneDupes := make([]model.NoteId, MaxBatchNotes+1)
	for i := range hundredAndOneDupes {
		hundredAndOneDupes[i] = 101
	}

	cases := []struct {
		name       string
		ids        []model.NoteId
		want       []model.NoteId
		wantStatus int
	}{
		{
			name:       "nil slice rejected",
			ids:        nil,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty slice rejected",
			ids:        []model.NoteId{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "over limit rejected",
			ids:        hundredAndOne,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "over limit of duplicates still rejected before dedup",
			ids:        hundredAndOneDupes,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "single zero id rejected",
			ids:        []model.NoteId{0},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "zero id mixed with valid ids rejected",
			ids:        []model.NoteId{101, 0, 102},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "exactly max allowed",
			ids:  hundred,
			want: hundred,
		},
		{
			name: "deduplicates preserving first-seen order",
			ids:  []model.NoteId{105, 101, 105, 102, 101, 103},
			want: []model.NoteId{105, 101, 102, 103},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeBatchNoteIds(tc.ids)
			if tc.wantStatus != 0 {
				var apiErr *httpx.Error
				if !errors.As(err, &apiErr) {
					t.Fatalf("err = %v, want *httpx.Error", err)
				}
				if apiErr.Status != tc.wantStatus {
					t.Fatalf("status = %d, want %d", apiErr.Status, tc.wantStatus)
				}
				if apiErr.Hint == "" {
					t.Fatalf("expected non-empty hint on error %v", apiErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBatchNotesRouteValidation(t *testing.T) {
	mux := http.NewServeMux()
	Routes(mux, nil, nil)

	overLimitJSON, err := json.Marshal(batchNotesRequest{NoteIds: makeSequentialIds(MaxBatchNotes + 1)})
	if err != nil {
		t.Fatalf("marshaling over-limit request: %v", err)
	}

	cases := []struct {
		name       string
		withUser   bool
		body       string
		wantStatus int
		wantHint   bool
	}{
		{
			name:       "missing user context fails closed",
			withUser:   false,
			body:       `{"note_ids":[101]}`,
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "malformed JSON",
			withUser:   true,
			body:       `{invalid`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown field rejected",
			withUser:   true,
			body:       `{"note_ids":[101],"include_archived":true}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "negative note id rejected",
			withUser:   true,
			body:       `{"note_ids":[-1]}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "missing note_ids rejected",
			withUser:   true,
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantHint:   true,
		},
		{
			name:       "empty note_ids rejected",
			withUser:   true,
			body:       `{"note_ids":[]}`,
			wantStatus: http.StatusBadRequest,
			wantHint:   true,
		},
		{
			name:       "zero note id rejected",
			withUser:   true,
			body:       `{"note_ids":[101,0,102]}`,
			wantStatus: http.StatusBadRequest,
			wantHint:   true,
		},
		{
			name:       "over limit rejected",
			withUser:   true,
			body:       string(overLimitJSON),
			wantStatus: http.StatusBadRequest,
			wantHint:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/notes/batch", strings.NewReader(tc.body))
			if tc.withUser {
				req = req.WithContext(auth.NewContext(req.Context(), 77))
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantHint {
				var errResp struct {
					Error string `json:"error"`
					Hint  string `json:"hint"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
					t.Fatalf("unmarshaling error response: %v", err)
				}
				if errResp.Hint == "" {
					t.Fatalf("expected non-empty hint, got body=%s", rec.Body.String())
				}
			}
		})
	}
}

func TestLiveBatchNotes(t *testing.T) {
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

	nsDB := namespaces.NewNamespaceData(pool)
	noteDB := NewNoteData(pool)
	mux := http.NewServeMux()
	Routes(mux, noteDB, nsDB)

	nsA, err := nsDB.EnsureDefault(ctx, userA)
	if err != nil {
		t.Fatalf("EnsureDefault(userA): %v", err)
	}
	nsB, err := nsDB.EnsureDefault(ctx, userB)
	if err != nil {
		t.Fatalf("EnsureDefault(userB): %v", err)
	}

	n1, err := noteDB.CreateNote(ctx, userA, nsA, "first note", "body 1", []string{"alpha"}, "test")
	if err != nil {
		t.Fatalf("CreateNote(n1): %v", err)
	}
	n2, err := noteDB.CreateNote(ctx, userA, nsA, "second note", "body 2", []string{"beta"}, "test")
	if err != nil {
		t.Fatalf("CreateNote(n2): %v", err)
	}
	if _, err := noteDB.AddAddendum(ctx, userA, n2, "addendum 1"); err != nil {
		t.Fatalf("AddAddendum 1: %v", err)
	}
	if _, err := noteDB.AddAddendum(ctx, userA, n2, "addendum 2"); err != nil {
		t.Fatalf("AddAddendum 2: %v", err)
	}
	n3, err := noteDB.CreateNote(ctx, userA, nsA, "archived note", "body 3", nil, "test")
	if err != nil {
		t.Fatalf("CreateNote(n3): %v", err)
	}
	if _, err := noteDB.SetArchived(ctx, userA, n3, true); err != nil {
		t.Fatalf("SetArchived(n3): %v", err)
	}
	nb, err := noteDB.CreateNote(ctx, userB, nsB, "other tenant note", "secret", nil, "test")
	if err != nil {
		t.Fatalf("CreateNote(nb): %v", err)
	}

	postBatch := func(userId auth.UserId, ids []model.NoteId) *httptest.ResponseRecorder {
		t.Helper()
		payload, err := json.Marshal(batchNotesRequest{NoteIds: ids})
		if err != nil {
			t.Fatalf("marshaling batch request: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/notes/batch", strings.NewReader(string(payload)))
		req = req.WithContext(auth.NewContext(ctx, userId))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Out-of-order, duplicated, archived, missing, and other-tenant IDs.
	const missingID model.NoteId = 999_999_999_999
	rec := postBatch(userA, []model.NoteId{n3, n1, nb, missingID, n2, n1})
	if rec.Code != http.StatusOK {
		t.Fatalf("batch status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp batchNotesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshaling batch response: %v", err)
	}
	gotIDs := make([]model.NoteId, len(resp.Notes))
	for i, note := range resp.Notes {
		gotIDs[i] = note.NoteId
	}
	wantIDs := []model.NoteId{n3, n1, n2}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("returned note IDs = %v, want %v", gotIDs, wantIDs)
	}
	if !resp.Notes[0].Archived {
		t.Fatalf("expected archived note %d to have archived=true", n3)
	}
	if resp.Notes[1].Addendums == nil || len(resp.Notes[1].Addendums) != 0 {
		t.Fatalf("expected empty non-nil addendums on note %d, got %#v", n1, resp.Notes[1].Addendums)
	}
	if len(resp.Notes[2].Addendums) != 2 ||
		resp.Notes[2].Addendums[0].Content != "addendum 1" ||
		resp.Notes[2].Addendums[1].Content != "addendum 2" {
		t.Fatalf("unexpected addendums on note %d: %+v", n2, resp.Notes[2].Addendums)
	}

	// Only missing / other-tenant IDs returns {"notes":[]}.
	rec = postBatch(userA, []model.NoteId{nb, missingID})
	if rec.Code != http.StatusOK {
		t.Fatalf("empty batch status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"notes":[]`) {
		t.Fatalf("expected non-nil empty notes array, got %s", rec.Body.String())
	}
}
