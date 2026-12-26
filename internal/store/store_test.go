package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestBuildConfigDefaults(t *testing.T) {
	cfg, err := buildConfig("postgres://user:pass@localhost:5432/notes_db")
	if err != nil {
		t.Fatalf("buildConfig returned unexpected error: %v", err)
	}
	if cfg.MaxConns != defaultMaxConns {
		t.Errorf("MaxConns = %d, want %d", cfg.MaxConns, defaultMaxConns)
	}
	if cfg.MinConns != defaultMinConns {
		t.Errorf("MinConns = %d, want %d", cfg.MinConns, defaultMinConns)
	}
	if cfg.MaxConnLifetime != defaultMaxConnLifetime {
		t.Errorf("MaxConnLifetime = %v, want %v", cfg.MaxConnLifetime, defaultMaxConnLifetime)
	}
	if cfg.MaxConnIdleTime != defaultMaxConnIdleTime {
		t.Errorf("MaxConnIdleTime = %v, want %v", cfg.MaxConnIdleTime, defaultMaxConnIdleTime)
	}
	if cfg.HealthCheckPeriod != defaultHealthCheckPeriod {
		t.Errorf("HealthCheckPeriod = %v, want %v", cfg.HealthCheckPeriod, defaultHealthCheckPeriod)
	}
}

func TestBuildConfigPreservesExplicitParams(t *testing.T) {
	tests := []struct {
		name              string
		url               string
		wantMaxConns      int32
		wantMinConns      int32
		wantMaxLifetime   time.Duration
		wantMaxIdleTime   time.Duration
		wantHealthCheck   time.Duration
	}{
		{
			name:            "explicit pool_max_conns below default",
			url:             "postgres://user:pass@localhost:5432/notes_db?pool_max_conns=4",
			wantMaxConns:    4,
			wantMinConns:    defaultMinConns,
			wantMaxLifetime: defaultMaxConnLifetime,
			wantMaxIdleTime: defaultMaxConnIdleTime,
			wantHealthCheck: defaultHealthCheckPeriod,
		},
		{
			name:            "explicit pool_max_conns above default",
			url:             "postgres://user:pass@localhost:5432/notes_db?pool_max_conns=32",
			wantMaxConns:    32,
			wantMinConns:    defaultMinConns,
			wantMaxLifetime: defaultMaxConnLifetime,
			wantMaxIdleTime: defaultMaxConnIdleTime,
			wantHealthCheck: defaultHealthCheckPeriod,
		},
		{
			name:            "pool_max_conns=1 caps default MinConns",
			url:             "postgres://user:pass@localhost:5432/notes_db?pool_max_conns=1",
			wantMaxConns:    1,
			wantMinConns:    1,
			wantMaxLifetime: defaultMaxConnLifetime,
			wantMaxIdleTime: defaultMaxConnIdleTime,
			wantHealthCheck: defaultHealthCheckPeriod,
		},
		{
			name:            "explicit zero pool_min_conns preserved",
			url:             "postgres://user:pass@localhost:5432/notes_db?pool_min_conns=0",
			wantMaxConns:    defaultMaxConns,
			wantMinConns:    0,
			wantMaxLifetime: defaultMaxConnLifetime,
			wantMaxIdleTime: defaultMaxConnIdleTime,
			wantHealthCheck: defaultHealthCheckPeriod,
		},
		{
			name:            "all pool params overridden in URL",
			url:             "postgres://user:pass@localhost:5432/notes_db?pool_max_conns=8&pool_min_conns=3&pool_max_conn_lifetime=10m&pool_max_conn_idle_time=2m&pool_health_check_period=30s",
			wantMaxConns:    8,
			wantMinConns:    3,
			wantMaxLifetime: 10 * time.Minute,
			wantMaxIdleTime: 2 * time.Minute,
			wantHealthCheck: 30 * time.Second,
		},
		{
			name:            "explicit zero durations preserved",
			url:             "postgres://user:pass@localhost:5432/notes_db?pool_max_conn_lifetime=0s&pool_max_conn_idle_time=0s",
			wantMaxConns:    defaultMaxConns,
			wantMinConns:    defaultMinConns,
			wantMaxLifetime: 0,
			wantMaxIdleTime: 0,
			wantHealthCheck: defaultHealthCheckPeriod,
		},
		{
			name:            "keyword value syntax preserved",
			url:             "user=postgres password=pass host=localhost port=5432 dbname=notes_db pool_max_conns=6 pool_min_conns=1",
			wantMaxConns:    6,
			wantMinConns:    1,
			wantMaxLifetime: defaultMaxConnLifetime,
			wantMaxIdleTime: defaultMaxConnIdleTime,
			wantHealthCheck: defaultHealthCheckPeriod,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := buildConfig(tc.url)
			if err != nil {
				t.Fatalf("buildConfig returned unexpected error: %v", err)
			}
			if cfg.MaxConns != tc.wantMaxConns {
				t.Errorf("MaxConns = %d, want %d", cfg.MaxConns, tc.wantMaxConns)
			}
			if cfg.MinConns != tc.wantMinConns {
				t.Errorf("MinConns = %d, want %d", cfg.MinConns, tc.wantMinConns)
			}
			if cfg.MaxConnLifetime != tc.wantMaxLifetime {
				t.Errorf("MaxConnLifetime = %v, want %v", cfg.MaxConnLifetime, tc.wantMaxLifetime)
			}
			if cfg.MaxConnIdleTime != tc.wantMaxIdleTime {
				t.Errorf("MaxConnIdleTime = %v, want %v", cfg.MaxConnIdleTime, tc.wantMaxIdleTime)
			}
			if cfg.HealthCheckPeriod != tc.wantHealthCheck {
				t.Errorf("HealthCheckPeriod = %v, want %v", cfg.HealthCheckPeriod, tc.wantHealthCheck)
			}
		})
	}
}

func TestBuildConfigRejectsInvalidURLs(t *testing.T) {
	invalidURLs := []string{
		"://bad-url",
		"postgres://user:pass@localhost:5432/notes_db?pool_max_conns=abc",
		"postgres://user:pass@localhost:5432/notes_db?pool_max_conns=0",
		"postgres://user:pass@localhost:5432/notes_db?pool_max_conn_lifetime=notaduration",
	}
	for _, rawURL := range invalidURLs {
		t.Run(rawURL, func(t *testing.T) {
			if _, err := buildConfig(rawURL); err == nil {
				t.Errorf("buildConfig(%q) succeeded, want error", rawURL)
			}
		})
	}

	t.Run("malformed DSN error does not leak password", func(t *testing.T) {
		const secret = "s3cr3t-p@ss-value"
		_, err := buildConfig("postgres://user:" + secret + "@localhost:notaport/notes_db")
		if err == nil {
			t.Fatal("expected error for malformed DSN, got nil")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("buildConfig error leaked password: %v", err)
		}
	})
}

func TestNilPoolSafety(t *testing.T) {
	cases := []struct {
		name string
		pool *Pool
	}{
		{name: "typed nil Pool", pool: nil},
		{name: "NewPool(nil)", pool: NewPool(nil)},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.pool.Close()
			if raw := tc.pool.Raw(); raw != nil {
				t.Errorf("Raw() = %v, want nil", raw)
			}
			if err := tc.pool.Ping(ctx); !errors.Is(err, errNilPool) {
				t.Errorf("Ping() err = %v, want %v", err, errNilPool)
			}

			called := false
			if err := tc.pool.Call(ctx, func(*pgx.Conn) error {
				called = true
				return nil
			}); !errors.Is(err, errNilPool) {
				t.Errorf("Call() err = %v, want %v", err, errNilPool)
			}
			if called {
				t.Errorf("Call() invoked query on nil pool")
			}

			got, err := CallAndReturn(ctx, tc.pool, func(*pgx.Conn) (int, error) {
				called = true
				return 42, nil
			})
			if !errors.Is(err, errNilPool) {
				t.Errorf("CallAndReturn() err = %v, want %v", err, errNilPool)
			}
			if got != 0 {
				t.Errorf("CallAndReturn() value = %d, want 0", got)
			}
			if called {
				t.Errorf("CallAndReturn() invoked query on nil pool")
			}
		})
	}
}

func TestOpenInvalidURL(t *testing.T) {
	pool, err := Open(context.Background(), "://bad-url")
	if err == nil {
		pool.Close()
		t.Fatal("Open with invalid URL succeeded, want error")
	}
	if pool != nil {
		t.Errorf("Open returned non-nil pool %v on error", pool)
	}
}

func TestOpenDoesNotDialSynchronously(t *testing.T) {
	// Port 1 on localhost is closed/unreachable; Open must still succeed because
	// pgxpool.NewWithConfig connects lazily so waitForPostgres can retry Ping.
	pool, err := Open(context.Background(), "postgres://user:pass@127.0.0.1:1/notes_db?pool_min_conns=0")
	if err != nil {
		t.Fatalf("Open returned unexpected error: %v", err)
	}
	defer pool.Close()

	if pool.Raw() == nil {
		t.Fatal("Raw() returned nil for open pool")
	}
	if wrapped := NewPool(pool.Raw()); wrapped.Raw() != pool.Raw() {
		t.Fatal("NewPool(pool.Raw()).Raw() did not return the same underlying pool")
	}
}

func TestLivePoolConcurrentCallAndReturn(t *testing.T) {
	dsn := os.Getenv("NOTES_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("NOTES_TEST_POSTGRES_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	if err := pool.Call(ctx, func(conn *pgx.Conn) error {
		return conn.Ping(ctx)
	}); err != nil {
		t.Fatalf("Call failed: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			got, err := CallAndReturn(ctx, pool, func(conn *pgx.Conn) (int, error) {
				if err := conn.Ping(ctx); err != nil {
					return 0, err
				}
				return id, nil
			})
			if err != nil {
				errs <- err
				return
			}
			if got != id {
				errs <- errors.New("unexpected value returned from CallAndReturn")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent CallAndReturn failed: %v", err)
	}
}
