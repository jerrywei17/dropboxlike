package metadata

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/auth"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Invitations (design.md §8.1, M5c): SetMember invites users who are not
// members; nothing is mounted in their root namespace until they accept.
// An invitation is not a membership, so it grants no access.

var errNoInvite = status.Error(codes.NotFound, "no such invitation")

// ListInvites lists the caller's pending invitations, newest first.
func (s *SharingService) ListInvites(ctx context.Context, _ *dbxv1.ListInvitesRequest) (*dbxv1.ListInvitesResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.M.DB.Query(ctx, `
		SELECT i.ns_id, coalesce(n.name, ''), i.role, u.email, i.created_at
		FROM namespace_invites i
		JOIN namespaces n ON n.ns_id = i.ns_id
		JOIN users u ON u.user_id = n.owner_id
		WHERE i.user_id = $1 AND n.unshared_at IS NULL
		ORDER BY i.created_at DESC, i.ns_id`, p.UserID)
	if err != nil {
		return nil, err
	}
	invites, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*dbxv1.Invite, error) {
		var i dbxv1.Invite
		var created time.Time
		if err := r.Scan(&i.NsId, &i.Name, &i.Role, &i.OwnerEmail, &created); err != nil {
			return nil, err
		}
		i.CreatedUnixMs = created.UnixMilli()
		return &i, nil
	})
	if err != nil {
		return nil, err
	}
	return &dbxv1.ListInvitesResponse{Invites: invites}, nil
}

// AcceptInvite turns the caller's invitation into a membership and mounts
// the namespace in the caller's root namespace, in one transaction.
func (s *SharingService) AcceptInvite(ctx context.Context, req *dbxv1.AcceptInviteRequest) (*dbxv1.MountResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	var want string
	if req.GetPath() != "" {
		if want, err = cleanPath(req.GetPath(), false); err != nil {
			return nil, err
		}
	}
	rootNS, err := rootNamespace(ctx, s.M.DB, p.UserID)
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	var resp *dbxv1.MountResponse
	var seq int64
	err = pgx.BeginFunc(ctx, s.M.DB, func(tx pgx.Tx) error {
		// Lock order: the shared namespace, then the member's root.
		var name string
		var unshared bool
		err := tx.QueryRow(ctx, `
			SELECT coalesce(name, ''), unshared_at IS NOT NULL FROM namespaces
			WHERE ns_id = $1 AND kind = 'shared' FOR UPDATE`, nsID).Scan(&name, &unshared)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoInvite
		}
		if err != nil {
			return err
		}
		var role string
		err = tx.QueryRow(ctx, `
			DELETE FROM namespace_invites WHERE ns_id = $1 AND user_id = $2 RETURNING role`, nsID, p.UserID).Scan(&role)
		if errors.Is(err, pgx.ErrNoRows) || unshared {
			return errNoInvite
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO namespace_members (ns_id, user_id, role) VALUES ($1, $2, $3)
			ON CONFLICT (ns_id, user_id) DO NOTHING`, nsID, p.UserID, role); err != nil {
			return err
		}
		if _, err := lockNamespace(ctx, tx, rootNS); err != nil {
			return err
		}
		var mounted bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM files WHERE ns_id = $1 AND mount_ns_id = $2 AND NOT is_deleted)`,
			rootNS, nsID).Scan(&mounted); err != nil {
			return err
		}
		if mounted {
			return status.Error(codes.AlreadyExists, "already mounted")
		}
		id, path, last, err := s.mountAt(ctx, tx, rootNS, nsID, name, want)
		if err != nil {
			return err
		}
		seq = last
		resp = &dbxv1.MountResponse{FileId: id.String(), Path: path}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.M.Roles.Invalidate(ctx, nsID)
	s.M.Log.InfoContext(ctx, "invitation accepted", "ns_id", rootNS, "shared_ns_id", nsID, "user_id", p.UserID, "file_id", resp.FileId)
	s.M.notify(ctx, rootNS, seq)
	return resp, nil
}

// DeclineInvite drops the caller's invitation.
func (s *SharingService) DeclineInvite(ctx context.Context, req *dbxv1.DeclineInviteRequest) (*dbxv1.DeclineInviteResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	tag, err := s.M.DB.Exec(ctx, `DELETE FROM namespace_invites WHERE ns_id = $1 AND user_id = $2`, req.GetNsId(), p.UserID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errNoInvite
	}
	s.M.Log.InfoContext(ctx, "invitation declined", "shared_ns_id", req.GetNsId(), "user_id", p.UserID)
	return &dbxv1.DeclineInviteResponse{}, nil
}
