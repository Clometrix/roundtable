// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// OAuthClient is an AI app that registered itself to sign in, such as
// claude.ai or ChatGPT. Registering gives it nothing: a person must still
// approve it with a pairing code from the server.
type OAuthClient struct {
	ID           string
	Name         string
	RedirectURIs []string
}

// AddOAuthClient records a registered client and returns its new id.
func (s *Store) AddOAuthClient(name string, redirects []string) (string, error) {
	id := "client_" + strings.TrimPrefix(NewSecret(), TokenPrefix)[:24]
	b, _ := json.Marshal(redirects)
	_, err := s.DB.Exec(`INSERT INTO oauth_clients (id, name, redirect_uris, created) VALUES (?, ?, ?, ?)`, id, name, string(b), Now())
	return id, err
}

// OAuthClientByID finds a registered client.
func (s *Store) OAuthClientByID(id string) (OAuthClient, error) {
	var c OAuthClient
	var raw string
	err := s.DB.QueryRow(`SELECT id, name, redirect_uris FROM oauth_clients WHERE id = ?`, id).Scan(&c.ID, &c.Name, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	json.Unmarshal([]byte(raw), &c.RedirectURIs)
	return c, nil
}

// CountOAuthClients counts registered clients, to cap them.
func (s *Store) CountOAuthClients() int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM oauth_clients`).Scan(&n)
	return n
}

// pairAlphabet leaves out letters people confuse (I, L, O, U).
const pairAlphabet = "ABCDEFGHJKMNPQRSTVWXYZ0123456789"

// NormPairCode upper-cases a pairing code and drops spaces and dashes.
func NormPairCode(code string) string {
	// People read O as 0 and I or L as 1; the alphabet has only the digits.
	code = strings.NewReplacer("O", "0", "I", "1", "L", "1").Replace(strings.ToUpper(code))
	var b strings.Builder
	for _, r := range code {
		if strings.ContainsRune(pairAlphabet, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NewPairing makes a one-use pairing code for a member, good for ttl, and
// locks the member's space key under it. The code is shown once, to the
// person (or agent) who asked for it.
func (s *Store) NewPairing(memberID int64, scope string, ttl time.Duration, spaceID int64, key SpaceKey) (string, error) {
	raw := make([]byte, 10)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	code := make([]byte, 10)
	for i, x := range raw {
		code[i] = pairAlphabet[int(x)%len(pairAlphabet)]
	}
	exp := Now() + ttl.Milliseconds()
	if _, err := s.DB.Exec(`INSERT INTO pairing (hash, member_id, scope, expires) VALUES (?, ?, ?, ?)`, Hash(string(code)), memberID, scope, exp); err != nil {
		return "", err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	if err := s.wrap(spaceID, "pairing", hex.EncodeToString(Hash(string(code))), salt, slowKEK(string(code), salt), key, exp); err != nil {
		return "", err
	}
	return string(code[:5]) + "-" + string(code[5:]), nil
}

// UsePairing spends a pairing code, returning its member, scope and the
// member's space key.
func (s *Store) UsePairing(code string) (int64, string, SpaceKey, error) {
	norm := NormPairCode(code)
	h := Hash(norm)
	var member int64
	var scope string
	err := s.DB.QueryRow(`SELECT member_id, scope FROM pairing WHERE hash = ? AND used = 0 AND expires > ?`, h, Now()).Scan(&member, &scope)
	if err != nil {
		return 0, "", nil, ErrBadCredential
	}
	res, err := s.DB.Exec(`UPDATE pairing SET used = ? WHERE hash = ? AND used = 0`, Now(), h)
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		return 0, "", nil, ErrBadCredential
	}
	ref := hex.EncodeToString(h)
	_, key, err := s.unwrap("pairing", ref, norm)
	s.dropWraps("pairing", ref)
	if err != nil {
		return 0, "", nil, ErrBadCredential
	}
	return member, scope, key, nil
}

// AuthCode is a short-lived OAuth authorization code.
type AuthCode struct {
	SpaceID     int64
	Key         SpaceKey // filled by UseAuthCode
	ClientID    string
	MemberID    int64
	Challenge   string
	RedirectURI string
	Scope       string
}

// NewAuthCode stores an authorization code and returns it.
func (s *Store) NewAuthCode(a AuthCode) (string, error) {
	code := NewSecret()
	exp := Now() + 600_000
	if _, err := s.DB.Exec(`INSERT INTO oauth_codes (hash, client_id, member_id, challenge, redirect_uri, scope, expires) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		Hash(code), a.ClientID, a.MemberID, a.Challenge, a.RedirectURI, a.Scope, exp); err != nil {
		return "", err
	}
	if err := s.wrap(a.SpaceID, "authcode", hex.EncodeToString(Hash(code)), nil, fastKEK(code), a.Key, exp); err != nil {
		return "", err
	}
	return code, nil
}

// UseAuthCode spends an authorization code; each works once, within ten
// minutes (the most OAuth allows). Two minutes was too short: claude.ai shows
// a confirmation screen between the sign-in and the swap, and a code that
// died while it waited failed the connection (0.1.1).
func (s *Store) UseAuthCode(code string) (AuthCode, error) {
	h := Hash(code)
	var a AuthCode
	tx, err := s.DB.Begin()
	if err != nil {
		return a, err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT client_id, member_id, challenge, redirect_uri, scope FROM oauth_codes WHERE hash = ? AND expires > ?`, h, Now()).
		Scan(&a.ClientID, &a.MemberID, &a.Challenge, &a.RedirectURI, &a.Scope)
	if err != nil {
		return a, ErrBadCredential
	}
	if _, err := tx.Exec(`DELETE FROM oauth_codes WHERE hash = ?`, h); err != nil {
		return a, err
	}
	if err := tx.Commit(); err != nil {
		return a, err
	}
	ref := hex.EncodeToString(h)
	a.SpaceID, a.Key, err = s.unwrap("authcode", ref, code)
	s.dropWraps("authcode", ref)
	if err != nil {
		return a, ErrBadCredential
	}
	return a, nil
}
