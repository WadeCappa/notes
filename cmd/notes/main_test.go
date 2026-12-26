package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WadeCappa/authmaster/pkg/go/authmaster/v1"
	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/snapshot"
	"google.golang.org/grpc"
)

type stubAuthenticator struct {
	tokens map[string]auth.UserId
}

func (a stubAuthenticator) GetUserId(_ context.Context, header string) (auth.UserId, error) {
	if id, ok := a.tokens[auth.TrimBearer(header)]; ok {
		return id, nil
	}
	return 0, auth.ErrBadToken
}

func TestBuildHandlerWiring(t *testing.T) {
	authenticator := stubAuthenticator{tokens: map[string]auth.UserId{"user-tok": 123}}
	snapshotter := snapshot.NewSnapshotter(nil, t.TempDir(), 5)
	handler := buildHandler(nil, authenticator, snapshotter, "op-tok")

	t.Run("healthz is open without auth", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 with nil pool (body=%s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "postgres unreachable") {
			t.Fatalf("unexpected body: %s", rec.Body.String())
		}
	})

	t.Run("mcp and v1 routes require user auth", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
			{http.MethodGet, "/mcp", ""},
			{http.MethodGet, "/v1/relations", ""},
			{http.MethodPost, "/v1/notes/batch", `{"note_ids":[1]}`},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s without auth: status = %d, want 401", tc.method, tc.path, rec.Code)
			}
		}
	})

	t.Run("authenticated GET /mcp returns 405 with Allow POST, DELETE", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer user-tok")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405 (body=%s)", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Allow"); got != "POST, DELETE" {
			t.Fatalf("Allow = %q, want %q", got, "POST, DELETE")
		}
	})

	t.Run("large response is gzip compressed when accepted", func(t *testing.T) {
		var logs bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(origOut) })

		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer user-tok")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
		}
		gz, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer gz.Close()
		plain, err := io.ReadAll(gz)
		if err != nil {
			t.Fatalf("reading gzip body: %v", err)
		}
		var resp struct {
			Result struct {
				Tools []json.RawMessage `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(plain, &resp); err != nil {
			t.Fatalf("unmarshaling decoded response: %v", err)
		}
		if len(resp.Result.Tools) != 14 {
			t.Fatalf("got %d tools, want 14", len(resp.Result.Tools))
		}
		if !strings.Contains(logs.String(), "POST /mcp 200 ") {
			t.Fatalf("expected LogRequests to capture 200 on compressed response, got logs=%q", logs.String())
		}

		// Also verify LogRequests captures error status codes (e.g. 405).
		logs.Reset()
		errReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		errReq.Header.Set("Authorization", "Bearer user-tok")
		errRec := httptest.NewRecorder()
		handler.ServeHTTP(errRec, errReq)
		if errRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET /mcp status = %d, want 405", errRec.Code)
		}
		if !strings.Contains(logs.String(), "GET /mcp 405 ") {
			t.Fatalf("expected LogRequests to capture 405 on error response, got logs=%q", logs.String())
		}
	})

	t.Run("operator token gates /v1/snapshots", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			header string
			want   int
		}{
			{"missing", "", http.StatusUnauthorized},
			{"user token rejected", "Bearer user-tok", http.StatusUnauthorized},
			{"operator token allowed", "Bearer op-tok", http.StatusOK},
		} {
			req := httptest.NewRequest(http.MethodGet, "/v1/snapshots", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
			}
		}

		noOpHandler := buildHandler(nil, authenticator, snapshotter, "")
		req := httptest.NewRequest(http.MethodGet, "/v1/snapshots", nil)
		req.Header.Set("Authorization", "Bearer user-tok")
		rec := httptest.NewRecorder()
		noOpHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("disabled snapshots with user token: status = %d, want 404", rec.Code)
		}
	})
}

type fakeAuthmasterClient struct {
	authmaster.AuthmasterClient
	calls atomic.Int64
}

func (f *fakeAuthmasterClient) TestAuth(_ context.Context, _ *authmaster.TestAuthRequest, _ ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
	f.calls.Add(1)
	return &authmaster.TestAuthResponse{UserId: 777}, nil
}

func TestBuildAuthenticator(t *testing.T) {
	t.Run("negative TTL is rejected", func(t *testing.T) {
		if _, err := buildAuthenticator(&fakeAuthmasterClient{}, -time.Second); err == nil {
			t.Fatal("expected error for negative TTL, got nil")
		}
	})

	t.Run("positive TTL caches successful validations", func(t *testing.T) {
		client := &fakeAuthmasterClient{}
		a, err := buildAuthenticator(client, auth.DefaultCacheTTL)
		if err != nil {
			t.Fatalf("buildAuthenticator: %v", err)
		}
		for range 2 {
			id, err := a.GetUserId(context.Background(), "Bearer tok-a")
			if err != nil || id != 777 {
				t.Fatalf("GetUserId = (%d, %v), want (777, nil)", id, err)
			}
		}
		if got := client.calls.Load(); got != 1 {
			t.Fatalf("TestAuth calls = %d, want 1", got)
		}
	})

	t.Run("zero TTL disables caching", func(t *testing.T) {
		client := &fakeAuthmasterClient{}
		a, err := buildAuthenticator(client, 0)
		if err != nil {
			t.Fatalf("buildAuthenticator: %v", err)
		}
		for range 2 {
			id, err := a.GetUserId(context.Background(), "Bearer tok-a")
			if err != nil || id != 777 {
				t.Fatalf("GetUserId = (%d, %v), want (777, nil)", id, err)
			}
		}
		if got := client.calls.Load(); got != 2 {
			t.Fatalf("TestAuth calls = %d, want 2", got)
		}
	})

	t.Run("short TTL expires entries", func(t *testing.T) {
		client := &fakeAuthmasterClient{}
		a, err := buildAuthenticator(client, 20*time.Millisecond)
		if err != nil {
			t.Fatalf("buildAuthenticator: %v", err)
		}
		if _, err := a.GetUserId(context.Background(), "Bearer tok-short"); err != nil {
			t.Fatalf("first GetUserId: %v", err)
		}
		time.Sleep(35 * time.Millisecond)
		if _, err := a.GetUserId(context.Background(), "Bearer tok-short"); err != nil {
			t.Fatalf("second GetUserId: %v", err)
		}
		if got := client.calls.Load(); got != 2 {
			t.Fatalf("TestAuth calls = %d, want 2", got)
		}
	})
}

func TestResolvePostgresUrlRequiresConfig(t *testing.T) {
	origFlag := *postgresUrl
	t.Cleanup(func() { *postgresUrl = origFlag })

	*postgresUrl = ""
	t.Setenv(POSTGRES_URL_ENV, "")
	if _, err := resolvePostgresUrl(); err == nil {
		t.Fatal("expected error when both --postgresUrl and NOTES_POSTGRES_URL are unset")
	}

	t.Setenv(POSTGRES_URL_ENV, "postgres://user:secret@localhost:5432/notes")
	got, err := resolvePostgresUrl()
	if err != nil || got != "postgres://user:secret@localhost:5432/notes" {
		t.Fatalf("resolvePostgresUrl() from env = (%q, %v)", got, err)
	}

	*postgresUrl = "postgres://flag@localhost:5432/notes"
	got, err = resolvePostgresUrl()
	if err != nil || got != "postgres://flag@localhost:5432/notes" {
		t.Fatalf("resolvePostgresUrl() from flag = (%q, %v)", got, err)
	}
}
