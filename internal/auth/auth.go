// Package auth turns a caller's token into the user it belongs to by asking
// authmaster, the identity service the rest of the network already
// authenticates against. This service stores no credentials of its own: a token
// is opaque here, and only authmaster can say who holds it.
package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

const bearerPrefix = "bearer "

type Auth struct {
	client authmaster.AuthmasterClient
}

func NewAuth(client authmaster.AuthmasterClient) *Auth {
	return &Auth{
		client: client,
	}
}

// GetUserId resolves the value of an HTTP Authorization header. authmaster
// looks the token up verbatim and its stored tokens carry no scheme, so the
// `Bearer ` prefix that REST clients habitually send is stripped first; both
// spellings are accepted because the token alone is what the other clients of
// authmaster send.
func (a *Auth) GetUserId(ctx context.Context, header string) (UserId, error) {
	token := TrimBearer(header)
	if token == "" {
		return 0, ErrNoToken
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
	return UserId(resp.GetUserId()), nil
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
