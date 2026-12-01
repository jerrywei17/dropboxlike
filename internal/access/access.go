// Package access checks a user's role in a namespace (design.md §8.2).
package access

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Querier is satisfied by *pgxpool.Pool and pgx.Tx.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Role is a namespace role.
type Role string

const (
	Owner  Role = "owner"
	Editor Role = "editor"
	Viewer Role = "viewer"
)

// CanWrite reports whether the role may modify the namespace.
func (r Role) CanWrite() bool { return r == Owner || r == Editor }

// errNoAccess does not distinguish "no such namespace" from "not a member"
// so namespace ids cannot be probed.
var errNoAccess = status.Error(codes.PermissionDenied, "no access to namespace")

// Check returns the caller's role, or PermissionDenied if the user is not
// a member, or if write is requested and the role is read-only. It always
// reads PostgreSQL; use it inside transactions. Request handlers use
// Roles, which caches.
func Check(ctx context.Context, q Querier, userID, nsID int64, write bool) (Role, error) {
	r, err := lookup(ctx, q, userID, nsID)
	if err != nil {
		return "", err
	}
	return decide(r, write)
}

// lookup returns the role, or "" if the user is not a member.
func lookup(ctx context.Context, q Querier, userID, nsID int64) (Role, error) {
	var r Role
	err := q.QueryRow(ctx, `SELECT role FROM namespace_members WHERE ns_id = $1 AND user_id = $2`, nsID, userID).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return r, err
}

func decide(r Role, write bool) (Role, error) {
	if r == "" {
		return "", errNoAccess
	}
	if write && !r.CanWrite() {
		return "", status.Error(codes.PermissionDenied, "namespace is read-only for this user")
	}
	return r, nil
}
