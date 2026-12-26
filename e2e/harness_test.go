//go:build e2e

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/WadeCappa/notes/internal/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	userAToken    = "tok-user-a"
	userBToken    = "tok-user-b"
	userAID       = int64(1001)
	userBID       = int64(2002)
	operatorToken = "op-e2e-secret"
)

var (
	notesBinaryPath string
	notesBinaryDir  string
)

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "notes-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "creating temp dir for notes binary: %v\n", err)
		os.Exit(1)
	}
	binPath := filepath.Join(tmpDir, "notes")
	cmd := exec.Command("go", "build", "-mod=vendor", "-o", binPath, "../cmd/notes")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building ./cmd/notes: %v\n%s\n", err, string(out))
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}
	notesBinaryDir = tmpDir
	notesBinaryPath = binPath

	code := m.Run()
	_ = os.RemoveAll(notesBinaryDir)
	os.Exit(code)
}

func requireE2EEnv(t *testing.T) (postgresURL, adminURL, migrationURL string) {
	t.Helper()
	postgresURL = os.Getenv("NOTES_E2E_POSTGRES_URL")
	adminURL = os.Getenv("NOTES_E2E_ADMIN_URL")
	migrationURL = os.Getenv("NOTES_E2E_MIGRATION_URL")
	if postgresURL == "" {
		t.Skip("NOTES_E2E_POSTGRES_URL not set; run ./e2e/run.sh")
	}
	if adminURL == "" {
		t.Fatal("NOTES_E2E_ADMIN_URL must be set when NOTES_E2E_POSTGRES_URL is set")
	}
	return postgresURL, adminURL, migrationURL
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type serverOptions struct {
	postgresURL   string
	authAddr      string
	snapshotDir   string
	operatorToken string
	authCacheTTL  string
}

type testServer struct {
	baseURL     string
	snapshotDir string
	client      *http.Client
	logs        *syncBuffer
	cmd         *exec.Cmd
	exited      chan error
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocating free port: %v", err)
	}
	defer lis.Close()
	return lis.Addr().(*net.TCPAddr).Port
}

func startNotesServer(t *testing.T, opts serverOptions) *testServer {
	t.Helper()
	port := pickFreePort(t)
	snapDir := opts.snapshotDir
	if snapDir == "" {
		snapDir = t.TempDir()
	}

	args := []string{
		fmt.Sprintf("--port=%d", port),
		"--auth-hostname=" + opts.authAddr,
		"--snapshot-dir=" + snapDir,
		"--snapshot-interval=0",
	}
	if opts.authCacheTTL != "" {
		args = append(args, "--auth-cache-ttl="+opts.authCacheTTL)
	}

	cmd := exec.Command(notesBinaryPath, args...)
	env := os.Environ()
	filtered := make([]string, 0, len(env)+2)
	for _, entry := range env {
		if !strings.HasPrefix(entry, "NOTES_OPERATOR_TOKEN=") && !strings.HasPrefix(entry, "NOTES_POSTGRES_URL=") {
			filtered = append(filtered, entry)
		}
	}
	if opts.postgresURL != "" {
		filtered = append(filtered, "NOTES_POSTGRES_URL="+opts.postgresURL)
	}
	if opts.operatorToken != "" {
		filtered = append(filtered, "NOTES_OPERATOR_TOKEN="+opts.operatorToken)
	}
	cmd.Env = filtered

	logs := &syncBuffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs

	if err := cmd.Start(); err != nil {
		t.Fatalf("starting notes binary: %v", err)
	}

	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()

	ts := &testServer{
		baseURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
		snapshotDir: snapDir,
		client: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DisableCompression: true,
			},
		},
		logs:   logs,
		cmd:    cmd,
		exited: exited,
	}

	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			t.Logf("notes server logs (%s):\n%s", ts.baseURL, logs.String())
		}
		ts.client.CloseIdleConnections()
	})

	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-exited:
			t.Fatalf("notes server exited early (%v)\nlogs:\n%s", err, logs.String())
		default:
		}
		req, err := http.NewRequest(http.MethodGet, ts.baseURL+"/healthz", nil)
		if err != nil {
			t.Fatalf("creating healthz request: %v", err)
		}
		resp, err := ts.client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return ts
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("notes server did not become healthy at %s within 15s\nlogs:\n%s", ts.baseURL, logs.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (s *testServer) doRaw(t *testing.T, method, path, token string, body []byte, acceptEncoding string) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, s.baseURL+path, bodyReader)
	if err != nil {
		t.Fatalf("building %s %s request: %v", method, path, err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("reading %s %s body: %v", method, path, err)
	}
	return resp, raw
}

func (s *testServer) doJSON(t *testing.T, method, path, token string, payload any) (*http.Response, []byte) {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshaling request payload for %s %s: %v", method, path, err)
		}
	}
	return s.doRaw(t, method, path, token, body, "")
}

func (s *testServer) createNamespace(t *testing.T, token, name, desc string) model.NamespaceId {
	t.Helper()
	resp, raw := s.doJSON(t, http.MethodPost, "/v1/namespaces", token, map[string]string{
		"name":        name,
		"description": desc,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/namespaces(%q): status=%d body=%s", name, resp.StatusCode, string(raw))
	}
	var out struct {
		NamespaceId model.NamespaceId `json:"namespace_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decoding create namespace response: %v", err)
	}
	return out.NamespaceId
}

func (s *testServer) createNote(t *testing.T, token, namespace, title, body string, tags []string, source string) model.NoteId {
	t.Helper()
	payload := map[string]any{
		"namespace": namespace,
		"title":     title,
		"body":      body,
		"source":    source,
	}
	if tags != nil {
		payload["tags"] = tags
	}
	resp, raw := s.doJSON(t, http.MethodPost, "/v1/notes", token, payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/notes(%q): status=%d body=%s", title, resp.StatusCode, string(raw))
	}
	var out struct {
		NoteId model.NoteId `json:"note_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decoding create note response: %v", err)
	}
	return out.NoteId
}

func (s *testServer) linkNotes(t *testing.T, token string, from, to model.NoteId, relation string) {
	t.Helper()
	resp, raw := s.doJSON(t, http.MethodPost, "/v1/edges", token, map[string]any{
		"from":     from,
		"to":       to,
		"relation": relation,
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /v1/edges(%d->%d %s): status=%d body=%s", from, to, relation, resp.StatusCode, string(raw))
	}
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type mcpToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (s *testServer) mcpCall(t *testing.T, token string, id int, method string, params any) (*http.Response, rpcEnvelope) {
	t.Helper()
	reqBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		reqBody["params"] = params
	}
	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("marshaling MCP request %s: %v", method, err)
	}
	resp, rawResp := s.doRaw(t, http.MethodPost, "/mcp", token, rawReq, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp %s: status=%d body=%s", method, resp.StatusCode, string(rawResp))
	}
	var env rpcEnvelope
	if err := json.Unmarshal(rawResp, &env); err != nil {
		t.Fatalf("decoding MCP response for %s (%s): %v", method, string(rawResp), err)
	}
	return resp, env
}

func (s *testServer) mcpCallTool(t *testing.T, token string, id int, name string, args map[string]any) mcpToolResult {
	t.Helper()
	params := map[string]any{
		"name": name,
	}
	if args != nil {
		params["arguments"] = args
	}
	_, env := s.mcpCall(t, token, id, "tools/call", params)
	if env.Error != nil {
		t.Fatalf("MCP tool %s returned unexpected JSON-RPC error: %+v", name, env.Error)
	}
	var result mcpToolResult
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("decoding MCP tool %s result (%s): %v", name, string(env.Result), err)
	}
	return result
}

func gunzipBytes(t *testing.T, compressed []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("reading gzip body: %v", err)
	}
	return out
}

func openDB(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("pgxpool.Ping: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func createFreshDB(t *testing.T, adminURL, prefix string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adminConn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connecting to admin postgres: %v", err)
	}
	defer adminConn.Close(ctx)

	dbName := fmt.Sprintf("notes_e2e_%s_%d", prefix, time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		t.Fatalf("creating database %s: %v", dbName, err)
	}

	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parsing admin URL: %v", err)
	}
	u.Path = "/" + dbName
	dbURL := u.String()

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		c, err := pgx.Connect(cleanupCtx, adminURL)
		if err != nil {
			t.Errorf("connecting to admin postgres for cleanup of %s: %v", dbName, err)
			return
		}
		defer c.Close(cleanupCtx)
		_, _ = c.Exec(cleanupCtx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName)
		if _, err := c.Exec(cleanupCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()); err != nil {
			t.Errorf("dropping database %s: %v", dbName, err)
		}
	})
	return dbURL
}

func applySQLFile(t *testing.T, dsn, path string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading SQL file %s: %v", path, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connecting to apply %s: %v", path, err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, string(content)); err != nil {
		t.Fatalf("executing SQL file %s: %v", path, err)
	}
}

func loadSearchNotesSQL(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "internal", "notes", "search.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != "searchNotes" {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("searchNotes const is not a string literal")
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquoting searchNotes: %v", err)
				}
				return val
			}
		}
	}
	t.Fatalf("const searchNotes not found in %s", path)
	return ""
}
