// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package chat

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"roundtable/internal/licence"
	"roundtable/internal/store"
)

// A commercial licence on this server: a signed key (internal/licence),
// active on one server at a time, checked in with the licence server once a
// day. Nothing here ever stops the chat. What a licence does on the server:
// it is shown (to members, in chat_whoami and the terminal), with a note
// when the server has more people than seats. Nothing is refused for it;
// agents are never counted.

const (
	setKey      = "licence_key"
	setState    = "licence_state"   // the licence server's last word: active, ending, ended, revoked, elsewhere
	setChecked  = "licence_checked" // unix ms of the last check-in that got an answer
	setInstall  = "install_secret"  // sealed
	setOrder    = "licence_order"
	setOrderTok = "licence_order_token" // sealed
)

// Unconfirmed is how long a licence goes without a check-in before it is
// shown as not confirmed. It keeps working all the same.
const Unconfirmed = 30 * 24 * time.Hour

// InstallSecret is this server's own random secret, made the first time it
// is needed. Only its SHA-256 leaves the server's memory at the licence
// server's end, which uses it to know this server from any other.
func (sv *Service) InstallSecret() string {
	if s := sv.S.SecretSetting(setInstall); s != "" {
		return s
	}
	raw := make([]byte, 32)
	rand.Read(raw)
	s := hex.EncodeToString(raw)
	sv.S.SetSecretSetting(setInstall, s)
	return s
}

// Licence is the installed key, if there is one and it checks out.
func (sv *Service) Licence() (licence.Key, bool) {
	raw := sv.S.Setting(setKey, "")
	if raw == "" {
		return licence.Key{}, false
	}
	k, err := licence.Parse(raw)
	return k, err == nil
}

// LicenceInForce says whether the installed licence counts here now: a
// valid key, not past its date, and not ended, revoked or moved away by the
// licence server's last word.
func (sv *Service) LicenceInForce() (licence.Key, bool) {
	k, ok := sv.Licence()
	if !ok || k.Expired() {
		return k, false
	}
	switch sv.S.Setting(setState, "active") {
	case "ended", "revoked", "elsewhere":
		return k, false
	}
	return k, true
}

// SeatsOver says how many people a licence in force is short of seats for,
// with the command that adds them. Nothing is ever refused for it: like
// mIRC and WinRAR, every feature works whether or not anyone pays (Randy,
// 12 December 2026, 18:49), so a server over its seats is told, never
// blocked. Agents never count.
func (sv *Service) SeatsOver() (int, string) {
	k, ok := sv.LicenceInForce()
	if !ok {
		return 0, ""
	}
	people := sv.S.CountPeople()
	if people <= k.Seats {
		return 0, ""
	}
	return people - k.Seats, fmt.Sprintf("This server has %d people and its licence covers %d. Add seats: roundtable license seats %d (US$120 a person a year, charged for what is left of the year). AI agents are free and never count.", people, k.Seats, people)
}

// LicenceState is the licence line members see: the standing sentence, and
// this server's licence with its use, when there is one.
func (sv *Service) LicenceState() string {
	raw := sv.S.Setting(setKey, "")
	if raw == "" {
		return Licence
	}
	k, err := licence.Parse(raw)
	if err != nil {
		return Licence + " This server's licence key is not valid."
	}
	line := fmt.Sprintf("%s This server: commercial licence for %s, %d of %d people, until %s.", Licence, k.Licensee, sv.S.CountPeople(), k.Seats, k.Expires)
	if over := sv.S.CountPeople() - k.Seats; over > 0 {
		line += fmt.Sprintf(" Over by %d: add seats with roundtable license seats %d.", over, sv.S.CountPeople())
	}
	switch {
	case sv.S.Setting(setState, "") == "revoked":
		return Licence + fmt.Sprintf(" This server's licence for %s was revoked.", k.Licensee)
	case sv.S.Setting(setState, "") == "elsewhere":
		return Licence + fmt.Sprintf(" The licence for %s is now active on another server, not this one.", k.Licensee)
	case sv.S.Setting(setState, "") == "ended" || k.Expired():
		return Licence + fmt.Sprintf(" This server's licence for %s ended on %s.", k.Licensee, k.Expires)
	}
	if sv.S.Setting(setState, "") == "ending" {
		line += " It is set to end then, not renew."
	}
	if checked, _ := strconv.ParseInt(sv.S.Setting(setChecked, "0"), 10, 64); checked > 0 && time.Since(time.UnixMilli(checked)) > Unconfirmed {
		line += fmt.Sprintf(" Not confirmed with the licence server for %d days.", int(time.Since(time.UnixMilli(checked)).Hours()/24))
	}
	return line
}

// PublicLicenceState is the licence line for anyone who asks without signing
// in: whether this server is licensed, not who to or for how many.
func (sv *Service) PublicLicenceState() string {
	if _, ok := sv.LicenceInForce(); ok {
		return Licence + " This server holds a commercial licence."
	}
	return Licence
}

// saveStatus stores what the licence server said, and a newer key it sent.
func (sv *Service) saveStatus(st licence.Status) {
	if st.Key != "" {
		if k, err := licence.Parse(st.Key); err == nil {
			cur, ok := sv.Licence()
			if !ok || cur.ID != k.ID || k.Issued >= cur.Issued {
				sv.S.SetSetting(setKey, k.Raw)
			}
		}
	}
	if st.State != "" {
		sv.S.SetSetting(setState, st.State)
	}
	sv.S.SetSetting(setChecked, strconv.FormatInt(store.Now(), 10))
}

// InstallKey checks a key, makes it active on this server with the licence
// server, and stores it. With move, it takes the key over from another
// server (a few times a year at most).
func (sv *Service) InstallKey(raw string, move bool) (licence.Key, licence.Status, error) {
	k, err := licence.Parse(raw)
	if err != nil {
		return k, licence.Status{}, err
	}
	path := "activate"
	if move {
		path = "move"
	}
	st, err := licence.Call(path, map[string]string{"key": k.Raw, "install": sv.InstallSecret()}, Version)
	if err != nil {
		return k, st, err
	}
	sv.S.SetSetting(setKey, k.Raw)
	sv.saveStatus(st)
	sv.S.SetSetting("use", "commercial")
	k, _ = sv.Licence()
	return k, st, nil
}

// CheckIn tells the licence server this server is here, and takes its
// answer: the licence's state and its newest key. It sends the licence's id,
// the install secret, how many people this server has and its version.
func (sv *Service) CheckIn() (licence.Status, error) {
	k, ok := sv.Licence()
	if !ok {
		return licence.Status{}, errors.New("no licence installed")
	}
	st, err := licence.Call("checkin", map[string]any{"id": k.ID, "install": sv.InstallSecret(), "people": sv.S.CountPeople(), "version": Version}, Version)
	if err != nil {
		var r *licence.Refusal
		// Only the licence server's own answer that it has no such licence
		// counts, never a 404 from something in front of it.
		if errors.As(err, &r) && r.Code == 404 && r.Kind == "unknown" {
			sv.S.SetSetting(setState, "revoked")
			sv.S.SetSetting(setChecked, strconv.FormatInt(store.Now(), 10))
		}
		return st, err
	}
	sv.saveStatus(st)
	return st, nil
}

// ChangeLicence changes the seats (seats > 0), cancels (cancel) or takes a
// cancellation back (resume), from the server the licence is active on.
func (sv *Service) ChangeLicence(seats int, cancel, resume bool) (licence.Status, error) {
	k, ok := sv.Licence()
	if !ok {
		return licence.Status{}, errors.New("no licence installed here; buy one with roundtable license buy")
	}
	var st licence.Status
	var err error
	if seats > 0 {
		st, err = licence.Call("seats", map[string]any{"id": k.ID, "install": sv.InstallSecret(), "seats": seats}, Version)
	} else {
		st, err = licence.Call("cancel", map[string]any{"id": k.ID, "install": sv.InstallSecret(), "resume": resume}, Version)
	}
	if err != nil {
		return st, err
	}
	sv.saveStatus(st)
	return st, nil
}

// StartOrder asks the licence server for a Stripe checkout and keeps the
// order, so the key can be collected when it is paid, even later.
func (sv *Service) StartOrder(company, email string, seats int, locale string) (licence.Status, error) {
	st, err := licence.Call("checkout", map[string]any{"company": company, "email": email, "seats": seats, "locale": locale, "install": sv.InstallSecret()}, Version)
	if err != nil {
		return st, err
	}
	sv.S.SetSetting(setOrder, st.Order)
	sv.S.SetSecretSetting(setOrderTok, st.Token)
	return st, nil
}

// PendingOrder is an order started here and not collected yet.
func (sv *Service) PendingOrder() bool { return sv.S.Setting(setOrder, "") != "" }

// CollectOrder asks whether the pending order is paid; when it is, the key
// is stored (it is already active on this server) and the order forgotten.
func (sv *Service) CollectOrder() (licence.Key, bool, error) {
	order, tok := sv.S.Setting(setOrder, ""), sv.S.SecretSetting(setOrderTok)
	if order == "" || tok == "" {
		return licence.Key{}, false, errors.New("no purchase waiting; start one with roundtable license buy")
	}
	st, err := licence.Call("order", map[string]string{"order": order, "token": tok}, Version)
	if err != nil {
		return licence.Key{}, false, err
	}
	if st.Status != "paid" || st.Key == "" {
		return licence.Key{}, false, nil
	}
	k, err := licence.Parse(st.Key)
	if err != nil {
		return k, false, err
	}
	sv.S.SetSetting(setKey, k.Raw)
	sv.saveStatus(st)
	sv.S.SetSetting("use", "commercial")
	sv.S.SetSetting(setOrder, "")
	sv.S.SetSecretSetting(setOrderTok, "")
	return k, true, nil
}
