package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WadeCappa/authmaster/pkg/go/authmaster/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeAuthmasterClient struct {
	authmaster.AuthmasterClient
	testAuthFn func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error)
	calls      atomic.Int64

	mu         sync.Mutex
	lastTokens []string
}

func (f *fakeAuthmasterClient) TestAuth(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
	f.calls.Add(1)
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		vals := md.Get("authorization")
		if len(vals) > 0 {
			f.mu.Lock()
			f.lastTokens = append(f.lastTokens, vals[0])
			f.mu.Unlock()
		}
	}
	return f.testAuthFn(ctx, in, opts...)
}

func (f *fakeAuthmasterClient) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.lastTokens))
	copy(out, f.lastTokens)
	return out
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestNewAuthDefaults(t *testing.T) {
	client := &fakeAuthmasterClient{
		testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
			return &authmaster.TestAuthResponse{UserId: 7}, nil
		},
	}
	a := NewAuth(client)
	if a.ttl != DefaultCacheTTL {
		t.Fatalf("ttl = %v, want %v", a.ttl, DefaultCacheTTL)
	}
	if a.maxEntries != DefaultCacheMaxEntries {
		t.Fatalf("maxEntries = %d, want %d", a.maxEntries, DefaultCacheMaxEntries)
	}
	if a.cache == nil {
		t.Fatal("expected cache map to be initialized by NewAuth")
	}

	clock := newFakeClock(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
	a.now = clock.Now

	if uid, err := a.GetUserId(context.Background(), "tok-default"); err != nil || uid != 7 {
		t.Fatalf("first GetUserId = (%d, %v), want (7, nil)", uid, err)
	}
	clock.Advance(DefaultCacheTTL - time.Nanosecond)
	if uid, err := a.GetUserId(context.Background(), "Bearer tok-default"); err != nil || uid != 7 {
		t.Fatalf("second GetUserId = (%d, %v), want (7, nil)", uid, err)
	}
	if got := client.calls.Load(); got != 1 {
		t.Fatalf("TestAuth calls = %d, want 1", got)
	}
}

func TestCacheHitAndSHA256KeyNormalization(t *testing.T) {
	client := &fakeAuthmasterClient{
		testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
			return &authmaster.TestAuthResponse{UserId: 42}, nil
		},
	}
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	a := NewAuthWithCache(client, 30*time.Second, 16)
	a.now = clock.Now

	inputs := []string{
		"Bearer secret-token",
		"secret-token",
		"bearer   secret-token  ",
		"  BeArEr   secret-token ",
	}
	for _, header := range inputs {
		uid, err := a.GetUserId(context.Background(), header)
		if err != nil {
			t.Fatalf("GetUserId(%q) unexpected error: %v", header, err)
		}
		if uid != 42 {
			t.Fatalf("GetUserId(%q) = %d, want 42", header, uid)
		}
	}

	if got := client.calls.Load(); got != 1 {
		t.Fatalf("TestAuth calls = %d, want 1", got)
	}
	if toks := client.tokens(); len(toks) != 1 || toks[0] != "secret-token" {
		t.Fatalf("forwarded metadata tokens = %v, want [secret-token]", toks)
	}

	wantKey := sha256.Sum256([]byte("secret-token"))
	a.mu.RLock()
	entry, ok := a.cache[wantKey]
	size := len(a.cache)
	a.mu.RUnlock()
	if size != 1 || !ok {
		t.Fatalf("cache missing sha256 key %x (size=%d)", wantKey, size)
	}
	if entry.userId != 42 {
		t.Fatalf("cached userId = %d, want 42", entry.userId)
	}
}

func TestCacheExpiryTriggersRefresh(t *testing.T) {
	var currentUser atomic.Int64
	currentUser.Store(101)
	var failNext atomic.Bool

	client := &fakeAuthmasterClient{
		testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
			if failNext.Load() {
				return nil, status.Error(codes.Unauthenticated, "revoked")
			}
			return &authmaster.TestAuthResponse{UserId: currentUser.Load()}, nil
		},
	}

	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	ttl := 10 * time.Second
	a := NewAuthWithCache(client, ttl, 16)
	a.now = clock.Now

	if uid, err := a.GetUserId(context.Background(), "tok"); err != nil || uid != 101 {
		t.Fatalf("initial = (%d, %v), want (101, nil)", uid, err)
	}

	currentUser.Store(202)
	clock.Advance(ttl - time.Nanosecond)
	if uid, err := a.GetUserId(context.Background(), "tok"); err != nil || uid != 101 {
		t.Fatalf("just before expiry = (%d, %v), want (101, nil)", uid, err)
	}
	if got := client.calls.Load(); got != 1 {
		t.Fatalf("TestAuth calls before expiry = %d, want 1", got)
	}

	// Exactly at TTL, the entry expires and must be re-validated.
	clock.Advance(time.Nanosecond)
	if uid, err := a.GetUserId(context.Background(), "tok"); err != nil || uid != 202 {
		t.Fatalf("at expiry = (%d, %v), want (202, nil)", uid, err)
	}
	if got := client.calls.Load(); got != 2 {
		t.Fatalf("TestAuth calls at expiry = %d, want 2", got)
	}

	// Once the refreshed entry expires and authmaster rejects it, the stale
	// entry is evicted and never served again.
	failNext.Store(true)
	clock.Advance(ttl)
	if _, err := a.GetUserId(context.Background(), "tok"); !errors.Is(err, ErrBadToken) {
		t.Fatalf("after revocation err = %v, want ErrBadToken", err)
	}
	a.mu.RLock()
	size := len(a.cache)
	a.mu.RUnlock()
	if size != 0 {
		t.Fatalf("cache size after expired entry deletion = %d, want 0", size)
	}
}

func TestCacheDisabled(t *testing.T) {
	cases := []struct {
		name       string
		ttl        time.Duration
		maxEntries int
	}{
		{name: "zero ttl", ttl: 0, maxEntries: 10},
		{name: "negative ttl", ttl: -5 * time.Second, maxEntries: 10},
		{name: "zero maxEntries", ttl: 10 * time.Second, maxEntries: 0},
		{name: "negative maxEntries", ttl: 10 * time.Second, maxEntries: -1},
		{name: "both disabled", ttl: 0, maxEntries: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeAuthmasterClient{
				testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
					return &authmaster.TestAuthResponse{UserId: 9}, nil
				},
			}
			a := NewAuthWithCache(client, tc.ttl, tc.maxEntries)
			if a.cache != nil {
				t.Fatal("expected nil cache when disabled")
			}

			for i := 0; i < 3; i++ {
				uid, err := a.GetUserId(context.Background(), "Bearer same-token")
				if err != nil || uid != 9 {
					t.Fatalf("call %d = (%d, %v), want (9, nil)", i, uid, err)
				}
			}
			if got := client.calls.Load(); got != 3 {
				t.Fatalf("TestAuth calls = %d, want 3", got)
			}
		})
	}
}

func TestErrorsNeverCached(t *testing.T) {
	t.Run("ErrNoToken skips client and cache", func(t *testing.T) {
		client := &fakeAuthmasterClient{
			testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
				t.Fatal("TestAuth must not be called for empty token")
				return nil, nil
			},
		}
		a := NewAuthWithCache(client, time.Minute, 10)
		for _, h := range []string{"", "   ", "\t\n"} {
			if _, err := a.GetUserId(context.Background(), h); !errors.Is(err, ErrNoToken) {
				t.Fatalf("GetUserId(%q) err = %v, want ErrNoToken", h, err)
			}
		}
		if got := client.calls.Load(); got != 0 {
			t.Fatalf("TestAuth calls = %d, want 0", got)
		}
		a.mu.RLock()
		size := len(a.cache)
		a.mu.RUnlock()
		if size != 0 {
			t.Fatalf("cache size = %d, want 0", size)
		}
	})

	errCases := []struct {
		name    string
		code    codes.Code
		wantErr error
	}{
		{name: "Unauthenticated", code: codes.Unauthenticated, wantErr: ErrBadToken},
		{name: "InvalidArgument", code: codes.InvalidArgument, wantErr: ErrBadToken},
		{name: "PermissionDenied", code: codes.PermissionDenied, wantErr: ErrBadToken},
		{name: "Unavailable", code: codes.Unavailable, wantErr: ErrUnavailable},
		{name: "DeadlineExceeded", code: codes.DeadlineExceeded, wantErr: ErrUnavailable},
		{name: "Internal", code: codes.Internal, wantErr: ErrUnavailable},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			var returnOK atomic.Bool
			client := &fakeAuthmasterClient{
				testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
					if returnOK.Load() {
						return &authmaster.TestAuthResponse{UserId: 77}, nil
					}
					return nil, status.Error(tc.code, tc.name)
				},
			}
			clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
			a := NewAuthWithCache(client, time.Minute, 10)
			a.now = clock.Now

			for i := 0; i < 2; i++ {
				_, err := a.GetUserId(context.Background(), "tok-"+tc.name)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("call %d err = %v, want %v", i, err, tc.wantErr)
				}
			}
			if got := client.calls.Load(); got != 2 {
				t.Fatalf("TestAuth calls for errors = %d, want 2", got)
			}
			a.mu.RLock()
			size := len(a.cache)
			a.mu.RUnlock()
			if size != 0 {
				t.Fatalf("cache size after errors = %d, want 0", size)
			}

			// Recovery must succeed and cache.
			returnOK.Store(true)
			for i := 0; i < 2; i++ {
				uid, err := a.GetUserId(context.Background(), "tok-"+tc.name)
				if err != nil || uid != 77 {
					t.Fatalf("recovery call %d = (%d, %v), want (77, nil)", i, uid, err)
				}
			}
			if got := client.calls.Load(); got != 3 {
				t.Fatalf("TestAuth calls after recovery = %d, want 3", got)
			}
		})
	}
}

func TestCacheCapacityEviction(t *testing.T) {
	t.Run("evicts expired entries before live ones", func(t *testing.T) {
		users := map[string]int64{
			"tok-a": 1,
			"tok-b": 2,
			"tok-c": 3,
		}
		client := &fakeAuthmasterClient{
			testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
				md, _ := metadata.FromOutgoingContext(ctx)
				tok := md.Get("authorization")[0]
				return &authmaster.TestAuthResponse{UserId: users[tok]}, nil
			},
		}
		clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		a := NewAuthWithCache(client, 10*time.Second, 2)
		a.now = clock.Now

		if _, err := a.GetUserId(context.Background(), "tok-a"); err != nil {
			t.Fatal(err)
		}
		clock.Advance(6 * time.Second)
		if _, err := a.GetUserId(context.Background(), "tok-b"); err != nil {
			t.Fatal(err)
		}
		// tok-a expires at t=10s; tok-b expires at t=16s.
		clock.Advance(4 * time.Second)
		if _, err := a.GetUserId(context.Background(), "tok-c"); err != nil {
			t.Fatal(err)
		}

		// tok-b and tok-c must remain cached (no extra RPCs).
		callsBefore := client.calls.Load()
		if uid, err := a.GetUserId(context.Background(), "tok-b"); err != nil || uid != 2 {
			t.Fatalf("tok-b = (%d, %v), want (2, nil)", uid, err)
		}
		if uid, err := a.GetUserId(context.Background(), "tok-c"); err != nil || uid != 3 {
			t.Fatalf("tok-c = (%d, %v), want (3, nil)", uid, err)
		}
		if got := client.calls.Load(); got != callsBefore {
			t.Fatalf("expected live entries tok-b and tok-c to stay cached, calls %d -> %d", callsBefore, got)
		}
		a.mu.RLock()
		size := len(a.cache)
		a.mu.RUnlock()
		if size != 2 {
			t.Fatalf("cache size = %d, want 2", size)
		}
	})

	t.Run("evicts earliest expiry when all live", func(t *testing.T) {
		users := map[string]int64{"t1": 1, "t2": 2, "t3": 3}
		client := &fakeAuthmasterClient{
			testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
				md, _ := metadata.FromOutgoingContext(ctx)
				return &authmaster.TestAuthResponse{UserId: users[md.Get("authorization")[0]]}, nil
			},
		}
		clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		a := NewAuthWithCache(client, 30*time.Second, 2)
		a.now = clock.Now

		if _, err := a.GetUserId(context.Background(), "t1"); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
		if _, err := a.GetUserId(context.Background(), "t2"); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
		if _, err := a.GetUserId(context.Background(), "t3"); err != nil {
			t.Fatal(err)
		}

		// t1 must have been evicted; t2 and t3 remain cached.
		callsBefore := client.calls.Load()
		if _, err := a.GetUserId(context.Background(), "t2"); err != nil {
			t.Fatal(err)
		}
		if _, err := a.GetUserId(context.Background(), "t3"); err != nil {
			t.Fatal(err)
		}
		if got := client.calls.Load(); got != callsBefore {
			t.Fatalf("expected t2 and t3 to remain cached, calls %d -> %d", callsBefore, got)
		}
		if _, err := a.GetUserId(context.Background(), "t1"); err != nil {
			t.Fatal(err)
		}
		if got := client.calls.Load(); got != callsBefore+1 {
			t.Fatalf("expected t1 to miss after eviction, calls %d -> %d", callsBefore, got)
		}
	})

	t.Run("evicts earliest insertion when timestamps tie", func(t *testing.T) {
		users := map[string]int64{"t1": 1, "t2": 2, "t3": 3}
		client := &fakeAuthmasterClient{
			testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
				md, _ := metadata.FromOutgoingContext(ctx)
				return &authmaster.TestAuthResponse{UserId: users[md.Get("authorization")[0]]}, nil
			},
		}
		// Clock never advances: all entries share identical expiresAt.
		clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		a := NewAuthWithCache(client, 30*time.Second, 2)
		a.now = clock.Now

		for _, tok := range []string{"t1", "t2", "t3"} {
			if _, err := a.GetUserId(context.Background(), tok); err != nil {
				t.Fatal(err)
			}
		}

		a.mu.RLock()
		_, hasT1 := a.cache[sha256.Sum256([]byte("t1"))]
		_, hasT2 := a.cache[sha256.Sum256([]byte("t2"))]
		_, hasT3 := a.cache[sha256.Sum256([]byte("t3"))]
		size := len(a.cache)
		a.mu.RUnlock()

		if size != 2 || hasT1 || !hasT2 || !hasT3 {
			t.Fatalf("cache state size=%d hasT1=%v hasT2=%v hasT3=%v; want size=2, t1 evicted, t2 & t3 kept", size, hasT1, hasT2, hasT3)
		}
	})

	t.Run("updating existing key at capacity does not evict neighbor", func(t *testing.T) {
		client := &fakeAuthmasterClient{
			testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
				md, _ := metadata.FromOutgoingContext(ctx)
				if md.Get("authorization")[0] == "t1" {
					return &authmaster.TestAuthResponse{UserId: 10}, nil
				}
				return &authmaster.TestAuthResponse{UserId: 20}, nil
			},
		}
		clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		a := NewAuthWithCache(client, 10*time.Second, 2)
		a.now = clock.Now

		if _, err := a.GetUserId(context.Background(), "t1"); err != nil {
			t.Fatal(err)
		}
		clock.Advance(5 * time.Second)
		if _, err := a.GetUserId(context.Background(), "t2"); err != nil {
			t.Fatal(err)
		}
		// Refresh t1 directly via cacheSet while full.
		a.cacheSet(sha256.Sum256([]byte("t1")), 11)

		a.mu.RLock()
		entry1, hasT1 := a.cache[sha256.Sum256([]byte("t1"))]
		_, hasT2 := a.cache[sha256.Sum256([]byte("t2"))]
		size := len(a.cache)
		a.mu.RUnlock()

		if size != 2 || !hasT1 || !hasT2 || entry1.userId != 11 {
			t.Fatalf("unexpected cache state size=%d hasT1=%v hasT2=%v t1.userId=%d", size, hasT1, hasT2, entry1.userId)
		}
	})

	t.Run("maxEntries of one stays strictly bounded", func(t *testing.T) {
		client := &fakeAuthmasterClient{
			testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
				return &authmaster.TestAuthResponse{UserId: 1}, nil
			},
		}
		clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		a := NewAuthWithCache(client, time.Minute, 1)
		a.now = clock.Now

		for i := 0; i < 5; i++ {
			tok := fmt.Sprintf("tok-%d", i)
			if _, err := a.GetUserId(context.Background(), tok); err != nil {
				t.Fatal(err)
			}
			a.mu.RLock()
			size := len(a.cache)
			a.mu.RUnlock()
			if size != 1 {
				t.Fatalf("after %s cache size = %d, want 1", tok, size)
			}
		}
	})
}

func TestConcurrentAccess(t *testing.T) {
	const (
		goroutines = 24
		iterations = 80
		maxEntries = 8
	)

	client := &fakeAuthmasterClient{
		testAuthFn: func(ctx context.Context, in *authmaster.TestAuthRequest, opts ...grpc.CallOption) (*authmaster.TestAuthResponse, error) {
			md, _ := metadata.FromOutgoingContext(ctx)
			tok := md.Get("authorization")[0]
			if tok == "bad" {
				return nil, status.Error(codes.Unauthenticated, "nope")
			}
			var sum int64
			for i := 0; i < len(tok); i++ {
				sum += int64(tok[i])
			}
			return &authmaster.TestAuthResponse{UserId: sum}, nil
		},
	}

	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	a := NewAuthWithCache(client, 5*time.Second, maxEntries)
	a.now = clock.Now

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if (id+i)%11 == 0 {
					clock.Advance(time.Second)
				}
				if i%7 == 0 {
					if _, err := a.GetUserId(context.Background(), "Bearer bad"); !errors.Is(err, ErrBadToken) {
						errCh <- fmt.Errorf("expected ErrBadToken, got %v", err)
						return
					}
					continue
				}
				tok := fmt.Sprintf("user-%d", (id+i)%16)
				header := tok
				if i%2 == 0 {
					header = "Bearer " + tok
				}
				var want uint64
				for j := 0; j < len(tok); j++ {
					want += uint64(tok[j])
				}
				got, err := a.GetUserId(context.Background(), header)
				if err != nil {
					errCh <- fmt.Errorf("GetUserId(%q) err: %v", header, err)
					return
				}
				if uint64(got) != want {
					errCh <- fmt.Errorf("GetUserId(%q) = %d, want %d", header, got, want)
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	a.mu.RLock()
	size := len(a.cache)
	_, hasBad := a.cache[sha256.Sum256([]byte("bad"))]
	a.mu.RUnlock()
	if size > maxEntries {
		t.Fatalf("cache size = %d, exceeds maxEntries = %d", size, maxEntries)
	}
	if hasBad {
		t.Fatal("bad token must never be stored in cache")
	}
}

func TestContextHelpers(t *testing.T) {
	if uid, ok := FromContext(context.Background()); ok || uid != 0 {
		t.Fatalf("empty context FromContext = (%d, %v), want (0, false)", uid, ok)
	}

	ctx := NewContext(context.Background(), 0)
	if uid, ok := FromContext(ctx); !ok || uid != 0 {
		t.Fatalf("zero UserId FromContext = (%d, %v), want (0, true)", uid, ok)
	}

	ctx = NewContext(ctx, 123)
	if uid, ok := FromContext(ctx); !ok || uid != 123 {
		t.Fatalf("123 UserId FromContext = (%d, %v), want (123, true)", uid, ok)
	}

	nested := NewContext(ctx, 456)
	if uid, ok := FromContext(nested); !ok || uid != 456 {
		t.Fatalf("nested UserId FromContext = (%d, %v), want (456, true)", uid, ok)
	}
	if uid, ok := FromContext(ctx); !ok || uid != 123 {
		t.Fatalf("parent UserId mutated = (%d, %v), want (123, true)", uid, ok)
	}
}

func TestTrimBearer(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   \t\n ", ""},
		{"Bearer", "Bearer"},
		// TrimSpace strips trailing spaces before matching "bearer ", so bare
		// scheme values without a token remain non-empty.
		{"Bearer ", "Bearer"},
		{"bearer   ", "bearer"},
		{"Bearer abc", "abc"},
		{"bearer abc", "abc"},
		{"  BeArEr   abc  ", "abc"},
		{"Bearer\tabc", "Bearer\tabc"},
		{"BearerBearer abc", "BearerBearer abc"},
		{"BearerX abc", "BearerX abc"},
		{"bare-token", "bare-token"},
		{"  bare-token  ", "bare-token"},
		{"Bearer abc def", "abc def"},
	}

	for _, tc := range cases {
		if got := TrimBearer(tc.in); got != tc.want {
			t.Errorf("TrimBearer(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
