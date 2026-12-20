// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// File is a file shared in a channel (0.9.0): what is known about it
// without its content. Name, Note and Type are opened from the sealed meta.
type File struct {
	ID          string     `json:"id"`
	ChannelID   int64      `json:"-"`
	Channel     string     `json:"channel"`
	Name        string     `json:"name"`
	Note        string     `json:"note,omitempty"`
	Type        string     `json:"type"`
	Size        int64      `json:"size"`
	Version     int        `json:"version"`
	AuthorID    int64      `json:"-"`
	Author      string     `json:"author"`
	UpdatedByID int64      `json:"-"`
	UpdatedBy   string     `json:"updated_by"`
	Updated     int64      `json:"updated_ms"`
	Created     int64      `json:"created_ms"`
	Keep        bool       `json:"keep"`
	Expires     int64      `json:"expires_ms,omitempty"`
	ReadBy      []FileRead `json:"read_by"`
}

// FileRead is who opened a file, which version and when.
type FileRead struct {
	Member  string `json:"member"`
	Version int    `json:"version"`
	At      int64  `json:"at_ms"`
}

type fileMeta struct {
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
	Type string `json:"type"`
}

// ErrNoFile is a file that does not exist.
var ErrNoFile = errors.New("no such file")

func fileAAD(id string, channelID int64, part string) []byte {
	return []byte("file|" + id + "|" + strconv.FormatInt(channelID, 10) + "|" + part)
}

// FileDays is how long a file is kept after its last update unless kept
// for good: the file_days setting, 30 by default, 0 for never.
func (s *Store) FileDays() int { return s.SettingInt("file_days", 30) }

// InsertFile seals and stores a new file.
func (s *Store) InsertFile(channelID, authorID int64, name, note, typ string, content []byte, keep bool, key SpaceKey) (File, error) {
	id := NewID()
	meta, err := json.Marshal(fileMeta{Name: name, Note: note, Type: typ})
	if err != nil {
		return File{}, err
	}
	sm, err := SealSpace(key, meta, fileAAD(id, channelID, "meta"))
	if err != nil {
		return File{}, err
	}
	sb, err := SealSpace(key, content, fileAAD(id, channelID, "body"))
	if err != nil {
		return File{}, err
	}
	now := Now()
	k := 0
	if keep {
		k = 1
	}
	if _, err := s.DB.Exec(`INSERT INTO files (id, channel_id, author_id, meta, body, size, version, updated, updated_by, keep, created)
		VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`, id, channelID, authorID, sm, sb, len(content), now, authorID, k, now); err != nil {
		return File{}, err
	}
	return s.FileByID(id, key)
}

// UpdateFile replaces a file's content (and its note, when one is given),
// raising its version and recording who did it.
func (s *Store) UpdateFile(id string, by int64, note *string, content []byte, keep *bool, key SpaceKey) (File, error) {
	f, err := s.FileByID(id, key)
	if err != nil {
		return File{}, err
	}
	sets := `updated = ?, updated_by = ?`
	args := []any{Now(), by}
	if content != nil {
		sb, err := SealSpace(key, content, fileAAD(id, f.ChannelID, "body"))
		if err != nil {
			return File{}, err
		}
		sets += `, body = ?, size = ?, version = version + 1`
		args = append(args, sb, len(content))
	}
	if note != nil {
		meta, _ := json.Marshal(fileMeta{Name: f.Name, Note: *note, Type: f.Type})
		sm, err := SealSpace(key, meta, fileAAD(id, f.ChannelID, "meta"))
		if err != nil {
			return File{}, err
		}
		sets += `, meta = ?`
		args = append(args, sm)
	}
	if keep != nil {
		k := 0
		if *keep {
			k = 1
		}
		sets += `, keep = ?`
		args = append(args, k)
	}
	args = append(args, id)
	if _, err := s.DB.Exec(`UPDATE files SET `+sets+` WHERE id = ?`, args...); err != nil {
		return File{}, err
	}
	return s.FileByID(id, key)
}

const fileSelect = `SELECT f.id, f.channel_id, c.name, f.meta, f.size, f.version, f.author_id, a.name, f.updated_by, u.name, f.updated, f.created, f.keep
	FROM files f JOIN channels c ON c.id = f.channel_id JOIN members a ON a.id = f.author_id JOIN members u ON u.id = f.updated_by `

func (s *Store) scanFiles(rows *sql.Rows, key SpaceKey) ([]File, error) {
	defer rows.Close()
	days := int64(s.FileDays())
	var out []File
	for rows.Next() {
		var f File
		var meta []byte
		var keep int
		if err := rows.Scan(&f.ID, &f.ChannelID, &f.Channel, &meta, &f.Size, &f.Version, &f.AuthorID, &f.Author, &f.UpdatedByID, &f.UpdatedBy, &f.Updated, &f.Created, &keep); err != nil {
			return nil, err
		}
		plain, err := OpenSpace(key, meta, fileAAD(f.ID, f.ChannelID, "meta"))
		if err != nil {
			return nil, fmt.Errorf("file %s will not open: %w", f.ID, err)
		}
		var m fileMeta
		json.Unmarshal(plain, &m)
		f.Name, f.Note, f.Type = m.Name, m.Note, m.Type
		f.Keep = keep == 1
		if !f.Keep && days > 0 {
			f.Expires = f.Updated + days*86_400_000
		}
		f.ReadBy = []FileRead{}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].ReadBy = s.fileReads(out[i].ID)
	}
	return out, nil
}

func (s *Store) fileReads(id string) []FileRead {
	out := []FileRead{}
	rows, err := s.DB.Query(`SELECT m.name, r.version, r.at FROM file_reads r JOIN members m ON m.id = r.member_id WHERE r.file_id = ? ORDER BY r.at`, id)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r FileRead
		if rows.Scan(&r.Member, &r.Version, &r.At) == nil {
			out = append(out, r)
		}
	}
	return out
}

// FileByID opens what is known about one file, without its content.
func (s *Store) FileByID(id string, key SpaceKey) (File, error) {
	rows, err := s.DB.Query(fileSelect+`WHERE f.id = ?`, id)
	if err != nil {
		return File{}, err
	}
	fs, err := s.scanFiles(rows, key)
	if err != nil {
		return File{}, err
	}
	if len(fs) == 0 {
		return File{}, ErrNoFile
	}
	return fs[0], nil
}

// FileContent opens a file's content.
func (s *Store) FileContent(f File, key SpaceKey) ([]byte, error) {
	var sealed []byte
	if err := s.DB.QueryRow(`SELECT body FROM files WHERE id = ?`, f.ID).Scan(&sealed); err != nil {
		return nil, ErrNoFile
	}
	return OpenSpace(key, sealed, fileAAD(f.ID, f.ChannelID, "body"))
}

// MarkFileRead records that a member opened a file's current version.
func (s *Store) MarkFileRead(id string, memberID int64, version int) {
	s.DB.Exec(`INSERT INTO file_reads (file_id, member_id, version, at) VALUES (?, ?, ?, ?)
		ON CONFLICT (file_id, member_id) DO UPDATE SET version = excluded.version, at = excluded.at`, id, memberID, version, Now())
}

// Files lists a channel's files, newest first.
func (s *Store) Files(channelID int64, limit int, key SpaceKey) ([]File, error) {
	rows, err := s.DB.Query(fileSelect+`WHERE f.channel_id = ? ORDER BY f.created DESC LIMIT ?`, channelID, limit)
	if err != nil {
		return nil, err
	}
	return s.scanFiles(rows, key)
}

// DeleteFile removes a file and who read it.
func (s *Store) DeleteFile(id string) error {
	s.DB.Exec(`DELETE FROM file_reads WHERE file_id = ?`, id)
	res, err := s.DB.Exec(`DELETE FROM files WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoFile
	}
	return nil
}

// SpaceFileBytes is how much a space's files take, in bytes.
func (s *Store) SpaceFileBytes(spaceID int64) int64 {
	var n sql.NullInt64
	s.DB.QueryRow(`SELECT SUM(f.size) FROM files f JOIN channels c ON c.id = f.channel_id WHERE c.space_id = ?`, spaceID).Scan(&n)
	return n.Int64
}

// FileTotals is how many files the server holds and how much they take.
func (s *Store) FileTotals() (count int64, bytes int64) {
	var b sql.NullInt64
	s.DB.QueryRow(`SELECT COUNT(*), SUM(size) FROM files`).Scan(&count, &b)
	return count, b.Int64
}

// SweepFiles deletes files not updated for file_days and not kept, then
// gives the space back to the disk once enough has been freed. It returns
// how many went.
func (s *Store) SweepFiles(now int64) int64 {
	var n int64
	if days := s.FileDays(); days > 0 {
		cut := now - int64(days)*86_400_000
		s.DB.Exec(`DELETE FROM file_reads WHERE file_id IN (SELECT id FROM files WHERE keep = 0 AND updated < ?)`, cut)
		if res, err := s.DB.Exec(`DELETE FROM files WHERE keep = 0 AND updated < ?`, cut); err == nil {
			n, _ = res.RowsAffected()
		}
	}
	s.Compact()
	return n
}

// Compact gives freed pages back to the disk when more than 32 MB lie
// free: SQLite reuses them anyway, so this is only for a file that has
// shrunk a lot.
func (s *Store) Compact() {
	var free, size int64
	s.DB.QueryRow(`PRAGMA freelist_count`).Scan(&free)
	s.DB.QueryRow(`PRAGMA page_size`).Scan(&size)
	if free*size > 32<<20 {
		s.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		s.DB.Exec(`VACUUM`)
	}
}
