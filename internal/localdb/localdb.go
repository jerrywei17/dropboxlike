// Package localdb is the desktop client's SQLite state (design.md §7.8):
// the Remote tree, the Synced tree, the local hash cache and a few
// settings. It uses modernc.org/sqlite, so the client builds without cgo.
//
// Paths are namespace paths ("/a/b", NFC). Subtree rewrites are done in Go
// with dbxpath so they match the server's rules exactly.
package localdb

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"

	_ "modernc.org/sqlite"

	"dropboxlike/internal/dbxpath"
)

// Settings keys.
const (
	KeyNS              = "ns_id"
	KeyCursor          = "cursor"
	KeySyncRoot        = "sync_root"
	KeyRootID          = "root_id"
	KeyPendingDeletes  = "pending_deletes"
	KeyApprovedDeletes = "approved_deletes"
	// KeyPendingDeletePaths holds up to a few paths of the paused deletes,
	// one per line, for `client status` (design.md §7.8).
	KeyPendingDeletePaths = "pending_delete_paths"
	// KeyRejectedDeletes: the user chose to keep this many paused deletes
	// on the server and fetch the entries back instead.
	KeyRejectedDeletes = "rejected_deletes"
	// KeyControlSeq changes whenever a command changes a setting the
	// running daemon must act on; it polls it (design.md §7.7).
	KeyControlSeq = "control_seq"
	// KeyUpLimit and KeyDownLimit are the bandwidth limits in bytes per
	// second; unset or 0 is unlimited (design.md §7.6). Root database only.
	KeyUpLimit   = "up_limit"
	KeyDownLimit = "down_limit"
)

// Block is one entry of a blocklist.
type Block struct {
	Hash []byte
	Size int64
}

// RemoteEntry is a node of the Remote tree.
type RemoteEntry struct {
	FileID      string
	Path        string
	IsDir       bool
	Rev         int64
	Size        int64
	ContentHash []byte
	Blocks      []Block
	MtimeMs     int64
	// MountNS is set on a mount point (a folder of the root namespace):
	// the shared namespace mounted there (design.md §8.1).
	MountNS int64
}

// Stat identifies a local file's state cheaply: inode (file index on
// Windows), size and mtime. Folders only use Inode.
type Stat struct {
	Inode   uint64
	Size    int64
	MtimeNs int64
}

// SyncedEntry is a node of the Synced tree: what both sides last agreed
// on, plus the local stat at that moment.
type SyncedEntry struct {
	FileID      string
	Path        string
	IsDir       bool
	Rev         int64
	ContentHash []byte
	Local       Stat
}

// IndexEntry caches a local file's content hash under its stat.
type IndexEntry struct {
	Stat
	ContentHash []byte
}

// RemoteChange is one journal entry to apply: an upsert, or a delete of
// FileID when Delete is set.
type RemoteChange struct {
	Delete bool
	Entry  RemoteEntry
}

// DB is an open state database.
type DB struct{ db *sql.DB }

const schema = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE remote (
	file_id TEXT PRIMARY KEY, path TEXT NOT NULL, is_dir INTEGER NOT NULL, rev INTEGER NOT NULL,
	size INTEGER NOT NULL, content_hash BLOB, blocks BLOB, mtime_ms INTEGER NOT NULL);
CREATE TABLE synced (
	file_id TEXT PRIMARY KEY, path TEXT NOT NULL, path_lower TEXT NOT NULL, is_dir INTEGER NOT NULL,
	rev INTEGER NOT NULL, content_hash BLOB, inode INTEGER NOT NULL, size INTEGER NOT NULL,
	mtime_ns INTEGER NOT NULL);
CREATE INDEX synced_path ON synced (path_lower);
CREATE TABLE local_index (
	path_lower TEXT PRIMARY KEY, inode INTEGER NOT NULL, size INTEGER NOT NULL,
	mtime_ns INTEGER NOT NULL, content_hash BLOB NOT NULL);
`

// schemaV2 adds selective sync (design.md §7.7).
const schemaV2 = `
CREATE TABLE excluded (file_id TEXT PRIMARY KEY, path TEXT NOT NULL);
`

// schemaV3 adds shared folders (design.md §8.4): mount points in the
// Remote tree, and in the root namespace's database the namespaces this
// client has attached (each with its own database).
const schemaV3 = `
ALTER TABLE remote ADD COLUMN mount_ns INTEGER NOT NULL DEFAULT 0;
CREATE TABLE mounts (ns_id INTEGER PRIMARY KEY, file_id TEXT NOT NULL);
`

// schemaV4 adds downloads that can resume (design.md §7.6, M5c): done
// holds the verified block hashes, 32 bytes each, concatenated.
const schemaV4 = `
CREATE TABLE partial_downloads (
	file_id TEXT PRIMARY KEY, rev INTEGER NOT NULL, name TEXT NOT NULL,
	done BLOB NOT NULL, updated_ms INTEGER NOT NULL);
`

// Open opens (creating if needed) the database at path.
func Open(path string) (*DB, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; keeps transactions simple
	d := &DB{db: db}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("localdb: %w", err)
	}
	return d, nil
}

func (d *DB) migrate() error {
	var v int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	steps := []string{schema, schemaV2, schemaV3, schemaV4}
	if v > len(steps) {
		return fmt.Errorf("state database version %d is newer than this client", v)
	}
	for ; v < len(steps); v++ {
		err := d.tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(steps[v]); err != nil {
				return err
			}
			_, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1))
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

func (d *DB) tx(fn func(*sql.Tx) error) error {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// ------------------------------------------------------------------- meta

// Get returns a setting, or "" if unset.
func (d *DB) Get(key string) (string, error) {
	var v string
	err := d.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// GetInt returns an integer setting and whether it is set.
func (d *DB) GetInt(key string) (int64, bool, error) {
	v, err := d.Get(key)
	if err != nil || v == "" {
		return 0, false, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil, err
}

// Set stores a setting; an empty value deletes it.
func (d *DB) Set(key, value string) error { return setMeta(d.db, key, value) }

// SetInt stores an integer setting.
func (d *DB) SetInt(key string, n int64) error { return d.Set(key, strconv.FormatInt(n, 10)) }

func setMeta(x execer, key, value string) error {
	if value == "" {
		_, err := x.Exec(`DELETE FROM meta WHERE key = ?`, key)
		return err
	}
	_, err := x.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// ----------------------------------------------------------------- remote

func encodeBlocks(bs []Block) []byte {
	out := make([]byte, 0, len(bs)*36)
	for _, b := range bs {
		out = append(out, b.Hash...)
		out = binary.BigEndian.AppendUint32(out, uint32(b.Size))
	}
	return out
}

func decodeBlocks(b []byte) ([]Block, error) {
	if len(b)%36 != 0 {
		return nil, errors.New("localdb: corrupt blocklist")
	}
	out := make([]Block, 0, len(b)/36)
	for i := 0; i < len(b); i += 36 {
		out = append(out, Block{Hash: append([]byte(nil), b[i:i+32]...), Size: int64(binary.BigEndian.Uint32(b[i+32 : i+36]))})
	}
	return out, nil
}

func putRemote(x execer, e RemoteEntry) error {
	_, err := x.Exec(`INSERT INTO remote (file_id, path, is_dir, rev, size, content_hash, blocks, mtime_ms, mount_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (file_id) DO UPDATE SET path = excluded.path, is_dir = excluded.is_dir, rev = excluded.rev,
			size = excluded.size, content_hash = excluded.content_hash, blocks = excluded.blocks,
			mtime_ms = excluded.mtime_ms, mount_ns = excluded.mount_ns`,
		e.FileID, e.Path, e.IsDir, e.Rev, e.Size, e.ContentHash, encodeBlocks(e.Blocks), e.MtimeMs, e.MountNS)
	return err
}

// ApplyRemote applies journal entries in order and advances the cursor, in
// one transaction.
func (d *DB) ApplyRemote(changes []RemoteChange, cursor int64) error {
	return d.tx(func(tx *sql.Tx) error {
		for _, c := range changes {
			var err error
			if c.Delete {
				_, err = tx.Exec(`DELETE FROM remote WHERE file_id = ?`, c.Entry.FileID)
			} else {
				err = putRemote(tx, c.Entry)
			}
			if err != nil {
				return err
			}
		}
		return setMeta(tx, KeyCursor, strconv.FormatInt(cursor, 10))
	})
}

// ReplaceRemote replaces the whole Remote tree (full resync).
func (d *DB) ReplaceRemote(entries []RemoteEntry, cursor int64) error {
	return d.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM remote`); err != nil {
			return err
		}
		for _, e := range entries {
			if err := putRemote(tx, e); err != nil {
				return err
			}
		}
		return setMeta(tx, KeyCursor, strconv.FormatInt(cursor, 10))
	})
}

// PutRemote records an entry the client itself just wrote; the journal
// will deliver the same state later.
func (d *DB) PutRemote(e RemoteEntry) error { return putRemote(d.db, e) }

// Remote loads the Remote tree keyed by file_id.
func (d *DB) Remote() (map[string]RemoteEntry, error) {
	rows, err := d.db.Query(`SELECT file_id, path, is_dir, rev, size, content_hash, blocks, mtime_ms, mount_ns FROM remote`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]RemoteEntry{}
	for rows.Next() {
		var e RemoteEntry
		var blocks []byte
		if err := rows.Scan(&e.FileID, &e.Path, &e.IsDir, &e.Rev, &e.Size, &e.ContentHash, &blocks, &e.MtimeMs, &e.MountNS); err != nil {
			return nil, err
		}
		if e.Blocks, err = decodeBlocks(blocks); err != nil {
			return nil, err
		}
		out[e.FileID] = e
	}
	return out, rows.Err()
}

// DeleteRemoteTree removes an entry and, for a folder, everything under it.
func (d *DB) DeleteRemoteTree(fileID string) error {
	return d.tx(func(tx *sql.Tx) error { return deleteTree(tx, "remote", fileID) })
}

// MoveRemoteTree moves an entry to newPath with rev, rewriting the paths
// of its descendants.
func (d *DB) MoveRemoteTree(fileID, newPath string, rev int64) error {
	return d.tx(func(tx *sql.Tx) error { return moveTree(tx, "remote", fileID, newPath, rev) })
}

// ----------------------------------------------------------------- synced

// putSynced upserts e. The Synced tree holds one entry per path: an
// entry recorded at a path both sides now agree on supersedes any other
// entry still listed there (it is stale; dropping it can at worst make
// its file look new again, never deleted).
func putSynced(x execer, e SyncedEntry) error {
	if err := evictPath(x, e.FileID, e.Path); err != nil {
		return err
	}
	_, err := x.Exec(`INSERT INTO synced (file_id, path, path_lower, is_dir, rev, content_hash, inode, size, mtime_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (file_id) DO UPDATE SET path = excluded.path, path_lower = excluded.path_lower,
			is_dir = excluded.is_dir, rev = excluded.rev, content_hash = excluded.content_hash,
			inode = excluded.inode, size = excluded.size, mtime_ns = excluded.mtime_ns`,
		e.FileID, e.Path, dbxpath.Lower(e.Path), e.IsDir, e.Rev, e.ContentHash, int64(e.Local.Inode), e.Local.Size, e.Local.MtimeNs)
	return err
}

func evictPath(x execer, fileID, path string) error {
	_, err := x.Exec(`DELETE FROM synced WHERE path_lower = ? AND file_id <> ?`, dbxpath.Lower(path), fileID)
	return err
}

// PutSynced records that both sides agree on e. replaces, if set, is a
// Synced entry that e supersedes (e.g. a file re-created under a new id).
func (d *DB) PutSynced(e SyncedEntry, replaces string) error {
	return d.tx(func(tx *sql.Tx) error {
		if replaces != "" && replaces != e.FileID {
			if _, err := tx.Exec(`DELETE FROM synced WHERE file_id = ?`, replaces); err != nil {
				return err
			}
		}
		return putSynced(tx, e)
	})
}

// Synced loads the Synced tree keyed by file_id.
func (d *DB) Synced() (map[string]SyncedEntry, error) {
	rows, err := d.db.Query(`SELECT file_id, path, is_dir, rev, content_hash, inode, size, mtime_ns FROM synced`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SyncedEntry{}
	for rows.Next() {
		var e SyncedEntry
		var inode int64
		if err := rows.Scan(&e.FileID, &e.Path, &e.IsDir, &e.Rev, &e.ContentHash, &inode, &e.Local.Size, &e.Local.MtimeNs); err != nil {
			return nil, err
		}
		e.Local.Inode = uint64(inode)
		out[e.FileID] = e
	}
	return out, rows.Err()
}

// DeleteSynced forgets one Synced entry (not its descendants).
func (d *DB) DeleteSynced(fileID string) error {
	_, err := d.db.Exec(`DELETE FROM synced WHERE file_id = ?`, fileID)
	return err
}

// DeleteSyncedTree forgets an entry and everything under it.
func (d *DB) DeleteSyncedTree(fileID string) error {
	return d.tx(func(tx *sql.Tx) error { return deleteTree(tx, "synced", fileID) })
}

// MoveSyncedTree moves a Synced entry, rewriting its descendants' paths,
// and records the entry's new rev and local stat.
func (d *DB) MoveSyncedTree(fileID, newPath string, rev int64, local Stat) error {
	return d.tx(func(tx *sql.Tx) error {
		if err := moveTree(tx, "synced", fileID, newPath, rev); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE synced SET inode = ?, size = ?, mtime_ns = ? WHERE file_id = ?`,
			int64(local.Inode), local.Size, local.MtimeNs, fileID)
		return err
	})
}

// ------------------------------------------------------------------ index

// Index loads the hash cache keyed by path_lower.
func (d *DB) Index() (map[string]IndexEntry, error) {
	rows, err := d.db.Query(`SELECT path_lower, inode, size, mtime_ns, content_hash FROM local_index`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]IndexEntry{}
	for rows.Next() {
		var k string
		var e IndexEntry
		var inode int64
		if err := rows.Scan(&k, &inode, &e.Size, &e.MtimeNs, &e.ContentHash); err != nil {
			return nil, err
		}
		e.Inode = uint64(inode)
		out[k] = e
	}
	return out, rows.Err()
}

// UpdateIndex stores and removes hash-cache entries in one transaction.
func (d *DB) UpdateIndex(put map[string]IndexEntry, del []string) error {
	if len(put) == 0 && len(del) == 0 {
		return nil
	}
	return d.tx(func(tx *sql.Tx) error {
		for _, k := range del {
			if _, err := tx.Exec(`DELETE FROM local_index WHERE path_lower = ?`, k); err != nil {
				return err
			}
		}
		for k, e := range put {
			if _, err := tx.Exec(`INSERT INTO local_index (path_lower, inode, size, mtime_ns, content_hash)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (path_lower) DO UPDATE SET inode = excluded.inode, size = excluded.size,
					mtime_ns = excluded.mtime_ns, content_hash = excluded.content_hash`,
				k, int64(e.Inode), e.Size, e.MtimeNs, e.ContentHash); err != nil {
				return err
			}
		}
		return nil
	})
}

// --------------------------------------------------------------- subtrees

type pathRow struct {
	id   string
	path string
}

func subtree(tx *sql.Tx, table, fileID string) (root pathRow, under []pathRow, found bool, err error) {
	err = tx.QueryRow(`SELECT file_id, path FROM `+table+` WHERE file_id = ?`, fileID).Scan(&root.id, &root.path)
	if errors.Is(err, sql.ErrNoRows) {
		return root, nil, false, nil
	}
	if err != nil {
		return root, nil, false, err
	}
	rows, err := tx.Query(`SELECT file_id, path FROM ` + table)
	if err != nil {
		return root, nil, false, err
	}
	defer rows.Close()
	lower := dbxpath.Lower(root.path)
	for rows.Next() {
		var r pathRow
		if err := rows.Scan(&r.id, &r.path); err != nil {
			return root, nil, false, err
		}
		if r.id != root.id && dbxpath.IsWithin(dbxpath.Lower(r.path), lower) {
			under = append(under, r)
		}
	}
	return root, under, true, rows.Err()
}

func deleteTree(tx *sql.Tx, table, fileID string) error {
	root, under, found, err := subtree(tx, table, fileID)
	if err != nil || !found {
		return err
	}
	for _, r := range append(under, root) {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE file_id = ?`, r.id); err != nil {
			return err
		}
	}
	return nil
}

func moveTree(tx *sql.Tx, table, fileID, newPath string, rev int64) error {
	root, under, found, err := subtree(tx, table, fileID)
	if err != nil || !found {
		return err
	}
	set := func(id, p string) error {
		if table == "synced" {
			if err := evictPath(tx, id, p); err != nil {
				return err
			}
			_, err := tx.Exec(`UPDATE synced SET path = ?, path_lower = ? WHERE file_id = ?`, p, dbxpath.Lower(p), id)
			return err
		}
		_, err := tx.Exec(`UPDATE `+table+` SET path = ? WHERE file_id = ?`, p, id)
		return err
	}
	if err := set(fileID, newPath); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE `+table+` SET rev = ? WHERE file_id = ?`, rev, fileID); err != nil {
		return err
	}
	for _, r := range under {
		if err := set(r.id, newPath+suffix(r.path, root.path)); err != nil {
			return err
		}
	}
	return nil
}

// suffix returns p without the leading prefix, which matches p's start
// case-insensitively. strings.ToLower maps rune to rune, so the prefix has
// the same rune count in both spellings (its byte length may differ).
func suffix(p, prefix string) string {
	return string([]rune(p)[len([]rune(prefix)):])
}

// MoveIndexTree renames hash-cache entries at or under from (path_lower)
// to the same place under to, so a local rename needs no rehash.
func (d *DB) MoveIndexTree(from, to string) error {
	return d.tx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT path_lower FROM local_index`)
		if err != nil {
			return err
		}
		var keys []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			if k == from || dbxpath.IsWithin(k, from) {
				keys = append(keys, k)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range keys {
			nk := to + suffix(k, from)
			if _, err := tx.Exec(`DELETE FROM local_index WHERE path_lower = ?`, nk); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE local_index SET path_lower = ? WHERE path_lower = ?`, nk, k); err != nil {
				return err
			}
		}
		return nil
	})
}

// --------------------------------------------------------------- excluded

// Excluded returns the folders left out by selective sync: file_id → the
// path when it was excluded (design.md §7.7).
func (d *DB) Excluded() (map[string]string, error) {
	rows, err := d.db.Query(`SELECT file_id, path FROM excluded`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}

// SetExcluded adds (exclude) or removes (!exclude) a folder from the
// selective sync list and tells the daemon.
func (d *DB) SetExcluded(fileID, path string, exclude bool) error {
	return d.tx(func(tx *sql.Tx) error {
		var err error
		if exclude {
			_, err = tx.Exec(`INSERT INTO excluded (file_id, path) VALUES (?, ?)
				ON CONFLICT (file_id) DO UPDATE SET path = excluded.path`, fileID, path)
		} else {
			_, err = tx.Exec(`DELETE FROM excluded WHERE file_id = ?`, fileID)
		}
		if err != nil {
			return err
		}
		return bumpControl(tx)
	})
}

// SetControl stores a setting the running daemon must act on and bumps
// KeyControlSeq so it notices within seconds.
func (d *DB) SetControl(key, value string) error {
	return d.tx(func(tx *sql.Tx) error {
		if err := setMeta(tx, key, value); err != nil {
			return err
		}
		return bumpControl(tx)
	})
}

// BumpControl tells the running daemon to look at its settings again,
// e.g. after a command changed a mounted namespace's database.
func (d *DB) BumpControl() error { return d.tx(bumpControl) }

func bumpControl(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, '1')
		ON CONFLICT (key) DO UPDATE SET value = CAST(value AS INTEGER) + 1`, KeyControlSeq)
	return err
}

// ----------------------------------------------------------------- mounts

// Mounts returns the shared namespaces attached to this sync root: ns_id
// → file_id of the mount point in the root namespace (design.md §8.4).
// Only the root namespace's database uses it.
func (d *DB) Mounts() (map[int64]string, error) {
	rows, err := d.db.Query(`SELECT ns_id, file_id FROM mounts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var ns int64
		var id string
		if err := rows.Scan(&ns, &id); err != nil {
			return nil, err
		}
		out[ns] = id
	}
	return out, rows.Err()
}

// SetMount records (fileID != "") or forgets an attached namespace.
func (d *DB) SetMount(ns int64, fileID string) error {
	if fileID == "" {
		_, err := d.db.Exec(`DELETE FROM mounts WHERE ns_id = ?`, ns)
		return err
	}
	_, err := d.db.Exec(`INSERT INTO mounts (ns_id, file_id) VALUES (?, ?)
		ON CONFLICT (ns_id) DO UPDATE SET file_id = excluded.file_id`, ns, fileID)
	return err
}

// TakeSubtree removes and returns the Synced entries and hash-cache
// entries strictly under dir (a namespace path), with paths made relative
// to dir: what a folder that became a mount point hands over to its
// namespace's database (design.md §8.4).
func (d *DB) TakeSubtree(dir string) ([]SyncedEntry, map[string]IndexEntry, error) {
	synced, err := d.Synced()
	if err != nil {
		return nil, nil, err
	}
	index, err := d.Index()
	if err != nil {
		return nil, nil, err
	}
	dirLower := dbxpath.Lower(dir)
	var outS []SyncedEntry
	outI := map[string]IndexEntry{}
	err = d.tx(func(tx *sql.Tx) error {
		for id, e := range synced {
			if dbxpath.Lower(e.Path) == dirLower || !dbxpath.IsWithin(dbxpath.Lower(e.Path), dirLower) {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM synced WHERE file_id = ?`, id); err != nil {
				return err
			}
			e.Path = suffix(e.Path, dir)
			outS = append(outS, e)
		}
		for k, e := range index {
			if k == dirLower || !dbxpath.IsWithin(k, dirLower) {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM local_index WHERE path_lower = ?`, k); err != nil {
				return err
			}
			outI[suffix(k, dirLower)] = e
		}
		return nil
	})
	return outS, outI, err
}

// PutSyncedAll records many Synced entries at once.
func (d *DB) PutSyncedAll(entries []SyncedEntry) error {
	return d.tx(func(tx *sql.Tx) error {
		for _, e := range entries {
			if err := putSynced(tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetLocal forgets the Synced tree and the hash cache, so the next
// round compares both sides afresh: everything looks new on both sides,
// which never deletes anything (design.md §8.4).
func (d *DB) ResetLocal() error {
	return d.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM synced`); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM local_index`)
		return err
	})
}
