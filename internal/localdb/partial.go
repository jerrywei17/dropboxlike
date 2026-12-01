package localdb

import (
	"database/sql"
	"errors"
	"time"
)

// Partial is a download in progress in the sync root's .sync-tmp, kept so
// it can resume (design.md §7.6).
type Partial struct {
	FileID string
	Rev    int64
	// Name is the file's name in .sync-tmp.
	Name string
	// Done are the hashes of the blocks written and verified so far.
	Done    [][]byte
	Updated time.Time
}

const hashLen = 32

// Partial returns the download in progress of fileID, or nil.
func (d *DB) Partial(fileID string) (*Partial, error) {
	p := &Partial{FileID: fileID}
	var done []byte
	var ms int64
	err := d.db.QueryRow(`SELECT rev, name, done, updated_ms FROM partial_downloads WHERE file_id = ?`, fileID).
		Scan(&p.Rev, &p.Name, &done, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for i := 0; i+hashLen <= len(done); i += hashLen {
		p.Done = append(p.Done, done[i:i+hashLen:i+hashLen])
	}
	p.Updated = time.UnixMilli(ms)
	return p, nil
}

// PutPartial stores a download's progress, replacing any earlier one of
// the same file.
func (d *DB) PutPartial(p Partial) error {
	done := make([]byte, 0, len(p.Done)*hashLen)
	for _, h := range p.Done {
		if len(h) != hashLen {
			return errors.New("localdb: block hash must be 32 bytes")
		}
		done = append(done, h...)
	}
	_, err := d.db.Exec(`
		INSERT INTO partial_downloads (file_id, rev, name, done, updated_ms) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (file_id) DO UPDATE SET rev = excluded.rev, name = excluded.name,
			done = excluded.done, updated_ms = excluded.updated_ms`,
		p.FileID, p.Rev, p.Name, done, time.Now().UnixMilli())
	return err
}

// DeletePartial forgets a download in progress.
func (d *DB) DeletePartial(fileID string) error {
	_, err := d.db.Exec(`DELETE FROM partial_downloads WHERE file_id = ?`, fileID)
	return err
}

// Partials lists every download in progress.
func (d *DB) Partials() ([]Partial, error) {
	rows, err := d.db.Query(`SELECT file_id FROM partial_downloads ORDER BY file_id`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Partial, 0, len(ids))
	for _, id := range ids {
		p, err := d.Partial(id)
		if err != nil {
			return nil, err
		}
		if p != nil {
			out = append(out, *p)
		}
	}
	return out, nil
}
