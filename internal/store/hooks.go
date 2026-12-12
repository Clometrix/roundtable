// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package store

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
)

// Hook is a web address the server calls when something happens for a member.
type Hook struct {
	ID         int64
	MemberID   int64
	Member     string
	URL        string
	Events     string // mention: only messages naming the member; message: every message in its channels
	WithText   bool   // include the message text in the event
	Format     string // roundtable: the event as JSON, signed; claude-routine: a Claude Code scheduled task's API trigger
	Created    int64
	LastAt     int64
	LastStatus string
}

func hookAAD(memberID int64) []byte { return []byte("hook-secret|" + strconv.FormatInt(memberID, 10)) }

func hookTokenAAD(memberID int64) []byte {
	return []byte("hook-token|" + strconv.FormatInt(memberID, 10))
}

// SetHookCall makes a hook call in another format, with a bearer token the
// call carries (sealed with the server key, as hook secrets are).
func (s *Store) SetHookCall(h Hook, format, token string) error {
	var sealed []byte
	if token != "" {
		var err error
		if sealed, err = s.Keys.Seal([]byte(token), hookTokenAAD(h.MemberID)); err != nil {
			return err
		}
	}
	_, err := s.DB.Exec(`UPDATE hooks SET format = ?, token = ? WHERE id = ?`, format, sealed, h.ID)
	return err
}

// HookToken opens a hook's bearer token, or "" when it has none.
func (s *Store) HookToken(h Hook) (string, error) {
	var sealed []byte
	if err := s.DB.QueryRow(`SELECT token FROM hooks WHERE id = ?`, h.ID).Scan(&sealed); err != nil || sealed == nil {
		return "", err
	}
	b, err := s.Keys.Open(sealed, hookTokenAAD(h.MemberID))
	return string(b), err
}

// AddHook stores a hook and returns its signing secret, shown once.
func (s *Store) AddHook(memberID int64, url, events string, withText bool) (Hook, string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Hook{}, "", err
	}
	secret := "whsec_" + hex.EncodeToString(raw)
	sealed, err := s.Keys.Seal([]byte(secret), hookAAD(memberID))
	if err != nil {
		return Hook{}, "", err
	}
	wt := 0
	if withText {
		wt = 1
	}
	res, err := s.DB.Exec(`INSERT INTO hooks (member_id, url, secret, events, with_text, created) VALUES (?, ?, ?, ?, ?, ?)`, memberID, url, sealed, events, wt, Now())
	if err != nil {
		return Hook{}, "", err
	}
	id, _ := res.LastInsertId()
	hs, err := s.hooks(`h.id = ?`, id)
	if err != nil || len(hs) == 0 {
		return Hook{}, "", err
	}
	return hs[0], secret, nil
}

func (s *Store) hooks(where string, args ...any) ([]Hook, error) {
	rows, err := s.DB.Query(`SELECT h.id, h.member_id, m.name, h.url, h.events, h.with_text, h.created, h.last_at, h.last_status, h.format
		FROM hooks h JOIN members m ON m.id = h.member_id WHERE h.removed = 0 AND `+where+` ORDER BY h.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hook
	for rows.Next() {
		var h Hook
		var wt int
		if err := rows.Scan(&h.ID, &h.MemberID, &h.Member, &h.URL, &h.Events, &wt, &h.Created, &h.LastAt, &h.LastStatus, &h.Format); err != nil {
			return nil, err
		}
		h.WithText = wt != 0
		out = append(out, h)
	}
	return out, rows.Err()
}

// Hooks lists every live hook.
func (s *Store) Hooks() ([]Hook, error) { return s.hooks(`1 = 1`) }

// HookByID finds a live hook.
func (s *Store) HookByID(id int64) (Hook, error) {
	hs, err := s.hooks(`h.id = ?`, id)
	if err != nil {
		return Hook{}, err
	}
	if len(hs) == 0 {
		return Hook{}, ErrNotFound
	}
	return hs[0], nil
}

// HooksForChannel lists the live hooks of a channel's live members.
func (s *Store) HooksForChannel(channelID int64) ([]Hook, error) {
	return s.hooks(`h.member_id IN (SELECT ms.member_id FROM memberships ms JOIN members x ON x.id = ms.member_id WHERE ms.channel_id = ? AND x.revoked = 0)`, channelID)
}

// RemoveHook stops a hook; anything still queued for it is dropped.
func (s *Store) RemoveHook(id int64) error {
	if _, err := s.DB.Exec(`UPDATE hooks SET removed = ? WHERE id = ?`, Now(), id); err != nil {
		return err
	}
	_, err := s.DB.Exec(`UPDATE deliveries SET state = 'failed', payload = x'' WHERE hook_id = ? AND state = 'queued'`, id)
	return err
}

// HookSecret opens a hook's signing secret.
func (s *Store) HookSecret(h Hook) (string, error) {
	var sealed []byte
	if err := s.DB.QueryRow(`SELECT secret FROM hooks WHERE id = ?`, h.ID).Scan(&sealed); err != nil {
		return "", err
	}
	b, err := s.Keys.Open(sealed, hookAAD(h.MemberID))
	return string(b), err
}

// SetHookStatus records the result of the latest call to a hook.
func (s *Store) SetHookStatus(id int64, status string) {
	s.DB.Exec(`UPDATE hooks SET last_at = ?, last_status = ? WHERE id = ?`, Now(), status, id)
}

// Delivery is one queued call to a hook.
type Delivery struct {
	ID       string
	HookID   int64
	Event    string
	Payload  []byte
	Attempts int
}

// QueueDelivery adds a call to the queue, sealed, due now.
func (s *Store) QueueDelivery(hookID int64, event string, payload []byte) error {
	id := NewID()
	sealed, err := s.Keys.Seal(payload, []byte("delivery|"+id))
	if err != nil {
		return err
	}
	now := Now()
	_, err = s.DB.Exec(`INSERT INTO deliveries (id, hook_id, event, payload, next_at, created) VALUES (?, ?, ?, ?, ?, ?)`, id, hookID, event, sealed, now, now)
	return err
}

// DueDeliveries returns queued calls whose time has come, oldest first.
func (s *Store) DueDeliveries(limit int) ([]Delivery, error) {
	rows, err := s.DB.Query(`SELECT id, hook_id, event, payload, attempts FROM deliveries WHERE state = 'queued' AND next_at <= ? ORDER BY id LIMIT ?`, Now(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		var d Delivery
		var sealed []byte
		if err := rows.Scan(&d.ID, &d.HookID, &d.Event, &sealed, &d.Attempts); err != nil {
			return nil, err
		}
		if d.Payload, err = s.Keys.Open(sealed, []byte("delivery|"+d.ID)); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// Claim each call for a minute before it is sent, so that two
	// dispatchers (two server processes on one database, say) never send
	// the same event twice.
	now := Now()
	claimed := out[:0]
	for _, d := range out {
		res, err := s.DB.Exec(`UPDATE deliveries SET next_at = ? WHERE id = ? AND state = 'queued' AND next_at <= ?`, now+60_000, d.ID, now)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			claimed = append(claimed, d)
		}
	}
	return claimed, nil
}

// FinishDelivery marks a call sent, or failed for good. Its payload is
// wiped at once: an event can carry a message's text, sealed only with the
// server key while it waits, and nothing needs it once it is done.
func (s *Store) FinishDelivery(id string, ok bool) {
	state := "failed"
	if ok {
		state = "sent"
	}
	s.DB.Exec(`UPDATE deliveries SET state = ?, attempts = attempts + 1, payload = x'' WHERE id = ?`, state, id)
}

// RetryDelivery puts a call back in the queue for later.
func (s *Store) RetryDelivery(id string, at int64) {
	s.DB.Exec(`UPDATE deliveries SET attempts = attempts + 1, next_at = ? WHERE id = ?`, at, id)
}

// QueuedFor counts calls still waiting for a hook.
func (s *Store) QueuedFor(hookID int64) int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM deliveries WHERE hook_id = ? AND state = 'queued'`, hookID).Scan(&n)
	return n
}

// SealedMessage is a message as stored, for a reader that holds its own key.
type SealedMessage struct {
	Message
	SpaceID int64
	Sealed  []byte
}

// MessagesSince returns messages in any channel with ids after `after`,
// oldest first, still sealed: the live event stream opens each with the key
// of the subscriber it is for.
func (s *Store) MessagesSince(after string, limit int) ([]SealedMessage, error) {
	rows, err := s.DB.Query(`SELECT g.id, g.channel_id, c.name, c.space_id, g.author_id, m.name, m.kind, m.maker, g.reply_to, g.body, g.created
		FROM messages g JOIN channels c ON c.id = g.channel_id JOIN members m ON m.id = g.author_id WHERE g.id > ? ORDER BY g.id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SealedMessage
	for rows.Next() {
		var g SealedMessage
		if err := rows.Scan(&g.ID, &g.ChannelID, &g.Channel, &g.SpaceID, &g.AuthorID, &g.Author, &g.AuthorKind, &g.AuthorMaker, &g.ReplyTo, &g.Sealed, &g.Created); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Open opens a sealed message with its space's key.
func (s *Store) Open(g SealedMessage, key SpaceKey) (Message, error) {
	plain, err := s.openBody(g.Sealed, g.ID, g.ChannelID, key)
	if err != nil {
		return Message{}, err
	}
	m := g.Message
	m.Body = string(plain)
	return m, nil
}

// NewestMessageID is the id of the latest message anywhere, or "".
func (s *Store) NewestMessageID() string {
	var id string
	s.DB.QueryRow(`SELECT COALESCE(MAX(id), '') FROM messages`).Scan(&id)
	return id
}

// MentionedIn lists the member ids a message mentions.
func (s *Store) MentionedIn(messageID string) map[int64]bool {
	out := map[int64]bool{}
	rows, err := s.DB.Query(`SELECT member_id FROM mentions WHERE message_id = ?`, messageID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}
