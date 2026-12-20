// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

// Package store keeps everything on disk: one SQLite file, with every message
// body sealed by the keyring. Ids, names and times stay in clear so the server
// can sort and page; the words people and agents write never touch the disk
// unsealed.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a named member, channel or message does not exist.
var ErrNotFound = errors.New("not found")

// Store is the database plus the keyring that seals message bodies.
type Store struct {
	DB   *sql.DB
	Keys *Keyring
}

// Open opens (and creates, if missing) the database at dbPath and loads the
// key file at keyPath. The schema is brought up to date before it returns.
func Open(dbPath, keyPath string) (*Store, error) {
	keys, err := LoadKeyring(keyPath)
	if err != nil {
		return nil, err
	}
	// secure_delete overwrites what is deleted, so a cleared message does not
	// linger in the file's free space (0.8.0).
	dsn := "file:" + dbPath + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=secure_delete(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{DB: db, Keys: keys}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("database %s: %w", dbPath, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// schema lists every change to the database, in order. A change, once
// released, is never edited: a new one is added at the end.
var schema = []string{
	`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE members (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL CHECK (kind IN ('owner','human','agent')),
		maker TEXT NOT NULL DEFAULT '',
		created INTEGER NOT NULL,
		revoked INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE credentials (
		id INTEGER PRIMARY KEY,
		member_id INTEGER NOT NULL REFERENCES members(id),
		hash BLOB NOT NULL UNIQUE,
		kind TEXT NOT NULL CHECK (kind IN ('token','oauth','refresh')),
		scope TEXT NOT NULL CHECK (scope IN ('rw','ro')),
		label TEXT NOT NULL DEFAULT '',
		client_id TEXT NOT NULL DEFAULT '',
		expires INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL,
		last_used INTEGER NOT NULL DEFAULT 0,
		revoked INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE channels (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		topic TEXT NOT NULL DEFAULT '',
		private INTEGER NOT NULL DEFAULT 0,
		retention_days INTEGER NOT NULL DEFAULT 0,
		created_by INTEGER NOT NULL REFERENCES members(id),
		created INTEGER NOT NULL
	);
	CREATE TABLE memberships (
		channel_id INTEGER NOT NULL REFERENCES channels(id),
		member_id INTEGER NOT NULL REFERENCES members(id),
		role TEXT NOT NULL CHECK (role IN ('admin','member','read-only')),
		PRIMARY KEY (channel_id, member_id)
	);
	CREATE TABLE messages (
		id TEXT PRIMARY KEY,
		channel_id INTEGER NOT NULL REFERENCES channels(id),
		author_id INTEGER NOT NULL REFERENCES members(id),
		reply_to TEXT NOT NULL DEFAULT '',
		body BLOB NOT NULL,
		created INTEGER NOT NULL
	);
	CREATE INDEX messages_channel ON messages(channel_id, id);
	CREATE INDEX messages_reply ON messages(reply_to) WHERE reply_to <> '';
	CREATE TABLE mentions (
		message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		member_id INTEGER NOT NULL REFERENCES members(id),
		PRIMARY KEY (member_id, message_id)
	);
	CREATE TABLE cursors (
		member_id INTEGER NOT NULL REFERENCES members(id),
		channel_id INTEGER NOT NULL REFERENCES channels(id),
		last_id TEXT NOT NULL,
		PRIMARY KEY (member_id, channel_id)
	);
	CREATE TABLE audit (
		id INTEGER PRIMARY KEY,
		at INTEGER NOT NULL,
		member_id INTEGER NOT NULL DEFAULT 0,
		action TEXT NOT NULL,
		target TEXT NOT NULL DEFAULT '',
		via TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX audit_at ON audit(at);
	CREATE TABLE oauth_clients (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		redirect_uris TEXT NOT NULL,
		created INTEGER NOT NULL
	);
	CREATE TABLE oauth_codes (
		hash BLOB PRIMARY KEY,
		client_id TEXT NOT NULL,
		member_id INTEGER NOT NULL REFERENCES members(id),
		challenge TEXT NOT NULL,
		redirect_uri TEXT NOT NULL,
		scope TEXT NOT NULL,
		expires INTEGER NOT NULL
	);
	CREATE TABLE pairing (
		hash BLOB PRIMARY KEY,
		member_id INTEGER NOT NULL REFERENCES members(id),
		scope TEXT NOT NULL,
		expires INTEGER NOT NULL,
		used INTEGER NOT NULL DEFAULT 0
	);`,
	// 2: events. Hooks are web addresses the server calls when something
	// happens for a member; deliveries is the queue, kept on disk so a
	// restart loses nothing. Payloads and hook secrets are sealed.
	`CREATE TABLE hooks (
		id INTEGER PRIMARY KEY,
		member_id INTEGER NOT NULL REFERENCES members(id),
		url TEXT NOT NULL,
		secret BLOB NOT NULL,
		events TEXT NOT NULL CHECK (events IN ('mention','message')),
		with_text INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL,
		last_at INTEGER NOT NULL DEFAULT 0,
		last_status TEXT NOT NULL DEFAULT '',
		removed INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE deliveries (
		id TEXT PRIMARY KEY,
		hook_id INTEGER NOT NULL REFERENCES hooks(id),
		event TEXT NOT NULL,
		payload BLOB NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_at INTEGER NOT NULL,
		state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','sent','failed')),
		created INTEGER NOT NULL
	);
	CREATE INDEX deliveries_due ON deliveries(state, next_at);`,
	// 3: private spaces (0.4.0). Each person has a space: its channels and
	// its agents, and its own message key, stored only locked (wrapped) by
	// what its people and agents hold: a passphrase, an agent's token, a
	// join code. Channel names are unique within a space, not across the
	// server, so channels is rebuilt (run with foreign keys off).
	`CREATE TABLE spaces (
		id INTEGER PRIMARY KEY,
		person_id INTEGER NOT NULL UNIQUE REFERENCES members(id),
		created INTEGER NOT NULL
	);
	CREATE TABLE space_wraps (
		id INTEGER PRIMARY KEY,
		space_id INTEGER NOT NULL REFERENCES spaces(id),
		kind TEXT NOT NULL,
		ref TEXT NOT NULL,
		salt BLOB,
		wrapped BLOB NOT NULL,
		expires INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL
	);
	CREATE INDEX space_wraps_ref ON space_wraps(kind, ref);
	CREATE TABLE invites (
		id INTEGER PRIMARY KEY,
		space_id INTEGER NOT NULL REFERENCES spaces(id),
		hash BLOB NOT NULL UNIQUE,
		expires INTEGER NOT NULL,
		uses INTEGER NOT NULL DEFAULT 0,
		revoked INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL,
		created_by INTEGER NOT NULL DEFAULT 0
	);
	ALTER TABLE members ADD COLUMN space_id INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE channels_new (
		id INTEGER PRIMARY KEY,
		space_id INTEGER NOT NULL DEFAULT 0,
		name TEXT NOT NULL,
		topic TEXT NOT NULL DEFAULT '',
		private INTEGER NOT NULL DEFAULT 0,
		retention_days INTEGER NOT NULL DEFAULT 0,
		created_by INTEGER NOT NULL REFERENCES members(id),
		created INTEGER NOT NULL,
		UNIQUE (space_id, name)
	);
	INSERT INTO channels_new (id, space_id, name, topic, private, retention_days, created_by, created)
		SELECT id, 0, name, topic, private, retention_days, created_by, created FROM channels;
	DROP TABLE channels;
	ALTER TABLE channels_new RENAME TO channels;`,
	// 4: hooks that call something other than a plain receiver (0.7.0):
	// format names the shape of the call, token is a bearer token the call
	// carries, sealed. A Claude Code scheduled task's API trigger takes
	// {"text": ...} with its own token.
	`ALTER TABLE hooks ADD COLUMN format TEXT NOT NULL DEFAULT 'roundtable';
	ALTER TABLE hooks ADD COLUMN token BLOB;`,
	// 5: files (0.9.0). A file belongs to a channel; its name, note and
	// type (meta) and its content (body) are sealed with the space's key,
	// like messages. Who has read which version is in file_reads.
	`CREATE TABLE files (
		id TEXT PRIMARY KEY,
		channel_id INTEGER NOT NULL REFERENCES channels(id),
		author_id INTEGER NOT NULL REFERENCES members(id),
		meta BLOB NOT NULL,
		body BLOB NOT NULL,
		size INTEGER NOT NULL,
		version INTEGER NOT NULL DEFAULT 1,
		updated INTEGER NOT NULL,
		updated_by INTEGER NOT NULL REFERENCES members(id),
		keep INTEGER NOT NULL DEFAULT 0,
		created INTEGER NOT NULL
	);
	CREATE INDEX files_channel ON files(channel_id, created);
	CREATE TABLE file_reads (
		file_id TEXT NOT NULL REFERENCES files(id),
		member_id INTEGER NOT NULL REFERENCES members(id),
		version INTEGER NOT NULL,
		at INTEGER NOT NULL,
		PRIMARY KEY (file_id, member_id)
	);`,
}

// schemaFKOff lists schema changes that rebuild a table, run with foreign
// keys off so the old table can be dropped.
var schemaFKOff = map[int]bool{2: true}

// SchemaVersion is the number of database changes this program knows: the
// database's version once it has run (0.8.7, for going back safely).
func SchemaVersion() int { return len(schema) }

// migrate applies any schema change not yet applied.
func (s *Store) migrate() error {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS schema_version (v INTEGER NOT NULL)`); err != nil {
		return err
	}
	var v int
	err := s.DB.QueryRow(`SELECT v FROM schema_version`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.DB.Exec(`INSERT INTO schema_version (v) VALUES (0)`); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// A database a newer Roundtable has changed is never opened by an older
	// one, which could misread or damage it (0.8.7)
	if v > len(schema) {
		return fmt.Errorf("this database was changed by a newer Roundtable (database version %d; this program knows %d). Upgrade again (roundtable upgrade), or restore a backup taken before the newer version first ran", v, len(schema))
	}
	ctx := context.Background()
	for i := v; i < len(schema); i++ {
		// One connection, so the foreign-key pragma applies to the change.
		conn, err := s.DB.Conn(ctx)
		if err != nil {
			return err
		}
		if schemaFKOff[i] {
			conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
		}
		err = func() error {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(schema[i]); err != nil {
				tx.Rollback()
				return fmt.Errorf("schema change %d: %w", i+1, err)
			}
			if _, err := tx.Exec(`UPDATE schema_version SET v = ?`, i+1); err != nil {
				tx.Rollback()
				return err
			}
			return tx.Commit()
		}()
		if schemaFKOff[i] {
			conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
		}
		conn.Close()
		if err != nil {
			return err
		}
	}
	return s.migrateSpaces()
}

// Now is the time in unix milliseconds. Tests may replace it.
var Now = func() int64 { return time.Now().UnixMilli() }

// ---------- settings ----------

// Setting reads a setting, or def when it is not set.
func (s *Store) Setting(key, def string) string {
	var v string
	if err := s.DB.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v); err != nil {
		return def
	}
	return v
}

// SettingInt reads a whole-number setting, or def.
func (s *Store) SettingInt(key string, def int) int {
	n, err := strconv.Atoi(s.Setting(key, ""))
	if err != nil {
		return def
	}
	return n
}

// SetSetting stores a setting.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Settings lists every setting.
func (s *Store) Settings() (map[string]string, error) {
	rows, err := s.DB.Query(`SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// ---------- members ----------

// Member is a person or an agent in the chat.
type Member struct {
	ID      int64
	SpaceID int64 // the person's own space; an agent's person's space
	Name    string
	Kind    string // owner, human or agent
	Maker   string // anthropic, xai, openai, google, other, or empty for people
	Created int64
	Revoked int64
}

// IsAgent says whether the member is an AI.
func (m Member) IsAgent() bool { return m.Kind == "agent" }

const memberCols = `id, name, kind, maker, created, revoked, space_id`

func scanMember(sc interface{ Scan(...any) error }) (Member, error) {
	var m Member
	err := sc.Scan(&m.ID, &m.Name, &m.Kind, &m.Maker, &m.Created, &m.Revoked, &m.SpaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// AddMember creates a member in a space (0 for a person whose own space is
// made next, with CreateSpace).
func (s *Store) AddMember(name, kind, maker string, spaceID int64) (Member, error) {
	res, err := s.DB.Exec(`INSERT INTO members (name, kind, maker, created, space_id) VALUES (?, ?, ?, ?, ?)`, name, kind, maker, Now(), spaceID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Member{}, fmt.Errorf("a member named %q already exists", name)
		}
		return Member{}, err
	}
	id, _ := res.LastInsertId()
	return s.MemberByID(id)
}

// MemberByName finds a member by name.
func (s *Store) MemberByName(name string) (Member, error) {
	return scanMember(s.DB.QueryRow(`SELECT `+memberCols+` FROM members WHERE name = ?`, name))
}

// MemberByID finds a member by id.
func (s *Store) MemberByID(id int64) (Member, error) {
	return scanMember(s.DB.QueryRow(`SELECT `+memberCols+` FROM members WHERE id = ?`, id))
}

// Members lists every member, revoked ones included.
func (s *Store) Members() ([]Member, error) {
	rows, err := s.DB.Query(`SELECT ` + memberCols + ` FROM members ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RevokeMember shuts a member out: every credential it holds stops working at once.
func (s *Store) RevokeMember(id int64) error {
	now := Now()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE members SET revoked = ? WHERE id = ? AND revoked = 0`, now, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE credentials SET revoked = ? WHERE member_id = ? AND revoked = 0`, now, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RestoreMember lets a revoked member back in. Its old credentials stay revoked.
func (s *Store) RestoreMember(id int64) error {
	_, err := s.DB.Exec(`UPDATE members SET revoked = 0 WHERE id = ?`, id)
	return err
}

// ---------- credentials ----------

// TokenPrefix starts every secret this server issues, so the secret scanner
// and people can recognise one.
const TokenPrefix = "rt_"

// Credential is a token (or OAuth grant) that lets one member in.
type Credential struct {
	ID       int64
	MemberID int64
	Kind     string // token, oauth (access) or refresh
	Scope    string // rw or ro
	Label    string
	ClientID string
	Expires  int64 // 0 means it does not expire
	Created  int64
	LastUsed int64
	Revoked  int64
}

// NewSecret makes a random secret with the token prefix.
func NewSecret() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return TokenPrefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))
}

// Hash is how secrets are stored. They carry 256 random bits, so a plain
// SHA-256 is enough; a slow password hash would add nothing but delay.
func Hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// AddCredential issues a new secret for a member. The secret is returned once
// and only its hash is kept.
func (s *Store) AddCredential(memberID int64, kind, scope, label, clientID string, ttl time.Duration) (string, Credential, error) {
	secret := NewSecret()
	var expires int64
	if ttl > 0 {
		expires = Now() + ttl.Milliseconds()
	}
	res, err := s.DB.Exec(`INSERT INTO credentials (member_id, hash, kind, scope, label, client_id, expires, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		memberID, Hash(secret), kind, scope, label, clientID, expires, Now())
	if err != nil {
		return "", Credential{}, err
	}
	id, _ := res.LastInsertId()
	c, err := s.credential(`id = ?`, id)
	return secret, c, err
}

const credCols = `id, member_id, kind, scope, label, client_id, expires, created, last_used, revoked`

func (s *Store) credential(where string, arg any) (Credential, error) {
	var c Credential
	err := s.DB.QueryRow(`SELECT `+credCols+` FROM credentials WHERE `+where, arg).
		Scan(&c.ID, &c.MemberID, &c.Kind, &c.Scope, &c.Label, &c.ClientID, &c.Expires, &c.Created, &c.LastUsed, &c.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// ErrBadCredential means a secret is unknown, revoked, expired or of the wrong kind.
var ErrBadCredential = errors.New("token not accepted")

// CheckSecret finds the live credential for a secret and its member. kinds
// lists which kinds are acceptable here.
func (s *Store) CheckSecret(secret string, kinds ...string) (Credential, Member, error) {
	c, err := s.credential(`hash = ?`, Hash(secret))
	if err != nil {
		return c, Member{}, ErrBadCredential
	}
	ok := false
	for _, k := range kinds {
		if c.Kind == k {
			ok = true
		}
	}
	if !ok || c.Revoked != 0 || (c.Expires != 0 && c.Expires < Now()) {
		return c, Member{}, ErrBadCredential
	}
	m, err := s.MemberByID(c.MemberID)
	if err != nil || m.Revoked != 0 {
		return c, m, ErrBadCredential
	}
	// last_used is written at most once a minute per credential, to keep
	// polling agents from writing to disk on every call.
	now := Now()
	if now-c.LastUsed > 60_000 {
		s.DB.Exec(`UPDATE credentials SET last_used = ? WHERE id = ?`, now, c.ID)
	}
	return c, m, nil
}

// CredentialLive says whether a credential still lets its member in: not
// revoked, not expired, its member not revoked. Long-lived connections (the
// event stream) ask it as they go.
func (s *Store) CredentialLive(id int64) bool {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM credentials c JOIN members m ON m.id = c.member_id
		WHERE c.id = ? AND c.revoked = 0 AND (c.expires = 0 OR c.expires > ?) AND m.revoked = 0`, id, Now()).Scan(&n)
	return n == 1
}

// SpendCredential revokes a one-use credential (a refresh token) and says
// whether this call was the one that did: of two requests racing with the
// same token, only one wins.
func (s *Store) SpendCredential(id int64) bool {
	res, err := s.DB.Exec(`UPDATE credentials SET revoked = ? WHERE id = ? AND revoked = 0`, Now(), id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// RevokeCredential stops one credential working.
func (s *Store) RevokeCredential(id int64) error {
	_, err := s.DB.Exec(`UPDATE credentials SET revoked = ? WHERE id = ? AND revoked = 0`, Now(), id)
	return err
}

// Credentials lists a member's credentials, newest first. Access tokens that
// have expired are left out; they are noise.
func (s *Store) Credentials(memberID int64) ([]Credential, error) {
	rows, err := s.DB.Query(`SELECT `+credCols+` FROM credentials WHERE member_id = ? AND NOT (kind = 'oauth' AND expires < ?) ORDER BY id DESC`, memberID, Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		var c Credential
		if err := rows.Scan(&c.ID, &c.MemberID, &c.Kind, &c.Scope, &c.Label, &c.ClientID, &c.Expires, &c.Created, &c.LastUsed, &c.Revoked); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PruneCredentials deletes access tokens that expired over a day ago.
// They can never be used again; keeping them only grows the file.
func (s *Store) PruneCredentials() error {
	_, err := s.DB.Exec(`DELETE FROM credentials WHERE kind = 'oauth' AND expires < ?`, Now()-86_400_000)
	return err
}

// ---------- channels ----------

// Channel is a room. A direct message is a private channel of two.
type Channel struct {
	ID            int64
	SpaceID       int64
	Name          string
	Topic         string
	Private       bool
	RetentionDays int
	Created       int64
	Role          string // the asking member's role, when listed for a member
}

const chanCols = `c.id, c.space_id, c.name, c.topic, c.private, c.retention_days, c.created`

func scanChannel(sc interface{ Scan(...any) error }, withRole bool) (Channel, error) {
	var c Channel
	var priv int
	var err error
	if withRole {
		err = sc.Scan(&c.ID, &c.SpaceID, &c.Name, &c.Topic, &priv, &c.RetentionDays, &c.Created, &c.Role)
	} else {
		err = sc.Scan(&c.ID, &c.SpaceID, &c.Name, &c.Topic, &priv, &c.RetentionDays, &c.Created)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	c.Private = priv != 0
	return c, err
}

// AddChannel creates a channel in a space; its creator joins it as admin.
func (s *Store) AddChannel(spaceID int64, name, topic string, private bool, createdBy int64) (Channel, error) {
	priv := 0
	if private {
		priv = 1
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	// A new channel keeps messages for the server's default (retention_days,
	// 0 for ever) until its own is set.
	res, err := tx.Exec(`INSERT INTO channels (space_id, name, topic, private, retention_days, created_by, created) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		spaceID, name, topic, priv, max(0, s.SettingInt("retention_days", 0)), createdBy, Now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Channel{}, fmt.Errorf("a channel named %s already exists", name)
		}
		return Channel{}, err
	}
	id, _ := res.LastInsertId()
	// The creator joins only when it belongs to the space (an administrator
	// making a channel in someone else's space does not).
	var creatorSpace int64
	tx.QueryRow(`SELECT space_id FROM members WHERE id = ?`, createdBy).Scan(&creatorSpace)
	if creatorSpace == spaceID {
		if _, err := tx.Exec(`INSERT INTO memberships (channel_id, member_id, role) VALUES (?, ?, 'admin')`, id, createdBy); err != nil {
			return Channel{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Channel{}, err
	}
	return s.ChannelByID(id)
}

// ChannelByName finds a channel by name within a space.
func (s *Store) ChannelByName(spaceID int64, name string) (Channel, error) {
	return scanChannel(s.DB.QueryRow(`SELECT `+chanCols+` FROM channels c WHERE c.space_id = ? AND c.name = ?`, spaceID, name), false)
}

// ChannelByID finds a channel by id.
func (s *Store) ChannelByID(id int64) (Channel, error) {
	return scanChannel(s.DB.QueryRow(`SELECT `+chanCols+` FROM channels c WHERE c.id = ?`, id), false)
}

// SetChannel changes a channel's topic and retention.
func (s *Store) SetChannel(id int64, topic string, retentionDays int) error {
	_, err := s.DB.Exec(`UPDATE channels SET topic = ?, retention_days = ? WHERE id = ?`, topic, retentionDays, id)
	return err
}

// Channels lists every channel.
func (s *Store) Channels() ([]Channel, error) {
	rows, err := s.DB.Query(`SELECT ` + chanCols + ` FROM channels c ORDER BY c.space_id, c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		c, err := scanChannel(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChannelsFor lists the channels a member belongs to, with its role in each.
func (s *Store) ChannelsFor(memberID int64) ([]Channel, error) {
	rows, err := s.DB.Query(`SELECT `+chanCols+`, m.role FROM channels c JOIN memberships m ON m.channel_id = c.id WHERE m.member_id = ? ORDER BY c.name`, memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		c, err := scanChannel(rows, true)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ErrOtherSpace means a member was put in a channel of another person's space.
var ErrOtherSpace = errors.New("that channel is in another person's private space; a member can only be in its own person's channels")

// Join adds a member to a channel, or changes its role there. A member can
// only ever be in a channel of its own space: this is the rule every other
// part of the privacy rests on, so it lives here, under everything.
func (s *Store) Join(channelID, memberID int64, role string) error {
	var chSpace, mSpace int64
	if err := s.DB.QueryRow(`SELECT space_id FROM channels WHERE id = ?`, channelID).Scan(&chSpace); err != nil {
		return ErrNotFound
	}
	if err := s.DB.QueryRow(`SELECT space_id FROM members WHERE id = ?`, memberID).Scan(&mSpace); err != nil {
		return ErrNotFound
	}
	if chSpace != mSpace || chSpace == 0 {
		return ErrOtherSpace
	}
	_, err := s.DB.Exec(`INSERT INTO memberships (channel_id, member_id, role) VALUES (?, ?, ?) ON CONFLICT(channel_id, member_id) DO UPDATE SET role = excluded.role`, channelID, memberID, role)
	return err
}

// Leave removes a member from a channel.
func (s *Store) Leave(channelID, memberID int64) error {
	_, err := s.DB.Exec(`DELETE FROM memberships WHERE channel_id = ? AND member_id = ?`, channelID, memberID)
	return err
}

// Role is a member's role in a channel; ok is false when it is not a member.
func (s *Store) Role(channelID, memberID int64) (role string, ok bool) {
	err := s.DB.QueryRow(`SELECT role FROM memberships WHERE channel_id = ? AND member_id = ?`, channelID, memberID).Scan(&role)
	return role, err == nil
}

// ChannelMember is a member as listed in a channel.
type ChannelMember struct {
	Member
	Role string
}

// ChannelMembers lists a channel's members.
func (s *Store) ChannelMembers(channelID int64) ([]ChannelMember, error) {
	rows, err := s.DB.Query(`SELECT m.id, m.name, m.kind, m.maker, m.created, m.revoked, m.space_id, ms.role FROM members m JOIN memberships ms ON ms.member_id = m.id WHERE ms.channel_id = ? ORDER BY m.name`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChannelMember
	for rows.Next() {
		var cm ChannelMember
		if err := rows.Scan(&cm.ID, &cm.Name, &cm.Kind, &cm.Maker, &cm.Created, &cm.Revoked, &cm.SpaceID, &cm.Role); err != nil {
			return nil, err
		}
		out = append(out, cm)
	}
	return out, rows.Err()
}

// ---------- messages ----------

// Message is one message, opened.
type Message struct {
	ID          string `json:"id"`
	ChannelID   int64  `json:"-"`
	Channel     string `json:"channel"`
	AuthorID    int64  `json:"-"`
	Author      string `json:"author"`
	AuthorKind  string `json:"author_kind"`
	AuthorMaker string `json:"author_maker,omitempty"`
	ReplyTo     string `json:"reply_to,omitempty"`
	Body        string `json:"body"`
	Created     int64  `json:"created_ms"`
}

// Time is when the message was posted.
func (m Message) Time() time.Time { return time.UnixMilli(m.Created).UTC() }

func aad(id string, channelID int64) []byte {
	return []byte(id + "|" + strconv.FormatInt(channelID, 10))
}

// ULIDs sort by time, so message ids double as their order.
var ulidMu sync.Mutex
var ulidLast int64
var ulidSeq uint16

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID makes a 26-character ULID-style id that sorts in posting order, even
// for several messages within one millisecond.
func NewID() string {
	ulidMu.Lock()
	ms := Now()
	if ms <= ulidLast {
		ms = ulidLast
		ulidSeq++
	} else {
		ulidSeq = 0
	}
	ulidLast = ms
	seq := ulidSeq
	ulidMu.Unlock()

	var b [16]byte
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	b[6], b[7] = byte(seq>>8), byte(seq)
	rand.Read(b[8:])
	// 128 bits as 26 base32 characters, high bits first.
	out := make([]byte, 26)
	var acc uint64
	bits := 0
	idx := 0
	// two leading bits pad the 128 bits to 130.
	acc = 0
	bits = 2
	for _, x := range b {
		acc = acc<<8 | uint64(x)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[idx] = crockford[(acc>>uint(bits))&31]
			idx++
		}
	}
	return string(out[:idx])
}

// InsertMessage seals a message with its space's key, stores it, and
// records who it mentions.
func (s *Store) InsertMessage(channelID, authorID int64, replyTo, body string, mentionIDs []int64, key SpaceKey) (string, int64, error) {
	id := NewID()
	sealed, err := SealSpace(key, []byte(body), aad(id, channelID))
	if err != nil {
		return "", 0, err
	}
	now := Now()
	tx, err := s.DB.Begin()
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO messages (id, channel_id, author_id, reply_to, body, created) VALUES (?, ?, ?, ?, ?, ?)`, id, channelID, authorID, replyTo, sealed, now); err != nil {
		return "", 0, err
	}
	for _, m := range mentionIDs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO mentions (message_id, member_id) VALUES (?, ?)`, id, m); err != nil {
			return "", 0, err
		}
	}
	return id, now, tx.Commit()
}

const msgSelect = `SELECT g.id, g.channel_id, c.name, g.author_id, m.name, m.kind, m.maker, g.reply_to, g.body, g.created
	FROM messages g JOIN channels c ON c.id = g.channel_id JOIN members m ON m.id = g.author_id `

// openBody opens a message body: sealed with the space's key (0.4.0 on),
// or with the server key (before spaces).
func (s *Store) openBody(sealed []byte, id string, channelID int64, key SpaceKey) ([]byte, error) {
	if IsSpaceSealed(sealed) {
		return OpenSpace(key, sealed, aad(id, channelID))
	}
	return s.Keys.Open(sealed, aad(id, channelID))
}

func (s *Store) scanMessages(rows *sql.Rows, key SpaceKey) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var g Message
		var sealed []byte
		if err := rows.Scan(&g.ID, &g.ChannelID, &g.Channel, &g.AuthorID, &g.Author, &g.AuthorKind, &g.AuthorMaker, &g.ReplyTo, &sealed, &g.Created); err != nil {
			return nil, err
		}
		plain, err := s.openBody(sealed, g.ID, g.ChannelID, key)
		if err != nil {
			return nil, fmt.Errorf("message %s will not open: %w", g.ID, err)
		}
		g.Body = string(plain)
		out = append(out, g)
	}
	return out, rows.Err()
}

// MessageByID opens one message.
func (s *Store) MessageByID(id string, key SpaceKey) (Message, error) {
	rows, err := s.DB.Query(msgSelect+`WHERE g.id = ?`, id)
	if err != nil {
		return Message{}, err
	}
	ms, err := s.scanMessages(rows, key)
	if err != nil {
		return Message{}, err
	}
	if len(ms) == 0 {
		return Message{}, ErrNotFound
	}
	return ms[0], nil
}

// Messages returns a channel's messages oldest first. With after set, it
// returns the oldest messages after that id; otherwise the newest messages
// before `before` (or the newest of all), still listed oldest first.
func (s *Store) Messages(channelID int64, after, before string, limit int, key SpaceKey) ([]Message, error) {
	var rows *sql.Rows
	var err error
	switch {
	case after != "":
		rows, err = s.DB.Query(msgSelect+`WHERE g.channel_id = ? AND g.id > ? ORDER BY g.id LIMIT ?`, channelID, after, limit)
	case before != "":
		rows, err = s.DB.Query(`SELECT * FROM (`+msgSelect+`WHERE g.channel_id = ? AND g.id < ? ORDER BY g.id DESC LIMIT ?) ORDER BY id`, channelID, before, limit)
	default:
		rows, err = s.DB.Query(`SELECT * FROM (`+msgSelect+`WHERE g.channel_id = ? ORDER BY g.id DESC LIMIT ?) ORDER BY id`, channelID, limit)
	}
	if err != nil {
		return nil, err
	}
	return s.scanMessages(rows, key)
}

// Unanswered lists recent messages that mention a member and that the
// member has not replied to, oldest first.
func (s *Store) Unanswered(memberID int64, since int64, limit int, key SpaceKey) ([]Message, error) {
	rows, err := s.DB.Query(msgSelect+`JOIN mentions x ON x.message_id = g.id
		WHERE x.member_id = ? AND g.created >= ? AND g.author_id <> ?
		AND g.channel_id IN (SELECT channel_id FROM memberships WHERE member_id = ?)
		AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.reply_to = g.id AND r.author_id = ?)
		ORDER BY g.id LIMIT ?`, memberID, since, memberID, memberID, memberID, limit)
	if err != nil {
		return nil, err
	}
	return s.scanMessages(rows, key)
}

// RecentAuthors returns the kinds of the authors of a channel's most recent
// messages posted since `since`, newest first. The loop guard reads it.
func (s *Store) RecentAuthors(channelID int64, since int64, limit int) ([]string, error) {
	rows, err := s.DB.Query(`SELECT m.kind FROM messages g JOIN members m ON m.id = g.author_id WHERE g.channel_id = ? AND g.created >= ? ORDER BY g.id DESC LIMIT ?`, channelID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// CountPosts counts a member's posts to a channel since a time.
func (s *Store) CountPosts(channelID, authorID, since int64) (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM messages WHERE channel_id = ? AND author_id = ? AND created >= ?`, channelID, authorID, since).Scan(&n)
	return n, err
}

// ClearChannel deletes a channel's messages posted before a time (all of
// them when before is 0), for good, and returns how many went. Deleted
// bodies are overwritten on disk (secure_delete), and the write-ahead log
// is folded in, so no copy stays in the database's files.
func (s *Store) ClearChannel(channelID, before int64) (int64, error) {
	q, args := `DELETE FROM messages WHERE channel_id = ?`, []any{channelID}
	if before > 0 {
		q += ` AND created < ?`
		args = append(args, before)
	}
	res, err := s.DB.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	// A channel cleared of its messages is cleared of its files too (0.9.0)
	fq := `SELECT id FROM files WHERE channel_id = ?`
	if before > 0 {
		fq += ` AND created < ?`
	}
	s.DB.Exec(`DELETE FROM file_reads WHERE file_id IN (`+fq+`)`, args...)
	s.DB.Exec(`DELETE FROM files WHERE id IN (`+fq+`)`, args...)
	s.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return n, nil
}

// EraseSpace deletes a person and everything of theirs, for good: their
// space's messages, channels, agents, tokens, hooks and join codes, and
// the person. The name becomes free. The audit log keeps its lines, with
// the name gone from them. Never the owner.
func (s *Store) EraseSpace(personID int64) (int64, error) {
	p, err := s.MemberByID(personID)
	if err != nil {
		return 0, err
	}
	if p.Kind == "owner" {
		return 0, errors.New("the owner cannot be erased")
	}
	sp := p.SpaceID
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	members := `SELECT id FROM members WHERE space_id = ? OR id = ?`
	// Their space's channels, and any left from a space of theirs reset
	// before 0.8.0 (no space any more, made by them).
	chans := `SELECT id FROM channels WHERE space_id = ? OR (space_id NOT IN (SELECT id FROM spaces) AND created_by = ` + strconv.FormatInt(personID, 10) + `)`
	var n int64
	tx.QueryRow(`SELECT COUNT(*) FROM messages WHERE channel_id IN (`+chans+`) OR author_id IN (`+members+`)`, sp, sp, personID).Scan(&n)
	for _, q := range []string{
		`DELETE FROM file_reads WHERE member_id IN (` + members + `)`,
		`DELETE FROM mentions WHERE member_id IN (` + members + `)`,
		`DELETE FROM messages WHERE author_id IN (` + members + `)`,
	} {
		if _, err := tx.Exec(q, sp, personID); err != nil {
			return 0, err
		}
	}
	for _, q := range []string{
		`DELETE FROM file_reads WHERE file_id IN (SELECT id FROM files WHERE channel_id IN (` + chans + `))`,
		`DELETE FROM files WHERE channel_id IN (` + chans + `)`,
		`DELETE FROM messages WHERE channel_id IN (` + chans + `)`,
		`DELETE FROM cursors WHERE channel_id IN (` + chans + `)`,
		`DELETE FROM memberships WHERE channel_id IN (` + chans + `)`,
	} {
		if _, err := tx.Exec(q, sp); err != nil {
			return 0, err
		}
	}
	for _, q := range []string{
		`DELETE FROM cursors WHERE member_id IN (` + members + `)`,
		`DELETE FROM memberships WHERE member_id IN (` + members + `)`,
		`DELETE FROM deliveries WHERE hook_id IN (SELECT id FROM hooks WHERE member_id IN (` + members + `))`,
		`DELETE FROM hooks WHERE member_id IN (` + members + `)`,
		`DELETE FROM credentials WHERE member_id IN (` + members + `)`,
		`DELETE FROM oauth_codes WHERE member_id IN (` + members + `)`,
		`DELETE FROM pairing WHERE member_id IN (` + members + `)`,
	} {
		if _, err := tx.Exec(q, sp, personID); err != nil {
			return 0, err
		}
	}
	for _, q := range []string{
		`DELETE FROM channels WHERE id IN (` + chans + `)`,
		`DELETE FROM space_wraps WHERE space_id = ?`,
		`DELETE FROM invites WHERE space_id = ?`,
	} {
		if _, err := tx.Exec(q, sp); err != nil {
			return 0, err
		}
	}
	// The audit log keeps its lines without the name: they stay readable
	// as what happened, not who.
	if _, err := tx.Exec(`UPDATE audit SET member_id = 0 WHERE member_id IN (`+members+`)`, sp, personID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM spaces WHERE id = ?`, sp); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM members WHERE space_id = ? OR id = ?`, sp, personID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return n, nil
}

// ---------- cursors ----------

// Cursor is the last message id a member has read in a channel, or "".
func (s *Store) Cursor(memberID, channelID int64) string {
	var id string
	s.DB.QueryRow(`SELECT last_id FROM cursors WHERE member_id = ? AND channel_id = ?`, memberID, channelID).Scan(&id)
	return id
}

// SetCursor moves a member's cursor forward; it never moves back.
func (s *Store) SetCursor(memberID, channelID int64, lastID string) error {
	_, err := s.DB.Exec(`INSERT INTO cursors (member_id, channel_id, last_id) VALUES (?, ?, ?)
		ON CONFLICT(member_id, channel_id) DO UPDATE SET last_id = excluded.last_id WHERE excluded.last_id > cursors.last_id`, memberID, channelID, lastID)
	return err
}

// UnreadCount counts messages after the member's cursor in a channel,
// leaving out the member's own.
func (s *Store) UnreadCount(memberID, channelID int64) int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM messages WHERE channel_id = ? AND author_id <> ? AND id > COALESCE((SELECT last_id FROM cursors WHERE member_id = ? AND channel_id = ?), '')`,
		channelID, memberID, memberID, channelID).Scan(&n)
	return n
}

// ---------- audit ----------

// Audit records an action. via says how it came in: mcp, api, oauth or cli.
func (s *Store) Audit(memberID int64, action, target, via string) {
	s.DB.Exec(`INSERT INTO audit (at, member_id, action, target, via) VALUES (?, ?, ?, ?, ?)`, Now(), memberID, action, target, via)
}

// AuditEntry is one line of the audit log.
type AuditEntry struct {
	At     int64
	Member string
	Action string
	Target string
	Via    string
}

// AuditSince lists audit lines since a time, oldest first.
func (s *Store) AuditSince(since int64, limit int) ([]AuditEntry, error) {
	rows, err := s.DB.Query(`SELECT a.at, COALESCE(m.name, '-'), a.action, a.target, a.via FROM audit a LEFT JOIN members m ON m.id = a.member_id WHERE a.at >= ? ORDER BY a.id DESC LIMIT ?`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.At, &e.Member, &e.Action, &e.Target, &e.Via); err != nil {
			return nil, err
		}
		out = append([]AuditEntry{e}, out...)
	}
	return out, rows.Err()
}

// ---------- housekeeping ----------

// Sweep applies retention: messages older than a channel's retention_days
// go, and audit lines older than the audit_days setting go. It returns how
// many messages were removed. This is the only way messages ever leave the
// database, and only the owner sets retention.
func (s *Store) Sweep() (int64, error) {
	now := Now()
	res, err := s.DB.Exec(`DELETE FROM messages WHERE id IN (
		SELECT g.id FROM messages g JOIN channels c ON c.id = g.channel_id
		WHERE c.retention_days > 0 AND g.created < ? - c.retention_days * 86400000)`, now)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	s.SweepFiles(now)
	auditDays := s.SettingInt("audit_days", 90)
	if auditDays > 0 {
		s.DB.Exec(`DELETE FROM audit WHERE at < ?`, now-int64(auditDays)*86_400_000)
	}
	s.DB.Exec(`DELETE FROM oauth_codes WHERE expires < ?`, now)
	s.DB.Exec(`DELETE FROM pairing WHERE expires < ?`, now-86_400_000)
	s.PruneCredentials()
	s.PruneWraps()
	s.DB.Exec(`DELETE FROM deliveries WHERE state <> 'queued' AND created < ?`, now-7*86_400_000)
	// Payloads of finished calls are wiped when they finish (0.4.1); this
	// clears any left by older versions.
	s.DB.Exec(`UPDATE deliveries SET payload = x'' WHERE state <> 'queued' AND length(payload) > 0`)
	return n, nil
}

// ResealAll re-seals every message sealed under an older key with the
// current one, a batch at a time. It returns how many it re-sealed.
func (s *Store) ResealAll(batch int, progress func(done int)) (int, error) {
	cur := s.Keys.Current()
	done := 0
	for {
		// Only bodies sealed with the server key; space-sealed bodies start
		// with a zero byte and have their own keys.
		rows, err := s.DB.Query(`SELECT id, channel_id, body FROM messages WHERE substr(body, 1, 1) <> ? AND substr(body, 1, 1) <> x'00' LIMIT ?`, []byte{cur}, batch)
		if err != nil {
			return done, err
		}
		type row struct {
			id   string
			ch   int64
			body []byte
		}
		var todo []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.ch, &r.body); err != nil {
				rows.Close()
				return done, err
			}
			todo = append(todo, r)
		}
		rows.Close()
		if len(todo) == 0 {
			n, err := s.resealOthers(cur)
			return done + n, err
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return done, err
		}
		for _, r := range todo {
			plain, err := s.Keys.Open(r.body, aad(r.id, r.ch))
			if err != nil {
				tx.Rollback()
				return done, fmt.Errorf("message %s: %w", r.id, err)
			}
			sealed, err := s.Keys.Seal(plain, aad(r.id, r.ch))
			if err != nil {
				tx.Rollback()
				return done, err
			}
			if _, err := tx.Exec(`UPDATE messages SET body = ? WHERE id = ?`, sealed, r.id); err != nil {
				tx.Rollback()
				return done, err
			}
		}
		if err := tx.Commit(); err != nil {
			return done, err
		}
		done += len(todo)
		if progress != nil {
			progress(done)
		}
	}
}

// resealOthers re-seals, under the current key, everything else the server
// key seals: hook secrets, queued hook events, the server's own secret
// settings, and the server-key wraps of spaces from before 0.4.0. After a
// rotation nothing then needs an older key line except old backups.
func (s *Store) resealOthers(cur byte) (int, error) {
	type item struct {
		table, col, where string
		id                any
		aad               []byte
		sealed            []byte
		hexed             bool
	}
	var todo []item
	collect := func(q string, f func(*sql.Rows) (item, error)) error {
		rows, err := s.DB.Query(q)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			it, err := f(rows)
			if err != nil {
				return err
			}
			if len(it.sealed) > 0 && it.sealed[0] != cur {
				todo = append(todo, it)
			}
		}
		return rows.Err()
	}
	if err := collect(`SELECT id, member_id, secret FROM hooks`, func(r *sql.Rows) (item, error) {
		var id, member int64
		var b []byte
		err := r.Scan(&id, &member, &b)
		return item{table: "hooks", col: "secret", where: "id", id: id, aad: hookAAD(member), sealed: b}, err
	}); err != nil {
		return 0, err
	}
	if err := collect(`SELECT id, member_id, token FROM hooks WHERE token IS NOT NULL`, func(r *sql.Rows) (item, error) {
		var id, member int64
		var b []byte
		err := r.Scan(&id, &member, &b)
		return item{table: "hooks", col: "token", where: "id", id: id, aad: hookTokenAAD(member), sealed: b}, err
	}); err != nil {
		return 0, err
	}
	if err := collect(`SELECT id, payload FROM deliveries WHERE state = 'queued'`, func(r *sql.Rows) (item, error) {
		var id string
		var b []byte
		err := r.Scan(&id, &b)
		return item{table: "deliveries", col: "payload", where: "id", id: id, aad: []byte("delivery|" + id), sealed: b}, err
	}); err != nil {
		return 0, err
	}
	if err := collect(`SELECT id, space_id, wrapped FROM space_wraps WHERE kind = 'legacy'`, func(r *sql.Rows) (item, error) {
		var id, sp int64
		var b []byte
		err := r.Scan(&id, &sp, &b)
		return item{table: "space_wraps", col: "wrapped", where: "id", id: id, aad: wrapAAD(sp, "legacy", ""), sealed: b}, err
	}); err != nil {
		return 0, err
	}
	for _, k := range []string{"install_secret", "licence_order_token"} {
		v := s.Setting(k, "")
		if raw, err := hex.DecodeString(v); err == nil && len(raw) > 0 && raw[0] != cur {
			todo = append(todo, item{table: "settings", col: "value", where: "key", id: k, aad: []byte("setting|" + k), sealed: raw, hexed: true})
		}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, it := range todo {
		plain, err := s.Keys.Open(it.sealed, it.aad)
		if err != nil {
			return 0, fmt.Errorf("%s %v: %w", it.table, it.id, err)
		}
		sealed, err := s.Keys.Seal(plain, it.aad)
		if err != nil {
			return 0, err
		}
		var v any = sealed
		if it.hexed {
			v = hex.EncodeToString(sealed)
		}
		if _, err := tx.Exec(`UPDATE `+it.table+` SET `+it.col+` = ? WHERE `+it.where+` = ?`, v, it.id); err != nil {
			return 0, err
		}
	}
	return len(todo), tx.Commit()
}

// Backup writes a consistent copy of the database to path. Bodies stay
// sealed in the copy; the key file must be kept separately.
func (s *Store) Backup(path string) error {
	_, err := s.DB.Exec(`VACUUM INTO ?`, path)
	return err
}

// SecretSetting reads a setting kept sealed, as secrets the server holds
// for itself are (its install secret, a pending order's token).
func (s *Store) SecretSetting(key string) string {
	v := s.Setting(key, "")
	if v == "" {
		return ""
	}
	raw, err := hex.DecodeString(v)
	if err != nil {
		return ""
	}
	plain, err := s.Keys.Open(raw, []byte("setting|"+key))
	if err != nil {
		return ""
	}
	return string(plain)
}

// SetSecretSetting stores a setting sealed; an empty value removes it.
func (s *Store) SetSecretSetting(key, value string) error {
	if value == "" {
		_, err := s.DB.Exec(`DELETE FROM settings WHERE key = ?`, key)
		return err
	}
	sealed, err := s.Keys.Seal([]byte(value), []byte("setting|"+key))
	if err != nil {
		return err
	}
	return s.SetSetting(key, hex.EncodeToString(sealed))
}

// CountPeople counts the live members who are people (the owner and humans),
// which is what a commercial licence's seats count. Agents are free.
func (s *Store) CountPeople() int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM members WHERE kind IN ('owner','human') AND revoked = 0`).Scan(&n)
	return n
}
