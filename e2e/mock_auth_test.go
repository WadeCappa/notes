//go:build e2e

package e2e

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/WadeCappa/authmaster/pkg/go/authmaster/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type mockAuthmaster struct {
	authmaster.UnimplementedAuthmasterServer

	mu          sync.RWMutex
	tokens      map[string]int64
	callsMu     sync.Mutex
	calls       map[string]*atomic.Int64
	totalCalls  atomic.Int64
	unavailable atomic.Bool

	addr     string
	listener net.Listener
	server   *grpc.Server
}

func startMockAuthmaster(t *testing.T, initialTokens map[string]int64) *mockAuthmaster {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for mock authmaster: %v", err)
	}
	tokens := make(map[string]int64, len(initialTokens))
	for k, v := range initialTokens {
		tokens[k] = v
	}
	m := &mockAuthmaster{
		tokens:   tokens,
		calls:    make(map[string]*atomic.Int64),
		addr:     lis.Addr().String(),
		listener: lis,
		server:   grpc.NewServer(),
	}
	authmaster.RegisterAuthmasterServer(m.server, m)

	go func() {
		_ = m.server.Serve(lis)
	}()
	t.Cleanup(m.Close)
	return m
}

func (m *mockAuthmaster) TestAuth(ctx context.Context, _ *authmaster.TestAuthRequest) (*authmaster.TestAuthResponse, error) {
	token := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			token = vals[0]
		}
	}
	m.totalCalls.Add(1)
	m.counter(token).Add(1)

	if m.unavailable.Load() {
		return nil, status.Error(codes.Unavailable, "mock authmaster unavailable")
	}

	m.mu.RLock()
	uid, ok := m.tokens[token]
	m.mu.RUnlock()
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "invalid token")
	}
	return &authmaster.TestAuthResponse{UserId: uid}, nil
}

func (m *mockAuthmaster) counter(token string) *atomic.Int64 {
	m.callsMu.Lock()
	defer m.callsMu.Unlock()
	c, ok := m.calls[token]
	if !ok {
		c = &atomic.Int64{}
		m.calls[token] = c
	}
	return c
}

func (m *mockAuthmaster) SetToken(token string, userID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[token] = userID
}

func (m *mockAuthmaster) DeleteToken(token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tokens, token)
}

func (m *mockAuthmaster) SetUnavailable(down bool) {
	m.unavailable.Store(down)
}

func (m *mockAuthmaster) CallsFor(token string) int64 {
	return m.counter(token).Load()
}

func (m *mockAuthmaster) TotalCalls() int64 {
	return m.totalCalls.Load()
}

func (m *mockAuthmaster) Addr() string {
	return m.addr
}

func (m *mockAuthmaster) Close() {
	m.server.GracefulStop()
}
