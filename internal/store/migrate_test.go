// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpgradeFrom020 builds a database as 0.2.0 left it (no spaces, bodies
// sealed with the server key), then opens it with this version: the owner's
// space takes the old channels and agents, old messages still open, an old
// token still works and gets its own wrap, and a passphrase retires the
// server-key wrap.
func TestUpgradeFrom020(t *testing.T) {
	dir := t.TempDir()
	line, _ := NewKeyLine(1)
	keyPath := filepath.Join(dir, "key")
	os.WriteFile(keyPath, []byte(line), 0o640)
	dbPath := filepath.Join(dir, "rt.db")

	// 0.2.0's database: its two schema changes, and its data.
	keys, _ := LoadKeyring(keyPath)
	db, _ := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	db.Exec(`CREATE TABLE schema_version (v INTEGER NOT NULL)`)
	db.Exec(`INSERT INTO schema_version (v) VALUES (2)`)
	for _, ch := range schema[:2] {
		if _, err := db.Exec(ch); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec(`INSERT INTO members (id, name, kind, maker, created) VALUES (1, 'randy', 'owner', '', 1), (2, 'claude', 'agent', 'anthropic', 1), (3, 'alice', 'human', '', 1)`)
	db.Exec(`INSERT INTO channels (id, name, created_by, created) VALUES (1, '#general', 1, 1)`)
	db.Exec(`INSERT INTO memberships (channel_id, member_id, role) VALUES (1, 1, 'admin'), (1, 2, 'member'), (1, 3, 'member')`)
	sealed, _ := keys.Seal([]byte("an old message"), aad("01OLD00000000000000000000A", 1))
	db.Exec(`INSERT INTO messages (id, channel_id, author_id, body, created) VALUES ('01OLD00000000000000000000A', 1, 1, ?, 1)`, sealed)
	tok := NewSecret()
	db.Exec(`INSERT INTO credentials (member_id, hash, kind, scope, created) VALUES (2, ?, 'token', 'rw', 1)`, Hash(tok))
	idle := NewSecret() // never used after the upgrade
	db.Exec(`INSERT INTO credentials (member_id, hash, kind, scope, label, created) VALUES (2, ?, 'token', 'rw', 'idle', 1)`, Hash(idle))
	db.Exec(`INSERT INTO settings (key, value) VALUES ('owner', 'randy')`)
	db.Close()

	s, err := Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner, _ := s.MemberByName("randy")
	claude, _ := s.MemberByName("claude")
	alice, _ := s.MemberByName("alice")
	if owner.SpaceID == 0 || claude.SpaceID != owner.SpaceID || alice.SpaceID == 0 || alice.SpaceID == owner.SpaceID {
		t.Fatalf("spaces: owner %d, claude %d, alice %d", owner.SpaceID, claude.SpaceID, alice.SpaceID)
	}
	g, err := s.ChannelByName(owner.SpaceID, "#general")
	if err != nil {
		t.Fatal("the old #general is not in the owner's space")
	}
	if _, ok := s.Role(g.ID, alice.ID); ok {
		t.Fatal("alice stayed in the owner's channel")
	}

	// The old token opens the owner's space (and gets its own wrap).
	cred, m, err := s.CheckSecret(tok, "token")
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.SpaceKeyFor(cred, tok, m.SpaceID)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := s.Messages(g.ID, "", "", 10, key)
	if err != nil || len(ms) != 1 || ms[0].Body != "an old message" {
		t.Fatalf("old message: %v %v", ms, err)
	}
	// A new message is sealed with the space key, and both open together.
	if _, _, err := s.InsertMessage(g.ID, owner.ID, "", "a new message", nil, key); err != nil {
		t.Fatal(err)
	}
	if ms, err := s.Messages(g.ID, "", "", 10, key); err != nil || len(ms) != 2 {
		t.Fatalf("both: %v %v", ms, err)
	}

	// A passphrase retires the server-key wrap; the token still opens it,
	// and the token never used since the upgrade is revoked, not left to
	// fail with a locked space.
	if o := s.Orphans(owner.SpaceID); len(o) != 1 || o[0].Label != "idle" {
		t.Fatalf("orphans before the passphrase: %+v", o)
	}
	if err := s.SetPassphrase(owner.SpaceID, key, "randy's passphrase"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.legacyKey(owner.SpaceID); err == nil {
		t.Fatal("the server-key wrap outlived the passphrase")
	}
	if _, err := s.SpaceKeyFor(cred, tok, m.SpaceID); err != nil {
		t.Fatal("the old token stopped opening the space after the passphrase was set")
	}
	if _, _, err := s.CheckSecret(idle, "token"); err == nil {
		t.Fatal("the idle token from before 0.4.0 was not revoked")
	}
	if o := s.Orphans(owner.SpaceID); len(o) != 0 {
		t.Fatalf("orphans after: %+v", o)
	}
	if _, err := s.Messages(g.ID, "", "", 10, nil); err == nil {
		t.Fatal("the space opened with no key")
	}
	// The message from before was moved under the space key: the server
	// key alone opens nothing in the space now.
	var body []byte
	s.DB.QueryRow(`SELECT body FROM messages WHERE id = '01OLD00000000000000000000A'`).Scan(&body)
	if !IsSpaceSealed(body) {
		t.Fatal("the old message is still sealed with the server key")
	}
	if ms, err := s.Messages(g.ID, "", "", 10, key); err != nil || len(ms) != 2 || (ms[0].Body != "an old message" && ms[1].Body != "an old message") {
		t.Fatalf("after resealing: %v %v", ms, err)
	}
}

// TestWrapStaysInItsSpace: a credential's wrap opens only the space it was
// made for, whatever space it is asked for.
func TestWrapStaysInItsSpace(t *testing.T) {
	dir := t.TempDir()
	line, _ := NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	s, err := Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, _ := s.AddMember("a", "owner", "", 0)
	b, _ := s.AddMember("b", "human", "", 0)
	spA, keyA, _ := s.CreateSpace(a.ID)
	spB, _, _ := s.CreateSpace(b.ID)
	tok, cred, _ := s.AddCredential(a.ID, "token", "rw", "", "", 0)
	s.WrapForCredential(cred, tok, spA.ID, keyA)
	if _, err := s.SpaceKeyFor(cred, tok, spA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SpaceKeyFor(cred, tok, spB.ID); err == nil {
		t.Fatal("a credential opened a space it was not made for")
	}
}

// TestSecureDelete: deleted message bodies are overwritten, not left in
// the file's free space.
func TestSecureDelete(t *testing.T) {
	dir := t.TempDir()
	line, _ := NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	s, err := Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var on int
	if err := s.DB.QueryRow(`PRAGMA secure_delete`).Scan(&on); err != nil || on != 1 {
		t.Fatalf("secure_delete is %d (%v), want 1", on, err)
	}
}

// TestNewerDatabaseRefused: a database a newer Roundtable changed is not
// opened by an older one (0.8.7).
func TestNewerDatabaseRefused(t *testing.T) {
	dir := t.TempDir()
	line, _ := NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, err := Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	st.DB.Exec(`UPDATE schema_version SET v = ?`, SchemaVersion()+1)
	st.Close()
	if _, err := Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key")); err == nil || !strings.Contains(err.Error(), "newer Roundtable") {
		t.Fatalf("want a refusal, got %v", err)
	}
}
