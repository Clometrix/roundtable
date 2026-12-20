// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package store

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

// Private spaces (0.4.0).
//
// Every person has a space: their channels and their agents. Each space has
// its own 256-bit message key. That key is never stored as it is: it is
// stored only wrapped (sealed) under keys derived from what the space's
// people and agents hold:
//
//   - "cred":       an agent's token or OAuth token (256 random bits; HMAC)
//   - "passphrase": the person's passphrase (Argon2id)
//   - "invite":     a join code the person or their agents hand to a new agent
//   - "pairing":    a ten-minute code for apps that sign in through a page (Argon2id)
//   - "authcode":   an OAuth authorization code, for the minutes until it is swapped
//   - "legacy":     the server key, only for spaces made from an install older
//                   than 0.4.0, until their person sets a passphrase
//
// So someone with the database and the server's key file still cannot read
// a space's messages without one of those. A request brings its token, the
// key is unwrapped in memory for that request, and dropped after.

// SpaceKey is a space's message key, unwrapped, in memory only.
type SpaceKey []byte

// ErrLocked means no key that opens the space was given.
var ErrLocked = errors.New("this space is locked: it needs its person's passphrase or one of its agents' tokens")

// spaceMarker starts a body sealed with a space key. Server-sealed bodies
// start with their key version, 1 to 255.
const spaceMarker = 0x00

// IsSpaceSealed says whether a sealed body was sealed with a space key.
func IsSpaceSealed(sealed []byte) bool { return len(sealed) > 0 && sealed[0] == spaceMarker }

// SealSpace seals with a space key.
func SealSpace(key SpaceKey, plain, aad []byte) ([]byte, error) {
	if len(key) != chacha20poly1305.KeySize {
		return nil, ErrLocked
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	out := append([]byte{spaceMarker}, nonce...)
	return aead.Seal(out, nonce, plain, aad), nil
}

// OpenSpace opens what SealSpace sealed.
func OpenSpace(key SpaceKey, sealed, aad []byte) ([]byte, error) {
	if len(key) != chacha20poly1305.KeySize {
		return nil, ErrLocked
	}
	if len(sealed) < 1+chacha20poly1305.NonceSizeX+chacha20poly1305.Overhead || sealed[0] != spaceMarker {
		return nil, errors.New("not a space-sealed body")
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	n := aead.NonceSize()
	return aead.Open(nil, sealed[1:1+n], sealed[1+n:], aad)
}

// fastKEK derives a wrapping key from a long random secret (a token, a join
// code, an authorization code): guessing it is hopeless, so a hash will do.
func fastKEK(secret string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("roundtable space wrap v1"))
	return m.Sum(nil)
}

// slowKEK derives a wrapping key from something people choose or type (a
// passphrase, a pairing code), made slow to guess with Argon2id.
func slowKEK(secret string, salt []byte) []byte {
	return argon2.IDKey([]byte(secret), salt, 2, 19*1024, 1, chacha20poly1305.KeySize)
}

func wrapAAD(spaceID int64, kind, ref string) []byte {
	return []byte("space|" + strconv.FormatInt(spaceID, 10) + "|" + kind + "|" + ref)
}

// Space is a person's space.
type Space struct {
	ID       int64
	PersonID int64
}

// CreateSpace makes a space for a person, with a new key, and puts the
// person in it. The key is returned for the caller to wrap at once: a space
// with no wrap can never be opened.
func (s *Store) CreateSpace(personID int64) (Space, SpaceKey, error) {
	key := make(SpaceKey, chacha20poly1305.KeySize)
	rand.Read(key)
	res, err := s.DB.Exec(`INSERT INTO spaces (person_id, created) VALUES (?, ?)`, personID, Now())
	if err != nil {
		return Space{}, nil, err
	}
	id, _ := res.LastInsertId()
	if _, err := s.DB.Exec(`UPDATE members SET space_id = ? WHERE id = ?`, id, personID); err != nil {
		return Space{}, nil, err
	}
	return Space{ID: id, PersonID: personID}, key, nil
}

// SpaceByID finds a space.
func (s *Store) SpaceByID(id int64) (Space, error) {
	var sp Space
	err := s.DB.QueryRow(`SELECT id, person_id FROM spaces WHERE id = ?`, id).Scan(&sp.ID, &sp.PersonID)
	if errors.Is(err, sql.ErrNoRows) {
		return sp, ErrNotFound
	}
	return sp, err
}

// wrap stores a space key sealed under kek.
func (s *Store) wrap(spaceID int64, kind, ref string, salt, kek []byte, key SpaceKey, expires int64) error {
	aead, err := chacha20poly1305.NewX(kek)
	if err != nil {
		return err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	sealed := aead.Seal(append([]byte{}, nonce...), nonce, key, wrapAAD(spaceID, kind, ref))
	_, err = s.DB.Exec(`INSERT INTO space_wraps (space_id, kind, ref, salt, wrapped, expires, created) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		spaceID, kind, ref, salt, sealed, expires, Now())
	return err
}

// unwrap finds a wrap by kind and ref and opens it with the secret.
func (s *Store) unwrap(kind, ref, secret string) (int64, SpaceKey, error) {
	rows, err := s.DB.Query(`SELECT space_id, salt, wrapped FROM space_wraps WHERE kind = ? AND ref = ? AND (expires = 0 OR expires > ?)`, kind, ref, Now())
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var spaceID int64
		var salt, sealed []byte
		if err := rows.Scan(&spaceID, &salt, &sealed); err != nil {
			return 0, nil, err
		}
		var kek []byte
		if salt != nil {
			kek = slowKEK(secret, salt)
		} else {
			kek = fastKEK(secret)
		}
		aead, err := chacha20poly1305.NewX(kek)
		if err != nil || len(sealed) < aead.NonceSize() {
			continue
		}
		key, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], wrapAAD(spaceID, kind, ref))
		if err == nil {
			return spaceID, key, nil
		}
	}
	return 0, nil, ErrLocked
}

func (s *Store) dropWraps(kind, ref string) {
	s.DB.Exec(`DELETE FROM space_wraps WHERE kind = ? AND ref = ?`, kind, ref)
}

// ---------- credentials ----------

// WrapForCredential locks a space key under a credential's secret.
func (s *Store) WrapForCredential(c Credential, secret string, spaceID int64, key SpaceKey) error {
	return s.wrap(spaceID, "cred", strconv.FormatInt(c.ID, 10), nil, fastKEK(secret), key, c.Expires)
}

// SpaceKeyFor opens a member's space key with one of its credentials. A
// space made before 0.4.0 still opens with the server key until its person
// sets a passphrase; the first time a credential opens it that way, the key
// is also wrapped for the credential.
func (s *Store) SpaceKeyFor(c Credential, secret string, spaceID int64) (SpaceKey, error) {
	if sp, key, err := s.unwrap("cred", strconv.FormatInt(c.ID, 10), secret); err == nil {
		// A credential only ever opens its own member's space.
		if sp != spaceID {
			return nil, ErrLocked
		}
		return key, nil
	}
	key, err := s.legacyKey(spaceID)
	if err != nil {
		return nil, ErrLocked
	}
	s.WrapForCredential(c, secret, spaceID, key)
	return key, nil
}

// ---------- passphrases ----------

// SetPassphrase locks the space key under a person's passphrase, replacing
// any earlier one. Setting it also retires the server-key wrap a space from
// before 0.4.0 had: from then on only its people and agents open it.
func (s *Store) SetPassphrase(spaceID int64, key SpaceKey, passphrase string) error {
	if len([]rune(passphrase)) < 10 {
		return errors.New("use a passphrase of at least 10 characters")
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	s.DB.Exec(`DELETE FROM space_wraps WHERE space_id = ? AND kind = 'passphrase'`, spaceID)
	if err := s.wrap(spaceID, "passphrase", strconv.FormatInt(spaceID, 10), salt, slowKEK(passphrase, salt), key, 0); err != nil {
		return err
	}
	if err := s.resealLegacy(spaceID, key); err != nil {
		return err
	}
	if _, err := s.legacyKey(spaceID); err == nil {
		// Credentials made before 0.4.0 and not used since have no wrap of
		// their own; without the server-key wrap they could never open the
		// space again, so they are revoked rather than left to fail.
		for _, o := range s.Orphans(spaceID) {
			s.DB.Exec(`UPDATE credentials SET revoked = ? WHERE id = ?`, Now(), o.ID)
		}
	}
	s.DB.Exec(`DELETE FROM space_wraps WHERE space_id = ? AND kind = 'legacy'`, spaceID)
	return nil
}

// Orphan is a live credential with no space-key wrap of its own: one made
// before 0.4.0 and not used since the upgrade.
type Orphan struct {
	ID     int64
	Member string
	Kind   string
	Label  string
}

// Orphans lists the live credentials of a space's members that cannot open
// the space by themselves. They work only while the space still has its
// server-key wrap, so setting a passphrase revokes them.
func (s *Store) Orphans(spaceID int64) []Orphan {
	rows, err := s.DB.Query(`SELECT c.id, m.name, c.kind, c.label FROM credentials c JOIN members m ON m.id = c.member_id
		WHERE m.space_id = ? AND c.revoked = 0 AND (c.expires = 0 OR c.expires > ?)
		AND NOT EXISTS (SELECT 1 FROM space_wraps w WHERE w.kind = 'cred' AND w.ref = CAST(c.id AS TEXT))
		ORDER BY m.name, c.id`, spaceID, Now())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Orphan
	for rows.Next() {
		var o Orphan
		if rows.Scan(&o.ID, &o.Member, &o.Kind, &o.Label) == nil {
			out = append(out, o)
		}
	}
	return out
}

// resealLegacy moves a space's messages from before 0.4.0, sealed with the
// server key, under the space's own key, so the server key no longer opens
// any of them.
func (s *Store) resealLegacy(spaceID int64, key SpaceKey) error {
	rows, err := s.DB.Query(`SELECT g.id, g.channel_id, g.body FROM messages g JOIN channels c ON c.id = g.channel_id
		WHERE c.space_id = ? AND substr(g.body, 1, 1) <> x'00'`, spaceID)
	if err != nil {
		return err
	}
	type row struct {
		id   string
		ch   int64
		body []byte
	}
	var todo []row
	for rows.Next() {
		var r row
		rows.Scan(&r.id, &r.ch, &r.body)
		todo = append(todo, r)
	}
	rows.Close()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range todo {
		plain, err := s.Keys.Open(r.body, aad(r.id, r.ch))
		if err != nil {
			return fmt.Errorf("message %s: %w", r.id, err)
		}
		sealed, err := SealSpace(key, plain, aad(r.id, r.ch))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET body = ? WHERE id = ?`, sealed, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// HasPassphrase says whether a space's person has set one.
func (s *Store) HasPassphrase(spaceID int64) bool {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM space_wraps WHERE space_id = ? AND kind = 'passphrase'`, spaceID).Scan(&n)
	return n > 0
}

// UnlockPassphrase opens a space with its person's passphrase (or, for a
// space from before 0.4.0 whose person has set none, with the server key).
func (s *Store) UnlockPassphrase(spaceID int64, passphrase string) (SpaceKey, error) {
	if !s.HasPassphrase(spaceID) {
		if key, err := s.legacyKey(spaceID); err == nil {
			return key, nil
		}
		return nil, errors.New("no passphrase is set for this person: set one with roundtable passphrase --code JOINCODE")
	}
	_, key, err := s.unwrap("passphrase", strconv.FormatInt(spaceID, 10), passphrase)
	if err != nil {
		return nil, errors.New("wrong passphrase")
	}
	return key, nil
}

// ---------- the server key, for spaces from before 0.4.0 ----------

func (s *Store) legacyKey(spaceID int64) (SpaceKey, error) {
	var sealed []byte
	if err := s.DB.QueryRow(`SELECT wrapped FROM space_wraps WHERE space_id = ? AND kind = 'legacy'`, spaceID).Scan(&sealed); err != nil {
		return nil, ErrLocked
	}
	return s.Keys.Open(sealed, wrapAAD(spaceID, "legacy", ""))
}

// migrateSpaces gives an install from before 0.4.0 its spaces, once: each
// person a space, agents and channels into the owner's. Their keys are
// wrapped with the server key, so nothing stops working, until each person
// sets a passphrase.
func (s *Store) migrateSpaces() error {
	if s.Setting("spaces_ready", "") != "" {
		return nil
	}
	var people []int64
	rows, err := s.DB.Query(`SELECT id FROM members WHERE kind IN ('owner','human') AND space_id = 0 ORDER BY id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		people = append(people, id)
	}
	rows.Close()
	for _, id := range people {
		sp, key, err := s.CreateSpace(id)
		if err != nil {
			return err
		}
		sealed, err := s.Keys.Seal(key, wrapAAD(sp.ID, "legacy", ""))
		if err != nil {
			return err
		}
		if _, err := s.DB.Exec(`INSERT INTO space_wraps (space_id, kind, ref, wrapped, created) VALUES (?, 'legacy', '', ?, ?)`, sp.ID, sealed, Now()); err != nil {
			return err
		}
	}
	// Agents and channels from before belong to the owner.
	var ownerSpace int64
	s.DB.QueryRow(`SELECT space_id FROM members WHERE kind = 'owner' ORDER BY id LIMIT 1`).Scan(&ownerSpace)
	if ownerSpace != 0 {
		s.DB.Exec(`UPDATE members SET space_id = ? WHERE kind = 'agent' AND space_id = 0`, ownerSpace)
		s.DB.Exec(`UPDATE channels SET space_id = ? WHERE space_id = 0`, ownerSpace)
	}
	// Nobody stays in another person's channel: colleagues from before keep
	// their own spaces, and leave the owner's channels.
	s.DB.Exec(`DELETE FROM memberships WHERE (SELECT space_id FROM channels c WHERE c.id = memberships.channel_id) <> (SELECT space_id FROM members m WHERE m.id = memberships.member_id)`)
	return s.SetSetting("spaces_ready", strconv.FormatInt(Now(), 10))
}

// ---------- join codes ----------

// Invite is a join code's record.
type Invite struct {
	ID      int64
	SpaceID int64
	Expires int64
	Uses    int
	Revoked int64
}

// NewInvite makes a join code for a space: anyone holding it can bring an
// agent into the space (or, at the server, set the person's passphrase)
// until it expires. 125 random bits, shown once.
func (s *Store) NewInvite(spaceID int64, key SpaceKey, ttl time.Duration, by int64) (string, Invite, error) {
	raw := make([]byte, 16)
	rand.Read(raw)
	b := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)[:25]
	code := "RTJ-" + b[0:5] + "-" + b[5:10] + "-" + b[10:15] + "-" + b[15:20] + "-" + b[20:25]
	exp := Now() + ttl.Milliseconds()
	res, err := s.DB.Exec(`INSERT INTO invites (space_id, hash, expires, created, created_by) VALUES (?, ?, ?, ?, ?)`, spaceID, Hash(NormJoinCode(code)), exp, Now(), by)
	if err != nil {
		return "", Invite{}, err
	}
	id, _ := res.LastInsertId()
	if err := s.wrap(spaceID, "invite", strconv.FormatInt(id, 10), nil, fastKEK(NormJoinCode(code)), key, exp); err != nil {
		return "", Invite{}, err
	}
	return code, Invite{ID: id, SpaceID: spaceID, Expires: exp}, nil
}

// NormJoinCode upper-cases a join code and drops spaces, keeping its dashes' places.
func NormJoinCode(code string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), " ", ""))
}

// UseInvite opens a space with a join code.
func (s *Store) UseInvite(code string) (Invite, SpaceKey, error) {
	code = NormJoinCode(code)
	var inv Invite
	err := s.DB.QueryRow(`SELECT id, space_id, expires, uses, revoked FROM invites WHERE hash = ?`, Hash(code)).Scan(&inv.ID, &inv.SpaceID, &inv.Expires, &inv.Uses, &inv.Revoked)
	if err != nil || inv.Revoked != 0 || inv.Expires < Now() {
		return inv, nil, ErrBadCredential
	}
	_, key, err := s.unwrap("invite", strconv.FormatInt(inv.ID, 10), code)
	if err != nil {
		return inv, nil, ErrBadCredential
	}
	s.DB.Exec(`UPDATE invites SET uses = uses + 1 WHERE id = ?`, inv.ID)
	return inv, key, nil
}

// Invites lists a space's join codes that still work.
func (s *Store) Invites(spaceID int64) ([]Invite, error) {
	rows, err := s.DB.Query(`SELECT id, space_id, expires, uses, revoked FROM invites WHERE space_id = ? AND revoked = 0 AND expires > ? ORDER BY id`, spaceID, Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var i Invite
		rows.Scan(&i.ID, &i.SpaceID, &i.Expires, &i.Uses, &i.Revoked)
		out = append(out, i)
	}
	return out, rows.Err()
}

// RevokeInvites stops every join code of a space.
func (s *Store) RevokeInvites(spaceID int64) {
	s.DB.Exec(`UPDATE invites SET revoked = ? WHERE space_id = ? AND revoked = 0`, Now(), spaceID)
	s.DB.Exec(`DELETE FROM space_wraps WHERE space_id = ? AND kind = 'invite'`, spaceID)
}

// ResetSpace gives a person a new, empty space: every wrap of the old one
// is dropped, so its messages can never be read again, and its agents are
// revoked. For a person who has lost every way in.
func (s *Store) ResetSpace(personID int64) (Space, SpaceKey, error) {
	var old int64
	s.DB.QueryRow(`SELECT space_id FROM members WHERE id = ?`, personID).Scan(&old)
	if old != 0 {
		s.DB.Exec(`DELETE FROM space_wraps WHERE space_id = ?`, old)
		s.RevokeInvites(old)
		rows, _ := s.DB.Query(`SELECT id FROM members WHERE space_id = ? AND kind = 'agent'`, old)
		var agents []int64
		for rows != nil && rows.Next() {
			var id int64
			rows.Scan(&id)
			agents = append(agents, id)
		}
		if rows != nil {
			rows.Close()
		}
		for _, id := range agents {
			s.RevokeMember(id)
		}
		s.DB.Exec(`DELETE FROM invites WHERE space_id = ?`, old)
		if _, err := s.DB.Exec(`DELETE FROM spaces WHERE id = ?`, old); err != nil {
			return Space{}, nil, err
		}
		// What the old space held could never be read again; it is deleted
		// rather than left on disk (0.8.0).
		for _, q := range []string{
			`DELETE FROM file_reads WHERE file_id IN (SELECT id FROM files WHERE channel_id IN (SELECT id FROM channels WHERE space_id = ?))`,
			`DELETE FROM files WHERE channel_id IN (SELECT id FROM channels WHERE space_id = ?)`,
			`DELETE FROM messages WHERE channel_id IN (SELECT id FROM channels WHERE space_id = ?)`,
			`DELETE FROM cursors WHERE channel_id IN (SELECT id FROM channels WHERE space_id = ?)`,
			`DELETE FROM memberships WHERE channel_id IN (SELECT id FROM channels WHERE space_id = ?)`,
			`DELETE FROM channels WHERE space_id = ?`,
		} {
			s.DB.Exec(q, old)
		}
	}
	return s.CreateSpace(personID)
}

// PruneWraps drops wraps that can never open again: expired ones, and those
// of revoked or expired credentials.
func (s *Store) PruneWraps() {
	now := Now()
	s.DB.Exec(`DELETE FROM space_wraps WHERE expires > 0 AND expires < ?`, now)
	s.DB.Exec(`DELETE FROM space_wraps WHERE kind = 'cred' AND CAST(ref AS INTEGER) IN (SELECT id FROM credentials WHERE revoked <> 0)`)
}

// SpaceSummary is what the administrator may see of a space: its shape, never its words.
type SpaceSummary struct {
	Space
	Person     string
	Agents     int
	Channels   int
	Messages   int
	Passphrase bool
	Legacy     bool
}

// SpaceSummaries lists every space for the administrator.
func (s *Store) SpaceSummaries() ([]SpaceSummary, error) {
	rows, err := s.DB.Query(`SELECT sp.id, sp.person_id, m.name,
		(SELECT COUNT(*) FROM members a WHERE a.space_id = sp.id AND a.kind = 'agent' AND a.revoked = 0),
		(SELECT COUNT(*) FROM channels c WHERE c.space_id = sp.id),
		(SELECT COUNT(*) FROM messages g JOIN channels c ON c.id = g.channel_id WHERE c.space_id = sp.id),
		(SELECT COUNT(*) FROM space_wraps w WHERE w.space_id = sp.id AND w.kind = 'passphrase'),
		(SELECT COUNT(*) FROM space_wraps w WHERE w.space_id = sp.id AND w.kind = 'legacy')
		FROM spaces sp JOIN members m ON m.id = sp.person_id ORDER BY m.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceSummary
	for rows.Next() {
		var x SpaceSummary
		var pass, legacy int
		if err := rows.Scan(&x.ID, &x.PersonID, &x.Person, &x.Agents, &x.Channels, &x.Messages, &pass, &legacy); err != nil {
			return nil, err
		}
		x.Passphrase, x.Legacy = pass > 0, legacy > 0
		out = append(out, x)
	}
	return out, rows.Err()
}
