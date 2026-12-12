// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

// Package licence reads commercial licence keys and talks to the licence
// server (Clometrix, which sells them for Panopedia Pte. Ltd.).
//
// A key is "RTL1." + base64url(JSON) + "." + base64url(Ed25519 signature of
// everything before the last dot), signed by the licence server's private
// key. This program carries only the public half, so it accepts a key only
// if that server made it, unchanged. Nothing here ever stops the chat: a
// licence is proof that commercial use is paid for, enforced by contract.
package licence

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// PublicKey is the licence server's public key, base64: production's, from
// https://www.clometrix.com/api/roundtable/v1/public-key (12 December 2026).
// It can check a key, never make one. A test build is given another with
// ROUNDTABLE_LICENCE_PUBKEY (TestBuild only).
var PublicKey = "gXUh8e1ofAFqpvbQw5I1X26MF2jxgN2JzumV7vIhCS0="

// Server is the licence server's address.
var Server = "https://www.clometrix.com"

// TestBuild, set to "yes" with -ldflags only in builds made for testing
// against the sandbox, lets ROUNDTABLE_LICENCE_SERVER and
// ROUNDTABLE_LICENCE_PUBKEY replace the two above. Release builds ignore
// those variables, so nobody can point a release at a licence server of
// their own.
var TestBuild = ""

func init() {
	if TestBuild != "yes" {
		return
	}
	if v := os.Getenv("ROUNDTABLE_LICENCE_SERVER"); v != "" {
		Server = v
	}
	if v := strings.TrimSpace(os.Getenv("ROUNDTABLE_LICENCE_PUBKEY")); v != "" {
		PublicKey = v
	}
}

// Prefix starts every key.
const Prefix = "RTL1."

// Key is a licence key, checked.
type Key struct {
	ID       string `json:"id"`
	Licensee string `json:"licensee"`
	Seats    int    `json:"seats"`
	Issued   string `json:"issued"`
	Expires  string `json:"expires"`
	Raw      string `json:"-"`
}

// Expired says whether the key's last day has passed (UTC).
func (k Key) Expired() bool {
	t, err := time.Parse("2006-01-02", k.Expires)
	return err != nil || time.Now().UTC().After(t.Add(24*time.Hour))
}

// ErrNoPublicKey means this build cannot check keys.
var ErrNoPublicKey = errors.New("this build of Roundtable carries no licence public key; use an official release")

// ErrBadKey means the text is not a key the licence server made, or was changed.
var ErrBadKey = errors.New("that is not a Roundtable licence key, or it was changed")

// Parse checks a key's signature and reads it.
func Parse(raw string) (Key, error) {
	raw = strings.TrimSpace(raw)
	pub, err := base64.StdEncoding.DecodeString(PublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return Key{}, ErrNoPublicKey
	}
	cut := strings.LastIndex(raw, ".")
	if !strings.HasPrefix(raw, Prefix) || cut <= len(Prefix) || strings.Count(raw, ".") != 2 {
		return Key{}, ErrBadKey
	}
	body := raw[:cut]
	sig, err := base64.RawURLEncoding.DecodeString(raw[cut+1:])
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), []byte(body), sig) {
		return Key{}, ErrBadKey
	}
	payload, err := base64.RawURLEncoding.DecodeString(body[len(Prefix):])
	if err != nil {
		return Key{}, ErrBadKey
	}
	var k Key
	if err := json.Unmarshal(payload, &k); err != nil || k.ID == "" || k.Seats < 1 {
		return Key{}, ErrBadKey
	}
	k.Raw = raw
	return k, nil
}

// Status is what the licence server says about a licence.
type Status struct {
	ID        string `json:"id"`
	State     string `json:"state"` // active, ending, ended, revoked, elsewhere
	Licensee  string `json:"licensee"`
	Seats     int    `json:"seats"`
	Expires   string `json:"expires"`
	Key       string `json:"key"`
	MovesLeft int    `json:"moves_left"`
	// Buying
	Status string `json:"status"` // pending or paid, for an order
	URL    string `json:"url"`
	Order  string `json:"order"`
	Token  string `json:"token"`
	USD    int    `json:"usd_per_seat"`
}

// Refusal is the licence server saying no, with its reason.
type Refusal struct {
	Code    int
	Kind    string
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Call posts to the licence server's API and reads its answer.
func Call(path string, body any, version string) (Status, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(Server, "/")+"/api/roundtable/v1/"+path, bytes.NewReader(b))
	if err != nil {
		return Status{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Roundtable/"+version)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return Status{}, fmt.Errorf("could not reach the licence server (%s): %w", Server, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		json.Unmarshal(raw, &e)
		if e.Message == "" {
			e.Message = fmt.Sprintf("the licence server answered %d", resp.StatusCode)
		}
		return Status{}, &Refusal{Code: resp.StatusCode, Kind: e.Error, Message: e.Message}
	}
	var s Status
	if err := json.Unmarshal(raw, &s); err != nil {
		return Status{}, errors.New("the licence server's answer could not be read")
	}
	return s, nil
}
