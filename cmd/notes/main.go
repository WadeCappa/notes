package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/WadeCappa/authmaster/pkg/go/authmaster/v1"
	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/graph"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/mcp"
	"github.com/WadeCappa/notes/internal/namespaces"
	"github.com/WadeCappa/notes/internal/notes"
	"github.com/WadeCappa/notes/internal/snapshot"
	"github.com/WadeCappa/notes/internal/store"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	TESTING_DEFAULT_POSTGRES_URL = "postgres://postgres:pass@postgres:5432/notes_db"
	POSTGRES_URL_ENV             = "NOTES_POSTGRES_URL"
	OPERATOR_TOKEN_ENV           = "NOTES_OPERATOR_TOKEN"
	STARTUP_DB_TIMEOUT           = 60 * time.Second
	SHUTDOWN_TIMEOUT             = 10 * time.Second
)

var (
	port = flag.Int("port", 6200, "The server port")
	// Empty rather than defaulted, so that resolvePostgresUrl can tell "not
	// given" from "given deliberately" and fall back to the environment.
	postgresUrl = flag.String("postgresUrl", "", fmt.Sprintf("the connection URL to our postgres instance; defaults to $%s", POSTGRES_URL_ENV))

	authHostname         = flag.String("auth-hostname", "authmaster:50051", "The hostname for the auth server")
	authConnectionSecure = flag.Bool("auth-conn-secure", false, "Set this flag if the connection to the auth host is through TLS")
	authCacheTTL         = flag.Duration("auth-cache-ttl", auth.DefaultCacheTTL, "how long successful authmaster validations are cached; 0 disables caching")

	// The operator token is a different kind of credential from a user's: it
	// authorizes acting on the whole store, which is nobody's personal memory.
	operatorTokenFile = flag.String("operator-token-file", "", fmt.Sprintf("file holding the token the snapshot routes require; overridden by $%s. Without one those routes are not served at all", OPERATOR_TOKEN_ENV))

	tlsCertFile = flag.String("tls-cert-file", "", "PEM certificate chain; serves HTTPS when set with --tls-key-file")
	tlsKeyFile  = flag.String("tls-key-file", "", "PEM private key; serves HTTPS when set with --tls-cert-file")

	snapshotDir      = flag.String("snapshot-dir", "/var/lib/notes/snapshots", "directory snapshots are written to")
	snapshotInterval = flag.Duration("snapshot-interval", 6*time.Hour, "how often to snapshot; 0 disables scheduled snapshots")
	snapshotRetain   = flag.Int("snapshot-retain", 28, "how many snapshots to keep on disk; 0 keeps all")

	restorePath    = flag.String("restore", "", "restore this snapshot file and exit instead of serving")
	restoreReplace = flag.Bool("restore-replace", false, "allow --restore to overwrite a non-empty store")
)

func main() {
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.LUTC)

	// Resolved into the flag so every call site below keeps reading one value.
	*postgresUrl = resolvePostgresUrl()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := store.Open(ctx, *postgresUrl)
	if err != nil {
		log.Fatalf("opening postgres pool: %v", err)
	}
	defer pool.Close()

	if *restorePath != "" {
		if err := runRestore(ctx, pool); err != nil {
			log.Fatalf("restore failed: %v", err)
		}
		return
	}

	operatorToken, err := resolveOperatorToken()
	if err != nil {
		log.Fatalf("resolving operator token: %v", err)
	}

	if err := waitForPostgres(ctx, pool); err != nil {
		log.Fatalf("waiting for postgres: %v", err)
	}

	if *authCacheTTL < 0 {
		log.Fatalf("invalid --auth-cache-ttl %s: must be non-negative", *authCacheTTL)
	}

	if err := withConnection(*authHostname, *authConnectionSecure, func(ac authmaster.AuthmasterClient) error {
		authenticator, err := buildAuthenticator(ac, *authCacheTTL)
		if err != nil {
			return err
		}
		return serveApi(ctx, pool, authenticator, operatorToken)
	}); err != nil {
		log.Fatalf("failed to connect to auth server: %v", err)
	}
}

func buildAuthenticator(client authmaster.AuthmasterClient, ttl time.Duration) (*auth.Auth, error) {
	if ttl < 0 {
		return nil, fmt.Errorf("auth cache TTL must be non-negative, got %s", ttl)
	}
	return auth.NewAuthWithCache(client, ttl, auth.DefaultCacheMaxEntries), nil
}

func buildHandler(pool *store.Pool, authenticator httpx.Authenticator, snapshotter *snapshot.Snapshotter, operatorToken string) http.Handler {
	// Everything under /v1 and /mcp is scoped to the user authmaster resolves
	// from the token. /healthz is left open so a load balancer or compose
	// healthcheck doesn't need a credential.
	api := http.NewServeMux()
	namespaceData := namespaces.NewNamespaceData(pool)
	noteData := notes.NewNoteData(pool)
	edgeData := graph.NewEdgeData(pool)
	namespaces.Routes(api, namespaceData)
	notes.Routes(api, noteData, namespaceData)
	graph.Routes(api, edgeData, noteData)
	mcp.Routes(api, mcp.NewAdapter(noteData, namespaceData, edgeData))

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", health(pool))
	root.Handle("/", httpx.RequireUser(authenticator, api))

	// Snapshots cover every tenant at once, so they hang off the operator
	// token instead. With no operator token configured the routes are simply
	// absent — an unreachable backup is better than one any user can trigger.
	if operatorToken != "" {
		operator := http.NewServeMux()
		snapshot.Routes(operator, snapshotter)
		root.Handle("/v1/snapshots", httpx.RequireOperatorToken(operatorToken, operator))
	} else {
		log.Printf("no operator token configured; the /v1/snapshots routes are disabled")
	}

	return httpx.LogRequests(httpx.Compress(root))
}

func serveApi(ctx context.Context, pool *store.Pool, authenticator *auth.Auth, operatorToken string) error {
	snapshotter := snapshot.NewSnapshotter(pool, *snapshotDir, *snapshotRetain)

	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", *port),
		Handler:           buildHandler(pool, authenticator, snapshotter, operatorToken),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	if *snapshotInterval > 0 {
		go snapshotter.Run(ctx, *snapshotInterval)
	} else {
		log.Printf("scheduled snapshots disabled")
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serve(server)
	}()
	log.Printf("server listening on %s", server.Addr)

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		log.Printf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), SHUTDOWN_TIMEOUT)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}
	return nil
}

// withConnection holds the authmaster connection open for as long as the server
// runs, so resolving a caller costs one round trip rather than a fresh dial.
func withConnection(hostname string, secure bool, consumer func(authmaster.AuthmasterClient) error) error {
	var creds credentials.TransportCredentials
	if secure {
		creds = credentials.NewTLS(&tls.Config{})
	} else {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(hostname, grpc.WithTransportCredentials(creds))
	if err != nil {
		return fmt.Errorf("connecting to grpc server: %w", err)
	}
	defer conn.Close()
	if err := consumer(authmaster.NewAuthmasterClient(conn)); err != nil {
		return fmt.Errorf("consuming client: %w", err)
	}
	return nil
}

func serve(server *http.Server) error {
	if *tlsCertFile != "" && *tlsKeyFile != "" {
		if err := server.ListenAndServeTLS(*tlsCertFile, *tlsKeyFile); err != http.ErrServerClosed {
			return err
		}
		return nil
	}
	if *tlsCertFile != "" || *tlsKeyFile != "" {
		return fmt.Errorf("--tls-cert-file and --tls-key-file must be given together")
	}
	// Plain HTTP is the right default behind a terminating proxy or a
	// WireGuard-only interface; TLS here is for talking straight to the service.
	log.Printf("serving plain HTTP; expose this only on a trusted network")
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// resolvePostgresUrl prefers an explicit flag, then the environment, then the
// bundled-stack default.
//
// The environment matters more than it looks here: `docker compose run notes
// --restore ...` REPLACES the command list from compose.yaml, so a URL passed
// there as a flag silently disappears for exactly the one-shot invocations that
// need it most, and the service then tries the default host instead. An env var
// survives that.
func resolvePostgresUrl() string {
	if *postgresUrl != "" {
		return *postgresUrl
	}
	if url := strings.TrimSpace(os.Getenv(POSTGRES_URL_ENV)); url != "" {
		return url
	}
	return TESTING_DEFAULT_POSTGRES_URL
}

// resolveOperatorToken prefers the environment so the token need never be
// written to disk. Unlike user credentials it is optional: a deployment that
// never calls the snapshot routes by hand can leave it unset and keep the
// scheduled snapshots, which need no HTTP credential at all.
func resolveOperatorToken() (string, error) {
	if token := strings.TrimSpace(os.Getenv(OPERATOR_TOKEN_ENV)); token != "" {
		return token, nil
	}
	if *operatorTokenFile == "" {
		return "", nil
	}
	contents, err := os.ReadFile(*operatorTokenFile)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", *operatorTokenFile, err)
	}
	token := strings.TrimSpace(string(contents))
	if token == "" {
		return "", fmt.Errorf("%s is empty", *operatorTokenFile)
	}
	return token, nil
}

// waitForPostgres blocks until the database answers, so that starting
// alongside its own Postgres doesn't need an external wait-for script.
func waitForPostgres(ctx context.Context, pool *store.Pool) error {
	deadline := time.Now().Add(STARTUP_DB_TIMEOUT)
	for attempt := 1; ; attempt++ {
		err := pool.Ping(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("postgres not reachable after %s: %w", STARTUP_DB_TIMEOUT, err)
		}
		log.Printf("postgres not ready (attempt %d), retrying: %v", attempt, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func health(pool *store.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			log.Printf("health check: %v", err)
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "postgres unreachable"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

func runRestore(ctx context.Context, pool *store.Pool) error {
	if err := waitForPostgres(ctx, pool); err != nil {
		return err
	}
	report, err := snapshot.Restore(ctx, pool, *restorePath, *restoreReplace)
	if err != nil {
		return err
	}
	log.Printf(
		"restored %d namespaces, %d notes, %d edges, %d addendums from a snapshot taken %s",
		report.Counts.Namespaces,
		report.Counts.Notes,
		report.Counts.Edges,
		report.Counts.Addendums,
		report.Manifest.CreatedTime.Format(time.RFC3339),
	)
	return nil
}
