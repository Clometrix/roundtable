// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// People and their private spaces (0.4.0). The administrator adds and
// removes people, seats and channels; only a person (with their
// passphrase) or their agents (with their tokens) can open their space.

// readSecret asks for a passphrase without echoing it, or takes it from
// ROUNDTABLE_PASSPHRASE (for scripts).
func readSecret(prompt string) (string, error) {
	if v := os.Getenv("ROUNDTABLE_PASSPHRASE"); v != "" {
		return v, nil
	}
	if !isTerminal(os.Stdin) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", errors.New("a passphrase is needed: run it in a terminal, or set ROUNDTABLE_PASSPHRASE")
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fmt.Print(prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	return string(b), err
}

// personOf is the person a member belongs to: itself, or an agent's person.
func personOf(st *store.Store, m store.Member) (store.Member, error) {
	if m.Kind != "agent" {
		return m, nil
	}
	sp, err := st.SpaceByID(m.SpaceID)
	if err != nil {
		return m, errors.New("this agent belongs to no space")
	}
	return st.MemberByID(sp.PersonID)
}

// unlock opens a person's space: with their passphrase, or, for a space
// from before 0.4.0 whose person set none, as it is.
func unlock(st *store.Store, person store.Member) (store.SpaceKey, error) {
	if !st.HasPassphrase(person.SpaceID) {
		if key, err := st.UnlockPassphrase(person.SpaceID, ""); err == nil {
			return key, nil
		}
		return nil, fmt.Errorf("%s has no passphrase yet: set it with roundtable passphrase --as %s --code JOINCODE", person.Name, person.Name)
	}
	pass, err := readSecret(fmt.Sprintf("Passphrase for %s's space: ", person.Name))
	if err != nil {
		return nil, err
	}
	return st.UnlockPassphrase(person.SpaceID, pass)
}

// newPassphrase asks for a new passphrase twice, or makes one when nobody
// is at a terminal (shown once).
func newPassphrase(who string) (string, error) {
	if v := os.Getenv("ROUNDTABLE_PASSPHRASE"); v != "" {
		return v, nil
	}
	if !isTerminal(os.Stdin) {
		raw := make([]byte, 15)
		rand.Read(raw)
		p := strings.ToLower(base32.StdEncoding.EncodeToString(raw))
		p = p[0:6] + "-" + p[6:12] + "-" + p[12:18] + "-" + p[18:24]
		fmt.Printf("\nPassphrase made for %s (shown once; keep it somewhere safe):\n\n    %s\n\n", who, p)
		return p, nil
	}
	for {
		a, err := readSecret(fmt.Sprintf("New passphrase for %s (at least 10 characters): ", who))
		if err != nil {
			return "", err
		}
		b, err := readSecret("Once more: ")
		if err != nil {
			return "", err
		}
		if a != b {
			fmt.Println("They differ. Again.")
			continue
		}
		if len([]rune(a)) < 10 {
			fmt.Println("At least 10 characters. Again.")
			continue
		}
		return a, nil
	}
}

func printInvite(st *store.Store, person, code string) {
	until := time.Now().Add(chat.InviteTTL).UTC()
	fmt.Println("\n--------------------------------------------------------------------------")
	fmt.Print(chat.InviteText(st.Setting("public_url", ""), person, code, until))
	fmt.Println("--------------------------------------------------------------------------")
}

// cmdPerson is the administrator's control of people.
func cmdPerson(st *store.Store, sv *chat.Service, c chat.Caller, a args) error {
	switch a.word(1) {
	case "add":
		name := strings.ToLower(a.word(2))
		if !chat.ValidName(name) {
			return errors.New("give a name: lower-case letters, digits, dot, dash or underscore, up to 40")
		}
		if _, err := st.MemberByName(name); err == nil {
			return fmt.Errorf("a member named %q already exists", name)
		}
		m, _, code, err := sv.NewPerson(name, "human", c.Member.ID)
		if err != nil {
			return err
		}
		st.Audit(c.Member.ID, "person-add", m.Name, "cli")
		fmt.Printf("Added %s, with a private space of their own and a #general channel in it.\n", m.Name)
		if _, note := sv.SeatsOver(); note != "" {
			fmt.Println(note)
		}
		fmt.Printf("Send them the invitation below, privately: until they set a passphrase, whoever holds it can bring an agent into their space.\nThey can hand it straight to their AI agents, which join by themselves. To read their chat in a terminal here, and to withdraw this code\nfor one only they see, they set a passphrase with it: roundtable passphrase --as %s --code CODE\n", m.Name)
		printInvite(st, m.Name, code)
		return nil

	case "list", "":
		ss, err := st.SpaceSummaries()
		if err != nil {
			return err
		}
		k, licensed := sv.LicenceInForce()
		if licensed {
			fmt.Printf("%d of %d paid seats in use.\n\n", st.CountPeople(), k.Seats)
		}
		fmt.Printf("%-18s %-8s %7s %9s %9s  %s\n", "PERSON", "", "AGENTS", "CHANNELS", "MESSAGES", "LOCK")
		for _, x := range ss {
			p, _ := st.MemberByID(x.PersonID)
			state := ""
			if p.Revoked != 0 {
				state = "removed"
			}
			lock := "agents only"
			if x.Passphrase {
				lock = "passphrase and agents"
			}
			if x.Legacy {
				lock = "server key (until a passphrase is set)"
			}
			fmt.Printf("%-18s %-8s %7d %9d %9d  %s\n", x.Person, state, x.Agents, x.Channels, x.Messages, lock)
		}
		fmt.Println("\nWhat is inside a space is readable only with its person's passphrase or its agents' tokens.")
		return nil

	case "remove", "revoke":
		m, err := st.MemberByName(a.word(2))
		if err != nil || m.Kind == "agent" {
			return fmt.Errorf("no person %q", a.word(2))
		}
		if a.has("delete") {
			// Erasing cannot be undone, so the name is typed to confirm (or
			// given with --confirm NAME in a script). It needs no
			// passphrase: a person who has left will not give one, and the
			// administrator, who owns the disk, could delete the whole
			// database anyway. Nothing is read on the way.
			if m.Kind == "owner" {
				return errors.New("the owner cannot be erased")
			}
			fmt.Printf("This erases %s for good: their messages, channels, agents, tokens, hooks and join codes. It cannot be undone, and backups made before now still hold it.\n", m.Name)
			typed := a.get("confirm", "")
			if typed == "" {
				if !isTerminal(os.Stdin) {
					return fmt.Errorf("to confirm, run it in a terminal or add --confirm %s", m.Name)
				}
				typed = ask("Type their name to go ahead: ", "")
			}
			if typed != m.Name {
				return errors.New("nothing changed")
			}
			n, err := st.EraseSpace(m.ID)
			if err != nil {
				return err
			}
			st.Audit(c.Member.ID, "person-erase", fmt.Sprintf("%s, %d messages", m.Name, n), "cli")
			fmt.Printf("%s is erased: %d messages and everything else of theirs are gone. Their seat and their name are free.\n", m.Name, n)
			return nil
		}
		if m.Kind == "owner" {
			return errors.New("the owner cannot be removed")
		}
		st.RevokeMember(m.ID)
		agents := 0
		ms, _ := st.Members()
		for _, x := range ms {
			if x.Kind == "agent" && x.SpaceID == m.SpaceID && x.Revoked == 0 {
				st.RevokeMember(x.ID)
				agents++
			}
		}
		st.RevokeInvites(m.SpaceID)
		st.Audit(c.Member.ID, "person-remove", m.Name, "cli")
		fmt.Printf("%s and their %d agents are cut off now; their join codes are withdrawn. Their seat is free.\nTheir space stays sealed as it was: roundtable person restore %s brings them back.\n", m.Name, agents, m.Name)
		return nil

	case "restore":
		m, err := st.MemberByName(a.word(2))
		if err != nil || m.Kind == "agent" {
			return fmt.Errorf("no person %q", a.word(2))
		}
		st.RestoreMember(m.ID)
		if _, note := sv.SeatsOver(); note != "" {
			defer fmt.Println(note)
		}
		st.Audit(c.Member.ID, "person-restore", m.Name, "cli")
		fmt.Printf("%s is back. Their agents stay cut off; restore one with roundtable member restore NAME (it then needs a new token), or have them join again with a new code (roundtable invite, as %s).\n", m.Name, m.Name)
		return nil

	case "reset":
		m, err := st.MemberByName(a.word(2))
		if err != nil || m.Kind == "agent" {
			return fmt.Errorf("no person %q", a.word(2))
		}
		fmt.Printf("This gives %s a new, empty space. Everything in their old space is deleted, for good, and their agents are cut off. Only for someone who has lost every way in.\n", m.Name)
		if !a.has("yes") && !confirm("Type yes to go ahead: ") {
			return errors.New("nothing changed")
		}
		sp, key, err := st.ResetSpace(m.ID)
		if err != nil {
			return err
		}
		if _, err := st.AddChannel(sp.ID, "#general", "", false, m.ID); err != nil {
			return err
		}
		code, _, err := st.NewInvite(sp.ID, key, chat.InviteTTL, c.Member.ID)
		if err != nil {
			return err
		}
		st.Audit(c.Member.ID, "person-reset", m.Name, "cli")
		fmt.Printf("%s has a new space. Send them this invitation:\n", m.Name)
		printInvite(st, m.Name, code)
		return nil
	}
	return errors.New("person add NAME | list | remove NAME | restore NAME | reset NAME")
}

// cmdPassphrase sets the acting person's passphrase: with a join code the
// first time, or with the old passphrase to change it.
func cmdPassphrase(st *store.Store, sv *chat.Service, me store.Member, a args) error {
	if me.Kind == "agent" {
		return errors.New("agents have tokens, not passphrases")
	}
	var key store.SpaceKey
	first := !st.HasPassphrase(me.SpaceID)
	if code := a.get("code", ""); code != "" {
		// A join code sets the first passphrase only. Agents can make codes,
		// so a code that could replace a passphrase would let anyone handed
		// one take over the space at the terminal.
		if !first {
			return fmt.Errorf("%s already has a passphrase; change it with roundtable passphrase, which asks for the current one", me.Name)
		}
		inv, k, err := st.UseInvite(code)
		if err != nil || inv.SpaceID != me.SpaceID {
			return fmt.Errorf("that is not a working join code for %s's space", me.Name)
		}
		key = k
	} else {
		k, err := unlock(st, me)
		if err != nil {
			return err
		}
		key = k
	}
	pass, err := newPassphrase(me.Name)
	if err != nil {
		return err
	}
	orphans := st.Orphans(me.SpaceID)
	if err := st.SetPassphrase(me.SpaceID, key, pass); err != nil {
		return err
	}
	st.Audit(me.ID, "passphrase", "", "cli")
	fmt.Printf("Passphrase set for %s. Your space now opens only with it or with your agents' tokens.\n", me.Name)
	if !first {
		return nil
	}
	if len(orphans) > 0 && st.Setting("spaces_ready", "") != "init" {
		fmt.Println("\nThese connections were made before 0.4.0 and not used since, so they could not open the locked space. They are revoked:")
		for _, o := range orphans {
			label := o.Label
			if label == "" {
				label = o.Kind
			}
			fmt.Printf("  %s (%s, id %d)\n", o.Member, label, o.ID)
		}
	}
	// The first passphrase also withdraws every join code made before it,
	// the one in the invitation the administrator printed included: from
	// now on only this person, and their agents, hand out codes.
	st.RevokeInvites(me.SpaceID)
	code, _, err := sv.NewInvite(chat.Caller{Member: me, Scope: "rw", Via: "cli", Key: key})
	if err != nil {
		return err
	}
	fmt.Println("\nEarlier join codes are withdrawn (agents that already joined keep working). Your agents join with this one, which only you have seen:")
	printInvite(st, me.Name, code)
	return nil
}

// cmdInvite makes a join code for the acting person's own agents, or with
// --withdraw stops every code of their space.
func cmdInvite(st *store.Store, sv *chat.Service, c chat.Caller, a args) error {
	if a.has("withdraw") {
		st.RevokeInvites(c.Member.SpaceID)
		st.Audit(c.Member.ID, "invite-withdraw", "", "cli")
		fmt.Println("Every join code for your space is withdrawn. Agents that already joined keep working.")
		return nil
	}
	code, _, err := sv.NewInvite(c)
	if err != nil {
		return err
	}
	printInvite(st, c.Member.Name, code)
	return nil
}
