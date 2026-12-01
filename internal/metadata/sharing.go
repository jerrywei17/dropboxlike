package metadata

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/dbxpath"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// SharingService implements dbxv1.SharingServiceServer: shared
// namespaces, their members and mount points (design.md §8.1).
//
// Lock order: a shared namespace before any member's root namespace.
type SharingService struct {
	dbxv1.UnimplementedSharingServiceServer

	M *Service
}

func rootNamespace(ctx context.Context, q querier, userID int64) (int64, error) {
	var ns int64
	err := q.QueryRow(ctx, `SELECT root_ns_id FROM users WHERE user_id = $1`, userID).Scan(&ns)
	return ns, err
}

// userByEmail finds a user; emails are stored lowercased (auth).
func userByEmail(ctx context.Context, q querier, email string) (userID, rootNS int64, err error) {
	err = q.QueryRow(ctx, `SELECT user_id, root_ns_id FROM users WHERE email = $1`,
		strings.ToLower(strings.TrimSpace(email))).Scan(&userID, &rootNS)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, status.Error(codes.NotFound, "no user with that email")
	}
	return userID, rootNS, err
}

type sharedNS struct {
	owner int64
	name  string
}

// lockShared locks a shared namespace and checks the caller's role in it
// (owner, if ownerOnly). Unknown namespaces and non-members look the same.
func lockShared(ctx context.Context, tx pgx.Tx, nsID, caller int64, ownerOnly bool) (sharedNS, access.Role, error) {
	var n sharedNS
	var kind string
	err := tx.QueryRow(ctx, `SELECT kind, owner_id, coalesce(name, '') FROM namespaces WHERE ns_id = $1 FOR UPDATE`, nsID).
		Scan(&kind, &n.owner, &n.name)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, "", status.Error(codes.PermissionDenied, "no access to namespace")
	}
	if err != nil {
		return n, "", err
	}
	role, err := access.Check(ctx, tx, caller, nsID, false)
	if err != nil {
		return n, "", err
	}
	if ownerOnly && role != access.Owner {
		return n, "", status.Error(codes.PermissionDenied, "only the owner manages members")
	}
	if kind != "shared" {
		return n, "", status.Error(codes.FailedPrecondition, "not a shared namespace")
	}
	return n, role, nil
}

// mountAt creates a mount point of mountNS in a root namespace, which
// the caller has locked: at want, or at the first free "/name", "/name (2)"…
func (s *SharingService) mountAt(ctx context.Context, tx pgx.Tx, rootNS, mountNS int64, name, want string) (uuid.UUID, string, int64, error) {
	path := want
	if path != "" {
		if f, err := liveByPath(ctx, tx, rootNS, path); err != nil {
			return uuid.Nil, "", 0, err
		} else if f != nil {
			return uuid.Nil, "", 0, status.Error(codes.AlreadyExists, "something exists at the mount path")
		}
		var err error
		if path, err = placeUnderParent(ctx, tx, rootNS, path); err != nil {
			return uuid.Nil, "", 0, err
		}
	} else {
		var err error
		if path, err = freeTopName(ctx, tx, rootNS, mountNS, name); err != nil {
			return uuid.Nil, "", 0, err
		}
	}
	seq, err := nextSeq(ctx, tx, rootNS)
	if err != nil {
		return uuid.Nil, "", 0, err
	}
	id := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO files (ns_id, file_id, path, path_lower, is_dir, latest_rev, mount_ns_id)
		VALUES ($1, $2, $3, $4, true, $5, $6)`, rootNS, id, path, dbxpath.Lower(path), seq, mountNS); err != nil {
		return uuid.Nil, "", 0, err
	}
	if err := appendJournal(ctx, tx, rootNS, seq, journalEntry{FileID: id, Op: "add", Path: path, Rev: &seq}); err != nil {
		return uuid.Nil, "", 0, err
	}
	return id, path, seq, nil
}

// freeTopName returns the first free "/name", "/name (2)"… in a root
// namespace; an empty name becomes "shared-<ns>".
func freeTopName(ctx context.Context, q querier, rootNS, ns int64, name string) (string, error) {
	if name == "" {
		name = fmt.Sprintf("shared-%d", ns)
	}
	for n := 1; ; n++ {
		cand := name
		if n > 1 {
			cand = fmt.Sprintf("%s (%d)", name, n)
		}
		p, err := dbxpath.Join(dbxpath.Root, cand)
		if err != nil {
			return "", status.Error(codes.Internal, "invalid shared folder name")
		}
		f, err := liveByPath(ctx, q, rootNS, p)
		if err != nil {
			return "", err
		}
		if f == nil {
			return p, nil
		}
	}
}

// unmountAll removes every mount point of mountNS from a root namespace,
// which the caller has locked. It returns the last journal seq written.
func unmountAll(ctx context.Context, tx pgx.Tx, rootNS, mountNS int64) (int64, error) {
	rows, err := tx.Query(ctx, `
		SELECT file_id, path FROM files WHERE ns_id = $1 AND mount_ns_id = $2 AND NOT is_deleted`, rootNS, mountNS)
	if err != nil {
		return 0, err
	}
	type mount struct {
		id   uuid.UUID
		path string
	}
	mounts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mount, error) {
		var m mount
		return m, r.Scan(&m.id, &m.path)
	})
	if err != nil {
		return 0, err
	}
	var last int64
	for _, m := range mounts {
		if last, err = nextSeq(ctx, tx, rootNS); err != nil {
			return 0, err
		}
		if err := appendJournal(ctx, tx, rootNS, last, journalEntry{FileID: m.id, Op: "delete", Path: m.path}); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM files WHERE ns_id = $1 AND file_id = $2`, rootNS, m.id); err != nil {
			return 0, err
		}
	}
	return last, nil
}

// --------------------------------------------------------------- ShareFolder

// ShareFolder moves a folder of the caller's root namespace into a new
// shared namespace and turns the folder into the caller's mount point of
// it, in one transaction (design.md §8.1).
func (s *SharingService) ShareFolder(ctx context.Context, req *dbxv1.ShareFolderRequest) (*dbxv1.ShareFolderResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	path, err := cleanPath(req.GetPath(), false)
	if err != nil {
		return nil, err
	}
	rootNS, err := rootNamespace(ctx, s.M.DB, p.UserID)
	if err != nil {
		return nil, err
	}
	var resp *dbxv1.ShareFolderResponse
	var rootSeq, newSeq int64
	err = pgx.BeginFunc(ctx, s.M.DB, func(tx pgx.Tx) error {
		if _, err := lockNamespace(ctx, tx, rootNS); err != nil {
			return err
		}
		f, err := liveByPath(ctx, tx, rootNS, path)
		if err != nil {
			return err
		}
		switch {
		case f == nil:
			return status.Error(codes.NotFound, "folder not found")
		case !f.IsDir:
			return status.Error(codes.InvalidArgument, "only folders can be shared")
		case f.MountNS != 0:
			return status.Error(codes.FailedPrecondition, "folder is already shared")
		}

		lo, hi := dbxpath.SubtreeRange(f.PathLower)
		rows, err := tx.Query(ctx, `
			SELECT file_id, path, coalesce(latest_rev, 0), mount_ns_id IS NOT NULL
			FROM files
			WHERE ns_id = $1 AND NOT is_deleted
			  AND path_lower COLLATE "C" >= $2 AND path_lower COLLATE "C" < $3
			ORDER BY path_lower COLLATE "C"`, rootNS, lo, hi)
		if err != nil {
			return err
		}
		type child struct {
			id    uuid.UUID
			path  string
			rev   int64
			mount bool
		}
		children, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (child, error) {
			var c child
			return c, r.Scan(&c.id, &c.path, &c.rev, &c.mount)
		})
		if err != nil {
			return err
		}
		ids := make([]uuid.UUID, len(children))
		for i, c := range children {
			if c.mount {
				return status.Error(codes.FailedPrecondition, "folder contains a shared folder; nested sharing is not supported")
			}
			if !dbxpath.IsWithin(c.path, f.Path) {
				return status.Error(codes.Internal, "subtree path prefix mismatch")
			}
			ids[i] = c.id
		}

		// The new namespace's seqs start above every revision moved into
		// it, so revision keys stay unique and DeleteFile's cursor check
		// never mistakes an old revision for a new write.
		var next, newNS int64
		if err := tx.QueryRow(ctx, `SELECT next_seq FROM namespaces WHERE ns_id = $1`, rootNS).Scan(&next); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO namespaces (kind, owner_id, next_seq, name) VALUES ('shared', $1, $2, $3)
			RETURNING ns_id`, p.UserID, next, dbxpath.Base(f.Path)).Scan(&newNS); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO namespace_members (ns_id, user_id, role) VALUES ($1, $2, 'owner')`, newNS, p.UserID); err != nil {
			return err
		}

		// The root namespace sees the subtree go, deepest first.
		for i := len(children) - 1; i >= 0; i-- {
			if rootSeq, err = nextSeq(ctx, tx, rootNS); err != nil {
				return err
			}
			if err := appendJournal(ctx, tx, rootNS, rootSeq, journalEntry{FileID: children[i].id, Op: "delete", Path: children[i].path}); err != nil {
				return err
			}
		}
		// Rows and every revision move with their file_id. The subtree
		// shares the folder's exact path prefix, and ToLower maps rune to
		// rune, so cutting the prefix's rune count works on both columns.
		prefix := utf8.RuneCountInString(f.Path)
		if len(ids) > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE files SET ns_id = $3, path = substr(path, $4 + 1), path_lower = substr(path_lower, $4 + 1)
				WHERE ns_id = $1 AND file_id = ANY($2)`, rootNS, ids, newNS, prefix); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE file_revisions SET ns_id = $3 WHERE ns_id = $1 AND file_id = ANY($2)`, rootNS, ids, newNS); err != nil {
				return err
			}
		}
		// The new namespace's journal lists them, parents first.
		for _, c := range children {
			if newSeq, err = nextSeq(ctx, tx, newNS); err != nil {
				return err
			}
			rev := c.rev
			if err := appendJournal(ctx, tx, newNS, newSeq, journalEntry{FileID: c.id, Op: "add", Path: c.path[len(f.Path):], Rev: &rev}); err != nil {
				return err
			}
		}
		// The folder itself becomes the owner's mount point.
		if rootSeq, err = nextSeq(ctx, tx, rootNS); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE files SET mount_ns_id = $3, latest_rev = $4 WHERE ns_id = $1 AND file_id = $2`,
			rootNS, f.FileID, newNS, rootSeq); err != nil {
			return err
		}
		if err := appendJournal(ctx, tx, rootNS, rootSeq, journalEntry{FileID: f.FileID, Op: "modify", Path: f.Path, Rev: &rootSeq}); err != nil {
			return err
		}
		resp = &dbxv1.ShareFolderResponse{NsId: newNS, MountFileId: f.FileID.String(), Moved: int32(len(children))}
		s.M.Log.InfoContext(ctx, "folder shared", "ns_id", rootNS, "file_id", f.FileID, "shared_ns_id", newNS, "entries", len(children))
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.M.notify(ctx, rootNS, rootSeq)
	s.M.notify(ctx, resp.NsId, newSeq)
	return resp, nil
}

// ------------------------------------------------------------ ListNamespaces

// ListNamespaces lists the caller's namespaces with their mount points.
func (s *SharingService) ListNamespaces(ctx context.Context, _ *dbxv1.ListNamespacesRequest) (*dbxv1.ListNamespacesResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rootNS, err := rootNamespace(ctx, s.M.DB, p.UserID)
	if err != nil {
		return nil, err
	}
	rows, err := s.M.DB.Query(ctx, `
		SELECT n.ns_id, n.kind, coalesce(n.name, ''), m.role, n.owner_id, u.email,
		       coalesce(mf.path, ''), coalesce(mf.file_id::text, '')
		FROM namespace_members m
		JOIN namespaces n ON n.ns_id = m.ns_id
		JOIN users u ON u.user_id = n.owner_id
		LEFT JOIN files mf ON mf.ns_id = $2 AND mf.mount_ns_id = n.ns_id AND NOT mf.is_deleted
		WHERE m.user_id = $1
		ORDER BY n.ns_id`, p.UserID, rootNS)
	if err != nil {
		return nil, err
	}
	nss, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*dbxv1.NamespaceInfo, error) {
		var n dbxv1.NamespaceInfo
		return &n, r.Scan(&n.NsId, &n.Kind, &n.Name, &n.Role, &n.OwnerUserId, &n.OwnerEmail, &n.MountPath, &n.MountFileId)
	})
	if err != nil {
		return nil, err
	}
	return &dbxv1.ListNamespacesResponse{Namespaces: nss}, nil
}

// ListMembers lists the members of a namespace the caller belongs to.
func (s *SharingService) ListMembers(ctx context.Context, req *dbxv1.ListMembersRequest) (*dbxv1.ListMembersResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.M.checkRole(ctx, p.UserID, req.GetNsId(), false); err != nil {
		return nil, err
	}
	rows, err := s.M.DB.Query(ctx, `
		SELECT user_id, email, role, pending FROM (
			SELECT m.user_id, u.email, m.role, false AS pending
			FROM namespace_members m JOIN users u ON u.user_id = m.user_id WHERE m.ns_id = $1
			UNION ALL
			SELECT i.user_id, u.email, i.role, true
			FROM namespace_invites i JOIN users u ON u.user_id = i.user_id WHERE i.ns_id = $1
		) x
		ORDER BY role = 'owner' DESC, pending, email`, req.GetNsId())
	if err != nil {
		return nil, err
	}
	members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*dbxv1.Member, error) {
		var m dbxv1.Member
		return &m, r.Scan(&m.UserId, &m.Email, &m.Role, &m.Pending)
	})
	if err != nil {
		return nil, err
	}
	return &dbxv1.ListMembersResponse{Members: members}, nil
}

// ----------------------------------------------------------------- SetMember

// SetMember changes a member's role, or invites a user who is not a
// member yet; they become one by accepting (design.md §8.1). Owner only.
func (s *SharingService) SetMember(ctx context.Context, req *dbxv1.SetMemberRequest) (*dbxv1.SetMemberResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	role := access.Role(req.GetRole())
	if role != access.Editor && role != access.Viewer {
		return nil, status.Error(codes.InvalidArgument, "role must be editor or viewer")
	}
	nsID := req.GetNsId()
	var resp *dbxv1.SetMemberResponse
	var memberRoot int64
	err = pgx.BeginFunc(ctx, s.M.DB, func(tx pgx.Tx) error {
		n, _, err := lockShared(ctx, tx, nsID, p.UserID, true)
		if err != nil {
			return err
		}
		uid, root, err := userByEmail(ctx, tx, req.GetEmail())
		if err != nil {
			return err
		}
		if uid == n.owner {
			return status.Error(codes.InvalidArgument, "the owner's role cannot change")
		}
		memberRoot = root
		tag, err := tx.Exec(ctx, `UPDATE namespace_members SET role = $3 WHERE ns_id = $1 AND user_id = $2`, nsID, uid, role)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			var mount string
			err := tx.QueryRow(ctx, `
				SELECT path FROM files WHERE ns_id = $1 AND mount_ns_id = $2 AND NOT is_deleted`, root, nsID).Scan(&mount)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			resp = &dbxv1.SetMemberResponse{UserId: uid, MountPath: mount}
			return nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO namespace_invites (ns_id, user_id, role, invited_by) VALUES ($1, $2, $3, $4)
			ON CONFLICT (ns_id, user_id) DO UPDATE SET role = excluded.role`, nsID, uid, role, p.UserID); err != nil {
			return err
		}
		resp = &dbxv1.SetMemberResponse{UserId: uid, Invited: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.M.Log.InfoContext(ctx, "member set", "ns_id", nsID, "user_id", resp.UserId, "role", string(role), "invited", resp.Invited)
	if resp.Invited {
		s.pokeRoot(ctx, memberRoot)
	} else {
		s.M.Roles.Invalidate(ctx, nsID)
	}
	return resp, nil
}

// pokeRoot tells open web pages of a root namespace's user to look again
// (an invitation arrived or went away) without changing its journal: the
// seq is the current one, so desktop clients do not start a round.
func (s *SharingService) pokeRoot(ctx context.Context, rootNS int64) {
	if s.M.Notify == nil {
		return
	}
	seq, err := latestSeq(ctx, s.M.DB, rootNS)
	if err != nil {
		s.M.Log.WarnContext(ctx, "notify invitee", "ns_id", rootNS, "err", err)
		return
	}
	s.M.Notify.Changed(context.WithoutCancel(ctx), rootNS, seq)
}

// -------------------------------------------------------------- RemoveMember

// RemoveMember removes a member and their mount point. The owner removes
// others; any other member may remove themselves (leave).
func (s *SharingService) RemoveMember(ctx context.Context, req *dbxv1.RemoveMemberRequest) (*dbxv1.RemoveMemberResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	var memberRoot, seq, target int64
	var withdrawn bool
	err = pgx.BeginFunc(ctx, s.M.DB, func(tx pgx.Tx) error {
		withdrawn = false
		n, callerRole, err := lockShared(ctx, tx, nsID, p.UserID, false)
		if err != nil {
			return err
		}
		target = p.UserID
		if req.GetEmail() != "" {
			if target, memberRoot, err = userByEmail(ctx, tx, req.GetEmail()); err != nil {
				return err
			}
		}
		if target != p.UserID && callerRole != access.Owner {
			return status.Error(codes.PermissionDenied, "only the owner removes other members")
		}
		if target == n.owner {
			return status.Error(codes.FailedPrecondition, "the owner cannot leave or be removed")
		}
		tag, err := tx.Exec(ctx, `DELETE FROM namespace_members WHERE ns_id = $1 AND user_id = $2`, nsID, target)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if target != p.UserID { // the owner withdraws an invitation
				tag, err := tx.Exec(ctx, `DELETE FROM namespace_invites WHERE ns_id = $1 AND user_id = $2`, nsID, target)
				if err != nil {
					return err
				}
				if withdrawn = tag.RowsAffected() == 1; withdrawn {
					return nil
				}
			}
			return status.Error(codes.NotFound, "not a member")
		}
		if memberRoot, err = rootNamespace(ctx, tx, target); err != nil {
			return err
		}
		if _, err := lockNamespace(ctx, tx, memberRoot); err != nil {
			return err
		}
		seq, err = unmountAll(ctx, tx, memberRoot, nsID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if withdrawn {
		s.M.Log.InfoContext(ctx, "invitation withdrawn", "ns_id", nsID, "user_id", target)
		s.pokeRoot(ctx, memberRoot)
		return &dbxv1.RemoveMemberResponse{}, nil
	}
	s.M.Roles.Invalidate(ctx, nsID)
	s.M.Log.InfoContext(ctx, "member removed", "ns_id", nsID, "user_id", target)
	s.M.notify(ctx, memberRoot, seq)
	return &dbxv1.RemoveMemberResponse{}, nil
}

// --------------------------------------------------------------------- Mount

// Mount mounts a shared namespace the caller belongs to and has no mount
// point of, e.g. after deleting the mount folder (design.md §8.4).
func (s *SharingService) Mount(ctx context.Context, req *dbxv1.MountRequest) (*dbxv1.MountResponse, error) {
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
		n, _, err := lockShared(ctx, tx, nsID, p.UserID, false)
		if err != nil {
			return err
		}
		if _, err := lockNamespace(ctx, tx, rootNS); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM files WHERE ns_id = $1 AND mount_ns_id = $2 AND NOT is_deleted)`,
			rootNS, nsID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return status.Error(codes.AlreadyExists, "already mounted")
		}
		id, path, last, err := s.mountAt(ctx, tx, rootNS, nsID, n.name, want)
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
	s.M.Log.InfoContext(ctx, "namespace mounted", "ns_id", rootNS, "shared_ns_id", nsID, "file_id", resp.FileId)
	s.M.notify(ctx, rootNS, seq)
	return resp, nil
}

// ------------------------------------------------------------------- Unshare

// Unshare ends sharing (design.md §8.1): every other member is removed
// with their mount point, and the namespace's entries, trash and
// revisions move back into the owner's root namespace under the owner's
// mount point, which turns back into a plain folder (or under a new
// folder if the owner has no mount). file_ids do not change, so the
// owner's devices hand their state back without transferring anything.
func (s *SharingService) Unshare(ctx context.Context, req *dbxv1.UnshareRequest) (*dbxv1.UnshareResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	resp := &dbxv1.UnshareResponse{}
	notify := map[int64]int64{} // root namespace → last seq written
	err = pgx.BeginFunc(ctx, s.M.DB, func(tx pgx.Tx) error {
		clear(notify)
		n, _, err := lockShared(ctx, tx, nsID, p.UserID, true)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT m.user_id, u.root_ns_id FROM namespace_members m JOIN users u ON u.user_id = m.user_id
			WHERE m.ns_id = $1 ORDER BY u.root_ns_id`, nsID)
		if err != nil {
			return err
		}
		type member struct{ user, root int64 }
		members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (member, error) {
			var m member
			return m, r.Scan(&m.user, &m.root)
		})
		if err != nil {
			return err
		}
		var ownerRoot int64
		for _, m := range members { // ascending root ns_id: the lock order
			if _, err := lockNamespace(ctx, tx, m.root); err != nil {
				return err
			}
			if m.user == n.owner {
				ownerRoot = m.root
			}
		}
		if ownerRoot == 0 {
			return status.Error(codes.Internal, "owner is not a member")
		}

		// Every revision coming back keeps its rev, so the owner's root
		// must allocate above all of them from now on.
		if _, err := tx.Exec(ctx, `
			UPDATE namespaces SET next_seq = greatest(next_seq, (SELECT next_seq FROM namespaces WHERE ns_id = $2))
			WHERE ns_id = $1`, ownerRoot, nsID); err != nil {
			return err
		}

		for _, m := range members {
			if m.user == n.owner {
				continue
			}
			last, err := unmountAll(ctx, tx, m.root, nsID)
			if err != nil {
				return err
			}
			if last > 0 {
				notify[m.root] = last
			}
			resp.MembersRemoved++
		}
		if _, err := tx.Exec(ctx, `DELETE FROM namespace_members WHERE ns_id = $1`, nsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM namespace_invites WHERE ns_id = $1`, nsID); err != nil {
			return err
		}

		// The folder that receives the contents.
		var dirID uuid.UUID
		var dir string
		err = tx.QueryRow(ctx, `
			SELECT file_id, path FROM files WHERE ns_id = $1 AND mount_ns_id = $2 AND NOT is_deleted`, ownerRoot, nsID).
			Scan(&dirID, &dir)
		switch {
		case err == nil:
			seq, err := nextSeq(ctx, tx, ownerRoot)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE files SET mount_ns_id = NULL, latest_rev = $3 WHERE ns_id = $1 AND file_id = $2`,
				ownerRoot, dirID, seq); err != nil {
				return err
			}
			if err := appendJournal(ctx, tx, ownerRoot, seq, journalEntry{FileID: dirID, Op: "modify", Path: dir, Rev: &seq}); err != nil {
				return err
			}
			notify[ownerRoot] = seq
		case errors.Is(err, pgx.ErrNoRows):
			if dir, err = freeTopName(ctx, tx, ownerRoot, nsID, n.name); err != nil {
				return err
			}
			seq, err := nextSeq(ctx, tx, ownerRoot)
			if err != nil {
				return err
			}
			dirID = uuid.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO files (ns_id, file_id, path, path_lower, is_dir, latest_rev)
				VALUES ($1, $2, $3, $4, true, $5)`, ownerRoot, dirID, dir, dbxpath.Lower(dir), seq); err != nil {
				return err
			}
			if err := appendJournal(ctx, tx, ownerRoot, seq, journalEntry{FileID: dirID, Op: "add", Path: dir, Rev: &seq}); err != nil {
				return err
			}
			notify[ownerRoot] = seq
		default:
			return err
		}
		resp.Path, resp.FileId = dir, dirID.String()

		var longest int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(octet_length(path)), 0) FROM files WHERE ns_id = $1`, nsID).Scan(&longest); err != nil {
			return err
		}
		if len(dir)+longest > dbxpath.MaxPathBytes {
			return status.Error(codes.FailedPrecondition, "paths would get too long; move the shared folder closer to the root first")
		}

		// Delete batches get new ids from the owner's root, above every
		// seq of either namespace, so they cannot collide with the root's
		// own batches (design.md §6.7). Live rows can carry one too.
		rows, err = tx.Query(ctx, `
			SELECT DISTINCT deleted_seq FROM files WHERE ns_id = $1 AND deleted_seq IS NOT NULL ORDER BY 1`, nsID)
		if err != nil {
			return err
		}
		batches, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		for _, b := range batches {
			seq, err := nextSeq(ctx, tx, ownerRoot)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE files SET deleted_seq = $3 WHERE ns_id = $1 AND deleted_seq = $2`, nsID, b, seq); err != nil {
				return err
			}
		}

		// Move every row and revision; journal the live entries, parents first.
		rows, err = tx.Query(ctx, `
			SELECT file_id, path, coalesce(latest_rev, 0) FROM files
			WHERE ns_id = $1 AND NOT is_deleted ORDER BY path_lower COLLATE "C"`, nsID)
		if err != nil {
			return err
		}
		type entry struct {
			id   uuid.UUID
			path string
			rev  int64
		}
		live, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (entry, error) {
			var e entry
			return e, r.Scan(&e.id, &e.path, &e.rev)
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE files SET ns_id = $2, path = $3 || path, path_lower = $4 || path_lower WHERE ns_id = $1`,
			nsID, ownerRoot, dir, dbxpath.Lower(dir)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE file_revisions SET ns_id = $2 WHERE ns_id = $1`, nsID, ownerRoot); err != nil {
			return err
		}
		for _, e := range live {
			seq, err := nextSeq(ctx, tx, ownerRoot)
			if err != nil {
				return err
			}
			rev := e.rev
			if err := appendJournal(ctx, tx, ownerRoot, seq, journalEntry{FileID: e.id, Op: "add", Path: dir + e.path, Rev: &rev}); err != nil {
				return err
			}
			notify[ownerRoot] = seq
		}
		resp.Moved = int32(len(live))
		_, err = tx.Exec(ctx, `UPDATE namespaces SET unshared_at = now() WHERE ns_id = $1`, nsID)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.M.Roles.Invalidate(ctx, nsID)
	s.M.Log.InfoContext(ctx, "namespace unshared", "shared_ns_id", nsID, "file_id", resp.FileId,
		"entries", resp.Moved, "members_removed", resp.MembersRemoved)
	for root, seq := range notify {
		s.M.notify(ctx, root, seq)
	}
	return resp, nil
}
