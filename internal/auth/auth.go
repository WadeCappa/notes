// Package auth turns a caller's token into the user it belongs to by asking
// authmaster, the identity service the rest of the network already
// authenticates against. This service stores no credentials of its own: a token
// is opaque here, and only authmaster can say who holds it.
package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/WadeCappa/authmaster/pkg/go/authmaster/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// These are kept apart so the HTTP layer can answer 401 for something the
// caller can fix and 503 for an outage it cannot. A bad token reported as a 500
// would have a client retrying a request that will never succeed.
var (
	ErrNoToken     = errors.New("no token presented")
	ErrBadToken    = errors.New("token is invalid or expired")
	ErrUnavailable = errors.New("authmaster could not be reached")
)

const (
	bearerPrefix = "bearer "

	// DefaultCacheTTL bounds how long a successful token validation is reused
	// before re-checking authmaster.
	DefaultCacheTTL = 60 * time.Second
	// DefaultCacheMaxEntries caps memory used by the in-process token cache.
	DefaultCacheMaxEntries = 1024
)

type cacheEntry struct {
	userId    UserId
	expiresAt time.Time
	seq       uint64
}

type Auth struct {
	client     authmaster.AuthmasterClient
	ttl        time.Duration
	maxEntries int
	now        func() time.Time

	mu    sync.RWMutex
	cache map[[sha256.Size]byte]cacheEntry
	seq   uint64
}

// NewAuth constructs an Auth backed by the default short-TTL token cache so
// bursts of requests from the same caller do not hit authmaster on every call.
func NewAuth(client authmaster.AuthmasterClient) *Auth {
	return NewAuthWithCache(client, DefaultCacheTTL, DefaultCacheMaxEntries)
}

// NewAuthWithCache constructs an Auth with an explicit token cache TTL and
// maximum entry count. Setting ttl <= 0 or maxEntries <= 0 disables caching.
func NewAuthWithCache(client authmaster.AuthmasterClient, ttl time.Duration, maxEntries int) *Auth {
	a := &Auth{
		client: client,
		now:    time.Now,
	}
	if ttl > 0 && maxEntries > 0 {
		a.ttl = ttl
		a.maxEntries = maxEntries
		a.cache = make(map[[sha256.Size]byte]cacheEntry)
	}
	return a
}

// GetUserId resolves the value of an HTTP Authorization header. authmaster
// looks the token up verbatim and its stored tokens carry no scheme, so the
// `Bearer ` prefix that REST clients habitually send is stripped first; both
// spellings are accepted because the token alone is what the other clients of
// authmaster send. Successful resolutions are cached under the SHA-256 digest
// of the bare token so raw credentials are never retained in memory.
func (a *Auth) GetUserId(ctx context.Context, header string) (UserId, error) {
	token := TrimBearer(header)
	if token == "" {
		return 0, ErrNoToken
	}

	var cacheKey [sha256.Size]byte
	if a.cacheEnabled() {
		cacheKey = sha256.Sum256([]byte(token))
		if userId, ok := a.cacheGet(cacheKey); ok {
			return userId, nil
		}
	}

	// authmaster reads the token out of gRPC metadata rather than the request
	// body, so the REST header is turned back into metadata here.
	outgoing := metadata.AppendToOutgoingContext(ctx, "authorization", token)
	resp, err := a.client.TestAuth(outgoing, &authmaster.TestAuthRequest{})
	if err != nil {
		switch status.Code(err) {
		// Unavailable and DeadlineExceeded are transport failures; Internal is
		// what authmaster answers when its own database is down. None of them
		// say anything about the token, so none of them may reject the caller.
		case codes.Unavailable, codes.DeadlineExceeded, codes.Internal:
			return 0, fmt.Errorf("%w: %w", ErrUnavailable, err)
		default:
			return 0, fmt.Errorf("%w: %w", ErrBadToken, err)
		}
	}
	userId := UserId(resp.GetUserId())
	if a.cacheEnabled() {
		a.cacheSet(cacheKey, userId)
	}
	return userId, nil
}

func (a *Auth) cacheEnabled() bool {
	return a.ttl > 0 && a.maxEntries > 0 && a.cache != nil
}

func (a *Auth) cacheGet(key [sha256.Size]byte) (UserId, bool) {
	a.mu.RLock()
	entry, ok := a.cache[key]
	a.mu.RUnlock()
	if !ok {
		return 0, false
	}
	if !a.now().Before(entry.expiresAt) {
		a.mu.Lock()
		if cur, exists := a.cache[key]; exists && !a.now().Before(cur.expiresAt) {
			delete(a.cache, key)
		}
		a.mu.Unlock()
		return 0, false
	}
	return entry.userId, true
}

func (a *Auth) cacheSet(key [sha256.Size]byte, userId UserId) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	if _, exists := a.cache[key]; !exists && len(a.cache) >= a.maxEntries {
		// Evict expired entries first so stale tokens do not displace live ones.
		for k, entry := range a.cache {
			if !now.Before(entry.expiresAt) {
				delete(a.cache, k)
			}
		}
		// Still at capacity: drop the entry with the earliest expiry, breaking
		// ties by insertion order so eviction stays bounded and deterministic.
		if len(a.cache) >= a.maxEntries {
			var (
				oldestKey [sha256.Size]byte
				oldestExp time.Time
				oldestSeq uint64
				found     bool
			)
			for k, entry := range a.cache {
				if !found || entry.expiresAt.Before(oldestExp) ||
					(entry.expiresAt.Equal(oldestExp) && entry.seq < oldestSeq) {
					oldestKey = k
					oldestExp = entry.expiresAt
					oldestSeq = entry.seq
					found = true
				}
			}
			if found {
				delete(a.cache, oldestKey)
			}
		}
	}

	a.seq++
	a.cache[key] = cacheEntry{
		userId:    userId,
		expiresAt: now.Add(a.ttl),
		seq:       a.seq,
	}
}

// TrimBearer reduces an Authorization header to the bare token, dropping an
// optional `Bearer ` scheme. Shared with the operator-token middleware so both
// credentials are presented the same way.
func TrimBearer(header string) string {
	token := strings.TrimSpace(header)
	if len(token) >= len(bearerPrefix) && strings.EqualFold(token[:len(bearerPrefix)], bearerPrefix) {
		token = strings.TrimSpace(token[len(bearerPrefix):])
	}
	return token
}

type contextKey struct{}

// NewContext carries a resolved user through a request. Identity is resolved
// once, in middleware, rather than per handler: one round trip to authmaster
// per request, and no way for two handlers in the same request to disagree
// about who is calling.
func NewContext(ctx context.Context, userId UserId) context.Context {
	return context.WithValue(ctx, contextKey{}, userId)
}

// FromContext returns the user the middleware resolved. A false second return
// means the handler was reached without the middleware, which is a wiring bug
// rather than something to serve as an anonymous caller.
func FromContext(ctx context.Context) (UserId, bool) {
	userId, ok := ctx.Value(contextKey{}).(UserId)
	return userId, ok
}
