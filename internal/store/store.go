package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultMaxConns          int32 = 16
	defaultMinConns          int32 = 2
	defaultMaxConnLifetime         = 30 * time.Minute
	defaultMaxConnIdleTime         = 5 * time.Minute
	defaultHealthCheckPeriod       = 1 * time.Minute
)

var errNilPool = errors.New("postgres pool is not initialized")

// Pool wraps a shared pgxpool.Pool so data layers acquire and release pooled
// connections instead of opening a TCP connection per query.
type Pool struct {
	pool *pgxpool.Pool
}

func sanitizeParseErr(err error) error {
	var pce *pgconn.ParseConfigError
	if errors.As(err, &pce) {
		if inner := pce.Unwrap(); inner != nil {
			return fmt.Errorf("invalid connection string: %w", inner)
		}
		return errors.New("invalid connection string")
	}
	return err
}

// buildConfig parses postgresUrl with pgxpool.ParseConfig and applies service
// defaults only for pool settings not explicitly provided in postgresUrl.
func buildConfig(postgresUrl string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(postgresUrl)
	if err != nil {
		return nil, fmt.Errorf("parsing postgres url: %w", sanitizeParseErr(err))
	}
	// pgxpool.ParseConfig removes pool_* keys from RuntimeParams, so re-parse
	// with pgx.ParseConfig to distinguish explicit settings (including zero)
	// from pgxpool's built-in defaults.
	raw, err := pgx.ParseConfig(postgresUrl)
	if err != nil {
		return nil, fmt.Errorf("parsing postgres url params: %w", sanitizeParseErr(err))
	}
	params := raw.RuntimeParams
	if _, ok := params["pool_max_conns"]; !ok {
		cfg.MaxConns = defaultMaxConns
	}
	if _, ok := params["pool_min_conns"]; !ok {
		cfg.MinConns = min(defaultMinConns, cfg.MaxConns)
	}
	if _, ok := params["pool_max_conn_lifetime"]; !ok {
		cfg.MaxConnLifetime = defaultMaxConnLifetime
	}
	if _, ok := params["pool_max_conn_idle_time"]; !ok {
		cfg.MaxConnIdleTime = defaultMaxConnIdleTime
	}
	if _, ok := params["pool_health_check_period"]; !ok {
		cfg.HealthCheckPeriod = defaultHealthCheckPeriod
	}
	return cfg, nil
}

// Open constructs a shared connection pool without dialing synchronously, so
// callers can start up while Postgres is still booting and retry Ping.
func Open(ctx context.Context, postgresUrl string) (*Pool, error) {
	cfg, err := buildConfig(postgresUrl)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("creating postgres pool: %w", err)
	}
	return &Pool{pool: pool}, nil
}

// NewPool wraps an existing pgxpool.Pool.
func NewPool(raw *pgxpool.Pool) *Pool {
	return &Pool{pool: raw}
}

// Close closes all connections in the pool. Calling Close on a nil Pool is a
// no-op.
func (p *Pool) Close() {
	if p == nil || p.pool == nil {
		return
	}
	p.pool.Close()
}

// Ping acquires a connection from the pool and verifies it responds.
func (p *Pool) Ping(ctx context.Context) error {
	if p == nil || p.pool == nil {
		return errNilPool
	}
	return p.pool.Ping(ctx)
}

// Raw returns the underlying pgxpool.Pool, or nil if p is nil.
func (p *Pool) Raw() *pgxpool.Pool {
	if p == nil {
		return nil
	}
	return p.pool
}

// Call acquires a pooled connection, invokes query, and releases the connection
// back to the pool.
func (p *Pool) Call(
	ctx context.Context,
	query func(*pgx.Conn) error,
) error {
	if p == nil || p.pool == nil {
		return errNilPool
	}
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring postgres connection: %w", err)
	}
	defer conn.Release()

	if err := query(conn.Conn()); err != nil {
		return fmt.Errorf("querying postgres: %w", err)
	}
	return nil
}

// CallAndReturn acquires a pooled connection, invokes query, releases the
// connection back to the pool, and returns query's result.
func CallAndReturn[T any](
	ctx context.Context,
	p *Pool,
	query func(*pgx.Conn) (T, error),
) (T, error) {
	var nilVal T
	if p == nil || p.pool == nil {
		return nilVal, errNilPool
	}
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return nilVal, fmt.Errorf("acquiring postgres connection: %w", err)
	}
	defer conn.Release()

	res, err := query(conn.Conn())
	if err != nil {
		return nilVal, fmt.Errorf("querying postgres: %w", err)
	}
	return res, nil
}
