// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package chat

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"roundtable/internal/licence"
	"roundtable/internal/store"
)

// fakeServer stands in for the licence server: it signs keys with a test
// key pair and keeps one licence's binding, as Clometrix does.
type fakeServer struct {
	mu      sync.Mutex
	priv    ed25519.PrivateKey
	seats   int
	expires string
	bound   string // sha256 of the install secret
	state   string
	paid    bool
	issued  int
	gone    string // "unknown": the licence server has no such licence; "proxy": a 404 from something in front
}

func (f *fakeServer) key() string {
	f.issued++
	payload, _ := json.Marshal(map[string]any{"id": "LIC1", "licensee": "Acme Ltd", "seats": f.seats, "issued": "2026-12-1" + string(rune('0'+f.issued%10)), "expires": f.expires})
	body := licence.Prefix + base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(f.priv, []byte(body)))
}

func hashOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	install, _ := in["install"].(string)
	status := func() map[string]any {
		return map[string]any{"id": "LIC1", "state": f.state, "licensee": "Acme Ltd", "seats": f.seats, "expires": f.expires, "key": f.key(), "moves_left": 3}
	}
	out := map[string]any{}
	code := 200
	switch strings.TrimPrefix(r.URL.Path, "/api/roundtable/v1/") {
	case "checkout":
		f.bound = hashOf(install)
		f.seats = int(in["seats"].(float64))
		out = map[string]any{"url": "https://checkout.example/pay", "order": "ORD1", "token": "rto_tok", "usd_per_seat": 120}
	case "order":
		if !f.paid {
			out = map[string]any{"status": "pending"}
		} else {
			out = status()
			out["status"] = "paid"
		}
	case "activate":
		if f.bound != "" && f.bound != hashOf(install) {
			code, out = 409, map[string]any{"error": "elsewhere", "message": "This key is active on another server."}
		} else {
			f.bound = hashOf(install)
			out = status()
		}
	case "move":
		f.bound = hashOf(install)
		out = status()
	case "checkin":
		if f.gone == "unknown" {
			code, out = 404, map[string]any{"error": "unknown", "message": "No such licence."}
		} else if f.gone == "proxy" {
			w.WriteHeader(404)
			w.Write([]byte("<html>Not Found</html>"))
			return
		} else if f.bound != hashOf(install) {
			out = map[string]any{"state": "elsewhere"}
		} else {
			out = status()
		}
	case "seats":
		f.seats = int(in["seats"].(float64))
		out = status()
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(out)
}

func newService(t *testing.T) *Service {
	dir := t.TempDir()
	line, _ := store.NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, err := store.Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sv := New(st)
	sv.NewPerson("randy", "owner", 0)
	return sv
}

func TestLicence(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	f := &fakeServer{priv: priv, seats: 2, expires: time.Now().AddDate(1, 0, 0).Format("2006-01-02"), state: "active"}
	ts := httptest.NewServer(f)
	defer ts.Close()
	oldPub, oldSrv := licence.PublicKey, licence.Server
	licence.PublicKey, licence.Server = base64.StdEncoding.EncodeToString(pub), ts.URL
	defer func() { licence.PublicKey, licence.Server = oldPub, oldSrv }()

	// A key is accepted only as signed.
	good := f.key()
	if _, err := licence.Parse(good); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(good, ".")
	forged, _ := json.Marshal(map[string]any{"id": "LIC1", "licensee": "Acme Ltd", "seats": 500, "issued": "2026-12-12", "expires": "2099-01-01"})
	if _, err := licence.Parse(parts[0] + "." + base64.RawURLEncoding.EncodeToString(forged) + "." + parts[2]); err != licence.ErrBadKey {
		t.Fatal("a forged seat count was accepted")
	}
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	other := &fakeServer{priv: otherPriv, seats: 2, expires: "2099-01-01"}
	if _, err := licence.Parse(other.key()); err != licence.ErrBadKey {
		t.Fatal("a key signed by another server was accepted")
	}

	// Buying: the order is collected once paid, and the key is installed.
	sv := newService(t)
	if sv.LicenceState() != Licence {
		t.Fatalf("no licence yet: %q", sv.LicenceState())
	}
	if _, err := sv.StartOrder("Acme Ltd", "ops@example.com", 2, "en"); err != nil {
		t.Fatal(err)
	}
	if _, paid, err := sv.CollectOrder(); err != nil || paid {
		t.Fatalf("collected before payment: %v %v", paid, err)
	}
	f.paid = true
	k, paid, err := sv.CollectOrder()
	if err != nil || !paid || k.Seats != 2 {
		t.Fatalf("collect: %v %v %+v", paid, err, k)
	}
	if !strings.Contains(sv.LicenceState(), "commercial licence for Acme Ltd, 1 of 2 people") {
		t.Fatalf("state: %q", sv.LicenceState())
	}
	if !strings.HasSuffix(sv.PublicLicenceState(), "This server holds a commercial licence.") || strings.Contains(sv.PublicLicenceState(), "Acme") {
		t.Fatalf("the public line names the licensee: %q", sv.PublicLicenceState())
	}

	// No cap: people beyond the seats are added, and the server says so;
	// agents never count.
	sv.NewPerson("alice", "human", 0)
	if n, _ := sv.SeatsOver(); n != 0 {
		t.Fatalf("two people on two seats counted as over by %d", n)
	}
	if _, _, _, err := sv.NewPerson("bob", "human", 0); err != nil {
		t.Fatalf("a person beyond the seats was refused: %v", err)
	}
	if n, note := sv.SeatsOver(); n != 1 || !strings.Contains(note, "roundtable license seats 3") {
		t.Fatalf("over the seats: %d %q", n, note)
	}
	if !strings.Contains(sv.LicenceState(), "3 of 2 people") || !strings.Contains(sv.LicenceState(), "Over by 1") {
		t.Fatalf("the licence line does not say it is over: %q", sv.LicenceState())
	}
	sv.S.AddMember("bot", "agent", "anthropic", 1)
	if sv.S.CountPeople() != 3 {
		t.Fatal("an agent was counted as a person")
	}

	// Seats added: the new key comes back and the note goes.
	if _, err := sv.ChangeLicence(3, false, false); err != nil {
		t.Fatal(err)
	}
	if k, _ := sv.Licence(); k.Seats != 3 {
		t.Fatalf("after seats 3: %+v", k)
	}
	if n, _ := sv.SeatsOver(); n != 0 || strings.Contains(sv.LicenceState(), "Over by") {
		t.Fatalf("still over after seats were added: %q", sv.LicenceState())
	}

	// The same key on another server is refused there.
	sv2 := newService(t)
	if _, _, err := sv2.InstallKey(f.key(), false); err == nil || !strings.Contains(err.Error(), "another server") {
		t.Fatalf("second server: %v", err)
	}
	// Moved there, the first server learns at its check-in, and stops
	// counting it, without anything else stopping.
	if _, _, err := sv2.InstallKey(f.key(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := sv.CheckIn(); err != nil {
		t.Fatal(err)
	}
	if _, ok := sv.LicenceInForce(); ok || !strings.Contains(sv.LicenceState(), "active on another server") {
		t.Fatalf("first server after the move: %q", sv.LicenceState())
	}
	if n, _ := sv.SeatsOver(); n != 0 {
		t.Fatal("a licence no longer here still counted seats")
	}

	// A 404 from something in front of the licence server changes nothing;
	// only the licence server saying it has no such licence revokes it.
	f.gone = "proxy"
	if _, err := sv2.CheckIn(); err == nil {
		t.Fatal("a check-in answered 404 succeeded")
	}
	if _, ok := sv2.LicenceInForce(); !ok {
		t.Fatal("a stray 404 revoked the licence")
	}
	f.gone = "unknown"
	sv2.CheckIn()
	if _, ok := sv2.LicenceInForce(); ok {
		t.Fatal("a licence the licence server no longer has stayed in force")
	}
	f.gone = ""
	if _, err := sv2.CheckIn(); err != nil {
		t.Fatal(err)
	}
	if _, ok := sv2.LicenceInForce(); !ok {
		t.Fatal("the licence did not come back once the licence server knew it again")
	}

	// Unreachable licence server: nothing changes.
	ts.Close()
	if _, err := sv2.CheckIn(); err == nil {
		t.Fatal("check-in to a closed server succeeded")
	}
	if _, ok := sv2.LicenceInForce(); !ok {
		t.Fatal("a failed check-in removed the licence")
	}
}
