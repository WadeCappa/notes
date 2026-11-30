package namespaces

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
	"github.com/WadeCappa/notes/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const uniqueViolation = "23505"

const (
	// DefaultName is the namespace a caller lands in when it names none. Each
	// user gets their own, created on first use: a namespace belongs to one
	// tenant, so there is nothing sensible to share here.
	DefaultName        = "default"
	defaultDescription = "Notes with no explicit project scope"
)

type Namespace struct {
	NamespaceId model.NamespaceId `json:"namespace_id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	CreatedTime time.Time         `json:"created_time"`
}

type NamespaceData struct {
	psqlUrl string
}

func NewNamespaceData(psqlUrl string) *NamespaceData {
	return &NamespaceData{
		psqlUrl: psqlUrl,
	}
}

func (n *NamespaceData) CreateNamespace(
	ctx context.Context,
	userId auth.UserId,
	name string,
	description string,
) (newNamespaceId model.NamespaceId, err error) {
	if err := store.Call(ctx, n.psqlUrl, func(conn *pgx.Conn) error {
		if err := conn.QueryRow(
			ctx,
			`insert into namespaces (user_id, name, description) values ($1, $2, $3) returning namespace_id`,
			userId, name, description,
		).Scan(&newNamespaceId); err != nil {
			return fmt.Errorf("query and scan for namespace insert: %w", err)
		}
		return nil
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
			return newNamespaceId, httpx.Conflict("namespace %q already exists", name)
		}
		return newNamespaceId, fmt.Errorf("putting namespace into postgres: %w", err)
	}
	return newNamespaceId, nil
}

// EnsureDefault returns the caller's own default namespace, creating it if this
// is the first write that needed one. Only this name is created implicitly;
// see ResolveNames for why every other one has to be registered.
func (n *NamespaceData) EnsureDefault(
	ctx context.Context,
	userId auth.UserId,
) (model.NamespaceId, error) {
	namespaceId, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (model.NamespaceId, error) {
		var namespaceId model.NamespaceId
		// `do update` rather than `do nothing` because only the former returns
		// the conflicting row, which is what two concurrent first writes need:
		// the loser gets the winner's id instead of no row at all.
		err := conn.QueryRow(
			ctx,
			`insert into namespaces (user_id, name, description) values ($1, $2, $3)
			 on conflict (user_id, name) do update set description = namespaces.description
			 returning namespace_id`,
			userId, DefaultName, defaultDescription,
		).Scan(&namespaceId)
		return namespaceId, err
	})
	if err != nil {
		return 0, fmt.Errorf("ensuring the %q namespace exists: %w", DefaultName, err)
	}
	return namespaceId, nil
}

func (n *NamespaceData) GetNamespaces(
	ctx context.Context,
	userId auth.UserId,
) ([]Namespace, error) {
	var result []Namespace
	if err := store.Call(ctx, n.psqlUrl, func(conn *pgx.Conn) error {
		rows, err := conn.Query(
			ctx,
			`select namespace_id, name, description, created_time
			 from namespaces where user_id = $1 order by name`,
			userId,
		)
		if err != nil {
			return fmt.Errorf("querying db for namespaces: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var namespace Namespace
			if err := rows.Scan(
				&namespace.NamespaceId,
				&namespace.Name,
				&namespace.Description,
				&namespace.CreatedTime,
			); err != nil {
				return fmt.Errorf("scanning namespace: %w", err)
			}
			result = append(result, namespace)
		}
		return rows.Err()
	}); err != nil {
		return nil, fmt.Errorf("looking for namespaces: %w", err)
	}
	return result, nil
}

// ResolveName maps a namespace name to its id. Namespaces are strongly typed:
// they must be registered before a note can reference one, so that a typo
// creates an error the caller can see rather than a second, near-identical
// namespace that silently splits the memory store in two.
func (n *NamespaceData) ResolveName(
	ctx context.Context,
	userId auth.UserId,
	name string,
) (model.NamespaceId, error) {
	ids, err := n.ResolveNames(ctx, userId, []string{name})
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// ResolveNames maps namespace names to ids, preserving order. Every name must
// exist and belong to the caller; the error names the ones that don't. Another
// user's namespace is reported exactly like a name that was never created, so
// the error cannot be used to discover that it exists.
func (n *NamespaceData) ResolveNames(
	ctx context.Context,
	userId auth.UserId,
	names []string,
) ([]model.NamespaceId, error) {
	if len(names) == 0 {
		return nil, nil
	}
	found, err := store.CallAndReturn(ctx, n.psqlUrl, func(conn *pgx.Conn) (map[string]model.NamespaceId, error) {
		rows, err := conn.Query(
			ctx,
			`select name, namespace_id from namespaces
			 where user_id = $1 and name = any($2::text[])`,
			userId, names,
		)
		if err != nil {
			return nil, fmt.Errorf("querying db for namespace names: %w", err)
		}
		defer rows.Close()
		found := make(map[string]model.NamespaceId, len(names))
		for rows.Next() {
			var name string
			var namespaceId model.NamespaceId
			if err := rows.Scan(&name, &namespaceId); err != nil {
				return nil, fmt.Errorf("scanning namespace name: %w", err)
			}
			found[name] = namespaceId
		}
		return found, rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("resolving namespace names: %w", err)
	}

	ids := make([]model.NamespaceId, 0, len(names))
	var missing []string
	for _, name := range names {
		namespaceId, ok := found[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		ids = append(ids, namespaceId)
	}
	if len(missing) > 0 {
		return nil, httpx.BadRequest("unknown namespace(s): %v", missing).
			WithHint("namespaces must be created before use; POST /v1/namespaces {\"name\": %q} first, or GET /v1/namespaces to see what exists", missing[0])
	}
	return ids, nil
}
