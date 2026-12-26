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
	NamespaceId   model.NamespaceId `json:"namespace_id"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	CreatedTime   time.Time         `json:"created_time"`
	NoteCount     int               `json:"note_count"`
	ArchivedCount int               `json:"archived_count"`
}

type NamespaceData struct {
	pool *store.Pool
}

func NewNamespaceData(pool *store.Pool) *NamespaceData {
	return &NamespaceData{
		pool: pool,
	}
}

// CreateNamespaceRecord creates a namespace and returns its persisted record,
// including the database-assigned created_time.
func (n *NamespaceData) CreateNamespaceRecord(
	ctx context.Context,
	userId auth.UserId,
	name string,
	description string,
) (Namespace, error) {
	var ns Namespace
	if err := n.pool.Call(ctx, func(conn *pgx.Conn) error {
		if err := conn.QueryRow(
			ctx,
			`insert into namespaces (user_id, name, description) values ($1, $2, $3) returning namespace_id, created_time`,
			userId, name, description,
		).Scan(&ns.NamespaceId, &ns.CreatedTime); err != nil {
			return fmt.Errorf("query and scan for namespace insert: %w", err)
		}
		return nil
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
			return Namespace{}, httpx.Conflict("namespace %q already exists", name)
		}
		return Namespace{}, fmt.Errorf("putting namespace into postgres: %w", err)
	}
	ns.Name = name
	ns.Description = description
	return ns, nil
}

func (n *NamespaceData) CreateNamespace(
	ctx context.Context,
	userId auth.UserId,
	name string,
	description string,
) (model.NamespaceId, error) {
	ns, err := n.CreateNamespaceRecord(ctx, userId, name, description)
	if err != nil {
		return 0, err
	}
	return ns.NamespaceId, nil
}

// EnsureDefault returns the caller's own default namespace, creating it if this
// is the first write that needed one. Only this name is created implicitly;
// see ResolveNames for why every other one has to be registered.
func (n *NamespaceData) EnsureDefault(
	ctx context.Context,
	userId auth.UserId,
) (model.NamespaceId, error) {
	namespaceId, err := store.CallAndReturn(ctx, n.pool, func(conn *pgx.Conn) (model.NamespaceId, error) {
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
	if err := n.pool.Call(ctx, func(conn *pgx.Conn) error {
		rows, err := conn.Query(
			ctx,
			`select ns.namespace_id, ns.name, ns.description, ns.created_time,
			        count(n.note_id) filter (where n.archived_time is null),
			        count(n.note_id) filter (where n.archived_time is not null)
			 from namespaces ns
			 left join notes n on n.namespace_id = ns.namespace_id and n.user_id = ns.user_id
			 where ns.user_id = $1
			 group by ns.namespace_id, ns.name, ns.description, ns.created_time
			 order by ns.name`,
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
				&namespace.NoteCount,
				&namespace.ArchivedCount,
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

func unknownNamespacesError(missing []string) error {
	return httpx.BadRequest("unknown namespace(s): %v", missing).
		WithHint("namespaces must be created before use; POST /v1/namespaces {\"name\": %q} first, or GET /v1/namespaces to see what exists", missing[0])
}

func (n *NamespaceData) lookupNames(
	ctx context.Context,
	userId auth.UserId,
	names []string,
) (map[string]model.NamespaceId, error) {
	found, err := store.CallAndReturn(ctx, n.pool, func(conn *pgx.Conn) (map[string]model.NamespaceId, error) {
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
	return found, nil
}

func dedupeNames(lists ...[]string) []string {
	total := 0
	for _, list := range lists {
		total += len(list)
	}
	seen := make(map[string]struct{}, total)
	unique := make([]string, 0, total)
	for _, list := range lists {
		for _, name := range list {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			unique = append(unique, name)
		}
	}
	return unique
}

func resolveFilterMap(
	include []string,
	exclude []string,
	found map[string]model.NamespaceId,
) (includeIds []model.NamespaceId, excludeIds []model.NamespaceId, emptyMatch bool, err error) {
	var missing []string
	seenMissing := make(map[string]struct{})
	seenInclude := make(map[model.NamespaceId]struct{}, len(include))
	for _, name := range include {
		namespaceId, ok := found[name]
		if !ok {
			if name == DefaultName {
				continue
			}
			if _, dup := seenMissing[name]; !dup {
				seenMissing[name] = struct{}{}
				missing = append(missing, name)
			}
			continue
		}
		if _, dup := seenInclude[namespaceId]; dup {
			continue
		}
		seenInclude[namespaceId] = struct{}{}
		includeIds = append(includeIds, namespaceId)
	}
	if len(missing) > 0 {
		return nil, nil, false, unknownNamespacesError(missing)
	}
	if len(include) > 0 && len(includeIds) == 0 {
		return nil, nil, true, nil
	}

	seenExclude := make(map[model.NamespaceId]struct{}, len(exclude))
	for _, name := range exclude {
		namespaceId, ok := found[name]
		if !ok {
			continue
		}
		if _, dup := seenExclude[namespaceId]; dup {
			continue
		}
		seenExclude[namespaceId] = struct{}{}
		excludeIds = append(excludeIds, namespaceId)
	}
	return includeIds, excludeIds, false, nil
}

// ResolveFilterNames resolves include and exclude namespace filters for userId
// in one Postgres query.
//
// Missing names in include return a 400 error just like ResolveNames, except
// for DefaultName ("default"), which is created lazily on first write. If
// include was non-empty and resolved to no namespaces (i.e. only "default" was
// requested before it exists), emptyMatch is true so callers can return empty
// results instead of treating nil as "all namespaces". Unknown names in exclude
// are silently ignored. Both returned ID slices are deduplicated while
// preserving first-seen order and are nil when empty.
func (n *NamespaceData) ResolveFilterNames(
	ctx context.Context,
	userId auth.UserId,
	include []string,
	exclude []string,
) (includeIds []model.NamespaceId, excludeIds []model.NamespaceId, emptyMatch bool, err error) {
	if len(include) == 0 && len(exclude) == 0 {
		return nil, nil, false, nil
	}
	allNames := dedupeNames(include, exclude)
	found, err := n.lookupNames(ctx, userId, allNames)
	if err != nil {
		return nil, nil, false, err
	}
	return resolveFilterMap(include, exclude, found)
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
	found, err := n.lookupNames(ctx, userId, names)
	if err != nil {
		return nil, err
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
		return nil, unknownNamespacesError(missing)
	}
	return ids, nil
}
