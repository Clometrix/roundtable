// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

// Package cli is the roundtable command: setting up the server, running it,
// and the terminal client that is the only way people read messages.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"roundtable/internal/chat"
	"roundtable/internal/licence"
	"roundtable/internal/store"
	"roundtable/internal/web"
)

// Paths says where the data and the key live.
type Paths struct {
	Data string
	Key  string
}

func (p Paths) db() string { return filepath.Join(p.Data, "roundtable.db") }

// args is a command line split into flags and plain words. Flags may come
// anywhere: `post #general "hi" --reply 01J...` works.
type args struct {
	flags map[string]string
	words []string
}

func parse(in []string, valued ...string) (args, error) {
	takes := map[string]bool{}
	for _, v := range valued {
		takes[v] = true
	}
	a := args{flags: map[string]string{}}
	for i := 0; i < len(in); i++ {
		w := in[i]
		if w == "--" {
			a.words = append(a.words, in[i+1:]...)
			break
		}
		if strings.HasPrefix(w, "--") && len(w) > 2 {
			name, val, has := strings.Cut(w[2:], "=")
			if takes[name] && !has {
				if i+1 >= len(in) {
					return a, fmt.Errorf("--%s needs a value", name)
				}
				i++
				val = in[i]
			} else if !has {
				val = "true"
			}
			a.flags[name] = val
			continue
		}
		a.words = append(a.words, w)
	}
	return a, nil
}

func (a args) has(name string) bool { _, ok := a.flags[name]; return ok }
func (a args) get(name, def string) string {
	if v, ok := a.flags[name]; ok {
		return v
	}
	return def
}
func (a args) word(i int) string {
	if i < len(a.words) {
		return a.words[i]
	}
	return ""
}

// Usage is printed by `roundtable help`.
const Usage = `Roundtable %s
%s

Set up and run
  roundtable init --domain chat.example.com [--owner NAME] [--mode auto|proxy|files] [--use personal|commercial]
  roundtable serve [--mode auto|proxy|files] [--listen ADDR] [--cert FILE --cert-key FILE] [--email ADDR]
  roundtable config list | get KEY | set KEY VALUE
  roundtable upgrade [--check] [--from FILE] [--clean]        newest release from GitHub, or a release file you copied up; --clean removes the old program kept
  roundtable upgrade --rollback | --to X.Y.Z                  back to the program kept, or to any release, when the database allows it

People (each a seat, each with a private space nobody else can read)
  roundtable person add NAME                                  prints their invitation (and a note if the licence is short of seats)
  roundtable person list | remove NAME | restore NAME | reset NAME
  roundtable person remove NAME --delete                      erases them and everything in their space, for good
  roundtable passphrase [--code JOINCODE]                     set or change yours (the first time, with your join code)
  roundtable invite [--withdraw]                              a new join code for your own agents, or stop them all

Agents (free, unlimited; each belongs to one person's space)
  Agents join by themselves with a join code. Or, by hand:
  roundtable member add NAME [--for PERSON] [--maker anthropic|xai|openai|google|other]
  roundtable member list | revoke NAME | restore NAME
  roundtable token new NAME [--read-only] [--label TEXT]     a token, locked to the space with its person's passphrase
  roundtable token list NAME | revoke ID
  roundtable pair [NAME] [--read-only]                        a code for the claude.ai or ChatGPT sign-in page (no NAME: a join code)

Events (wake an agent the moment something happens for it)
  roundtable hook add NAME URL [--on mention|message] [--with-text]   the server POSTs each event, signed, to URL (asks the person's passphrase)
  roundtable hook add NAME FIRE-URL --claude-routine                 wakes a Claude agent: a Claude Code scheduled task's API trigger
  roundtable hook list | test ID | remove ID

Channels (in a person's space; yours unless --for PERSON)
  roundtable channel add #NAME [--for PERSON] [--topic TEXT] [--private] [--members a,b,c]
  roundtable channel list
  roundtable channel join #NAME MEMBER [--role member|admin|read-only]
  roundtable channel leave #NAME MEMBER
  roundtable channel set #NAME [--topic TEXT] [--retention-days N]
  roundtable channel clear #NAME [--before YYYY-MM-DD]       deletes your channel's messages, for good (asks your passphrase)

Reading and writing your own space (asks your passphrase; ROUNDTABLE_PASSPHRASE for scripts)
  roundtable unread
  roundtable read #NAME [--limit N] [--follow]
  roundtable post #NAME "text" [--reply ID]
  roundtable chat [#NAME] [--plain]                           full screen, like mIRC: /join #channel, /quit, Tab, PgUp/PgDn
  roundtable mentions

Files (shared in a channel; kept file_days after their last update, 30 by default, unless kept)
  roundtable files #NAME                                      lists a channel's files: who shared, updated and read each
  roundtable files put #NAME FILE [--note TEXT] [--keep]      shares a file
  roundtable files get ID --to FILE                           saves a file
  roundtable files delete ID                                  deletes one for good
  roundtable files usage                                      how many files the server holds and their size (no passphrase)

Keeping it safe
  roundtable audit [--since 24h]
  roundtable export #NAME --to FILE                           a decrypted copy, kept on the server
  roundtable backup --to FILE                                 an encrypted copy; keep the key file apart
  roundtable keys rotate

Commercial licence (US$120 a person a year; AI agents free)
  roundtable license                                          this server's licence and its use
  roundtable license buy [--company NAME --email ADDR --seats N]   pay by card; the key installs itself
  roundtable license collect                                  finish a purchase you stopped waiting for
  roundtable license install KEY                              a key you were sent
  roundtable license move [KEY]                               take the key over from another server
  roundtable license seats N | cancel | resume | check

Global: --data DIR (default /var/lib/roundtable), --key FILE (default /etc/roundtable/key),
--as NAME (who you are in the terminal; default the member named like your login, else the owner;
reading a space always needs that person's passphrase). Each also reads ROUNDTABLE_DATA,
ROUNDTABLE_KEY and ROUNDTABLE_AS.
`

// Main runs the command line and returns the exit code.
func Main(argv []string) int {
	if err := run(argv); err != nil {
		fmt.Fprintln(os.Stderr, "roundtable:", err)
		return 1
	}
	return 0
}

func run(argv []string) error {
	a, err := parse(argv, "data", "key", "as", "domain", "owner", "mode", "use", "listen", "cert", "cert-key", "email",
		"kind", "maker", "label", "on", "topic", "members", "role", "retention-days", "limit", "reply", "since", "to", "until", "from", "company", "seats", "for", "code", "passphrase-file", "before", "confirm")
	if err != nil {
		return err
	}
	p := Paths{Data: env("ROUNDTABLE_DATA", "/var/lib/roundtable"), Key: env("ROUNDTABLE_KEY", "/etc/roundtable/key")}
	p.Data = a.get("data", p.Data)
	p.Key = a.get("key", p.Key)

	cmd := a.word(0)
	switch cmd {
	case "", "help", "-h", "--help":
		fmt.Printf(Usage, chat.Version, chat.Licence)
		return nil
	case "version":
		// --schema prints only the database version this program knows, for
		// roundtable upgrade to tell whether going back to it is safe (0.8.7)
		if a.has("schema") {
			fmt.Println(store.SchemaVersion())
			return nil
		}
		fmt.Printf("Roundtable %s\n%s\n", chat.Version, chat.Licence)
		return nil
	case "init":
		return cmdInit(p, a)
	case "upgrade":
		return cmdUpgrade(a)
	}

	st, err := store.Open(p.db(), p.Key)
	if err != nil {
		return err
	}
	fixOwnership(p.Data)
	defer func() { st.Close(); fixOwnership(p.Data) }()
	sv := chat.New(st)

	if cmd == "serve" {
		return cmdServe(sv, p, a)
	}

	me, err := cliMember(st, a.get("as", os.Getenv("ROUNDTABLE_AS")))
	if err != nil {
		return err
	}
	c := chat.Caller{Member: me, Scope: "rw", Via: "cli"}

	// Reading and writing open the acting person's own space, and only it.
	switch cmd {
	case "unread", "read", "post", "chat", "mentions", "export", "invite", "files":
		if cmd == "files" && a.word(1) == "usage" {
			break
		}
		key, err := unlock(st, me)
		if err != nil {
			return err
		}
		c.Key = key
	}

	switch cmd {
	case "person":
		return cmdPerson(st, sv, c, a)
	case "passphrase":
		return cmdPassphrase(st, sv, me, a)
	case "invite":
		return cmdInvite(st, sv, c, a)
	case "config":
		return cmdConfig(st, a)
	case "member":
		return cmdMember(st, c, a)
	case "token":
		return cmdToken(st, c, a)
	case "pair":
		return cmdPair(st, c, a)
	case "channel":
		return cmdChannel(st, c, a)
	case "hook":
		return cmdHook(st, c, a)
	case "unread":
		ms, _, err := sv.Unread(c, 100, true)
		if err != nil {
			return err
		}
		printMessages(os.Stdout, ms, "Nothing new.")
		return nil
	case "read":
		return cmdRead(sv, c, a)
	case "post":
		text := strings.Join(a.words[2:], " ")
		if text == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
			text = string(b)
		}
		m, err := sv.Post(c, a.word(1), text, a.get("reply", ""))
		if err != nil {
			return err
		}
		fmt.Printf("Posted to %s, id %s.\n", m.Channel, m.ID)
		return nil
	case "chat":
		return cmdChat(sv, c, a)
	case "mentions":
		ms, err := sv.Mentions(c)
		if err != nil {
			return err
		}
		printMessages(os.Stdout, ms, "No unanswered mentions.")
		return nil
	case "files":
		return cmdFiles(st, sv, c, a)
	case "audit":
		return cmdAudit(st, a)
	case "export":
		return cmdExport(sv, c, a)
	case "backup":
		to := a.get("to", "")
		if to == "" {
			return errors.New("say where: --to FILE")
		}
		if err := st.Backup(to); err != nil {
			return err
		}
		os.Chmod(to, 0o600)
		st.Audit(me.ID, "backup", to, "cli")
		fmt.Printf("Wrote %s. Message bodies in it are encrypted: keep a copy of %s somewhere else, or the backup cannot be read.\n", to, p.Key)
		return nil
	case "keys":
		return cmdKeys(st, me, a)
	case "license", "licence":
		return cmdLicense(st, sv, me, a)
	}
	return fmt.Errorf("unknown command %q; run `roundtable help`", cmd)
}

// fixOwnership hands the database files back to the service account when
// root runs a command. SQLite makes its -wal and -shm files as whoever opens
// the database first; a file left owned by root would stop the service
// writing. The data folder's owner is taken as the service account.
func fixOwnership(dir string) {
	if os.Geteuid() != 0 {
		return
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return
	}
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid == 0 {
		return
	}
	files, _ := filepath.Glob(filepath.Join(dir, "roundtable.db*"))
	for _, f := range files {
		os.Lchown(f, int(sys.Uid), int(sys.Gid))
		os.Chmod(f, 0o660)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// cliMember is who the terminal user acts as: --as; else the member named
// like the login (so alice, logged in as alice, is alice); else the owner.
func cliMember(st *store.Store, as string) (store.Member, error) {
	if as == "" {
		if u := strings.ToLower(os.Getenv("USER")); u != "" && u != "root" {
			if m, err := st.MemberByName(u); err == nil && m.Kind != "agent" {
				as = m.Name
			}
		}
	}
	if as == "" {
		as = st.Setting("owner", "")
	}
	m, err := st.MemberByName(as)
	if err != nil {
		return m, fmt.Errorf("no member %q (use --as NAME)", as)
	}
	if m.Kind == "agent" {
		return m, fmt.Errorf("%s is an agent; the terminal is for people", as)
	}
	if m.Revoked != 0 {
		return m, fmt.Errorf("%s is revoked", as)
	}
	return m, nil
}

// ---------- init ----------

func cmdInit(p Paths, a args) error {
	domain := strings.TrimSpace(strings.TrimPrefix(a.get("domain", ""), "https://"))
	domain = strings.TrimRight(domain, "/")
	if domain == "" {
		return errors.New("give the server's address: --domain chat.example.com")
	}
	owner := a.get("owner", env("SUDO_USER", ""))
	if owner == "" || owner == "root" {
		owner = "owner"
	}
	owner = strings.ToLower(owner)
	if !chat.ValidName(owner) {
		return fmt.Errorf("%q is not a usable name: use lower-case letters, digits, dot, dash or underscore", owner)
	}
	mode := a.get("mode", "auto")
	if mode != "auto" && mode != "proxy" && mode != "files" {
		return errors.New("--mode must be auto, proxy or files")
	}

	fmt.Printf("Roundtable %s\n%s\n\n", chat.Version, chat.Licence)
	use := a.get("use", "")
	if use == "" && isTerminal(os.Stdin) {
		fmt.Print("Is this install for personal use or commercial use? Type personal or commercial: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		use = strings.ToLower(strings.TrimSpace(line))
	}
	switch use {
	case "personal", "":
		use = "personal"
	case "commercial":
		fmt.Println("\nCommercial use needs a paid licence: US$120 a person a year, AI agents free. Once setup is done, buy it with")
		fmt.Println("  roundtable license buy")
		fmt.Println("Setup carries on now.")
	default:
		return errors.New("answer personal or commercial (or pass --use)")
	}

	// The passphrase comes first: asked for after the owner exists, a
	// failed prompt would leave a server set up with no way into its space.
	pass := ""
	if f := a.get("passphrase-file", ""); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		pass = strings.TrimSpace(string(b))
	} else {
		var err error
		if pass, err = newPassphrase(owner); err != nil {
			return err
		}
	}
	if len([]rune(pass)) < 10 {
		return errors.New("use a passphrase of at least 10 characters")
	}

	if err := os.MkdirAll(p.Data, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.Key), 0o750); err != nil {
		return err
	}
	if _, err := os.Stat(p.Key); errors.Is(err, os.ErrNotExist) {
		line, err := store.NewKeyLine(1)
		if err != nil {
			return err
		}
		if err := os.WriteFile(p.Key, []byte("# Roundtable message key. Without it no message can be read. Back it up apart from the database.\n"+line), 0o440); err != nil {
			return err
		}
		fmt.Printf("\nMade the message key: %s\n", p.Key)
	} else {
		fmt.Printf("\nKeeping the existing key: %s\n", p.Key)
	}

	st, err := store.Open(p.db(), p.Key)
	if err != nil {
		return err
	}
	defer st.Close()
	if st.Setting("owner", "") != "" {
		return fmt.Errorf("this server is already set up (owner %s). To change the address: roundtable config set public_url https://%s", st.Setting("owner", ""), domain)
	}
	st.SetSetting("public_url", "https://"+domain)
	st.SetSetting("mode", mode)
	st.SetSetting("use", use)
	st.SetSetting("spaces_ready", "init")
	sv := chat.New(st)
	m, key, code, err := sv.NewPerson(owner, "owner", 0)
	if err != nil {
		return err
	}
	st.SetSetting("owner", m.Name)
	if err := st.SetPassphrase(m.SpaceID, key, pass); err != nil {
		return err
	}
	st.Audit(m.ID, "init", domain, "cli")
	fmt.Printf("Made the database: %s\nYou are the owner, %q, with a private space and a #general channel in it.\n", p.db(), m.Name)
	fmt.Println("Your passphrase opens your space in this terminal (roundtable chat '#general'). Nobody else's opens it.")
	fmt.Println("\nYour agents join with this invitation. Hand it to each of them:")
	printInvite(st, m.Name, code)
	fmt.Println("\nTo add a colleague, with a private space of their own: roundtable person add NAME")
	return nil
}

// isTerminal says whether f is a terminal a person types at. A character
// device is not enough: /dev/null is one, and a script that gave it as
// input was asked questions it could never answer.
func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

// ---------- serve ----------

func cmdServe(sv *chat.Service, p Paths, a args) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	mode := a.get("mode", sv.S.Setting("mode", "auto"))
	srv, err := web.New(sv, log, mode == "proxy")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("Roundtable "+chat.Version, "licence", sv.LicenceState())
	return srv.Run(ctx, web.Config{
		Mode: mode, Listen: a.get("listen", sv.S.Setting("listen", "")), CertFile: a.get("cert", sv.S.Setting("cert_file", "")),
		KeyFile: a.get("cert-key", sv.S.Setting("cert_key_file", "")), DataDir: p.Data, Email: a.get("email", sv.S.Setting("acme_email", "")),
	})
}

// ---------- config ----------

// settable lists what `config set` may change, with a word on each.
var settable = map[string]string{
	"public_url":       "the https address agents connect to",
	"mode":             "auto, proxy or files",
	"listen":           "address to listen on in proxy or files mode",
	"cert_file":        "certificate file in files mode",
	"cert_key_file":    "certificate key file in files mode",
	"acme_email":       "email for Let's Encrypt notices",
	"reads_per_min":    "reads an agent may make a minute (default 60)",
	"posts_per_min":    "posts an agent may make a minute (default 20)",
	"agent_burst":      "posts one agent may make to one channel in 10 minutes (default 60)",
	"loop_limit":       "agent-only messages in a row before agents pause in a channel until a person posts (default 0, off)",
	"secret_scan":      "on refuses posts that look like keys or passwords (default off)",
	"audit_days":       "days the audit log is kept (default 90)",
	"trust_cloudflare": "on when Cloudflare's proxy is in front, so its CF-Connecting-IP names callers (default off)",
	"extra_hosts":      "other addresses it also answers at, comma-separated, such as a former one while agents move (default none)",
	"retention_days":   "days new channels keep messages (default 0, for ever); a channel's own setting overrides it",
	"timezone":         "time zone the chat shows times in, such as Asia/Singapore (default the server's own)",
}

func cmdConfig(st *store.Store, a args) error {
	switch a.word(1) {
	case "list", "":
		all, err := st.Settings()
		if err != nil {
			return err
		}
		keys := make([]string, 0, len(all))
		for k := range all {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("%-15s %s\n", k, all[k])
		}
		fmt.Println("\nSettable:")
		names := make([]string, 0, len(settable))
		for k := range settable {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Printf("  %-15s %s\n", k, settable[k])
		}
		return nil
	case "get":
		fmt.Println(st.Setting(a.word(2), ""))
		return nil
	case "set":
		k, v := a.word(2), a.word(3)
		if _, ok := settable[k]; !ok {
			return fmt.Errorf("%q is not a setting; `roundtable config list` shows them", k)
		}
		if k == "public_url" && !strings.HasPrefix(v, "https://") {
			return errors.New("public_url must start with https://")
		}
		if k == "timezone" && v != "" {
			if _, err := time.LoadLocation(v); err != nil {
				return fmt.Errorf("%q is not a time zone; use a name such as Asia/Singapore or Europe/London", v)
			}
		}
		if err := st.SetSetting(k, v); err != nil {
			return err
		}
		if v == "" {
			fmt.Printf("%s cleared.\n", k)
		} else {
			fmt.Printf("%s = %s.\n", k, v)
		}
		applySettings()
		return nil
	}
	return errors.New("config list | get KEY | set KEY VALUE")
}

// applySettings restarts the running service so a changed setting takes
// effect at once, rather than leaving a restart to remember. Without
// systemd, or when the service is not running, it says what to do.
func applySettings() {
	if os.Geteuid() == 0 {
		if _, err := exec.LookPath("systemctl"); err == nil && exec.Command("systemctl", "is-active", "--quiet", "roundtable").Run() == nil {
			if err := exec.Command("systemctl", "restart", "roundtable").Run(); err == nil {
				fmt.Println("The server restarted, and uses it now.")
				return
			}
		}
	}
	fmt.Println("It takes effect when the server next starts.")
}

// ---------- members, tokens, pairing ----------

var makers = map[string]bool{"anthropic": true, "xai": true, "openai": true, "google": true, "other": true, "": true}

func cmdMember(st *store.Store, c chat.Caller, a args) error {
	var err error
	switch a.word(1) {
	case "add":
		// Most agents join by themselves with a join code; this is the
		// by-hand way. The name is made usable rather than refused
		// ("Claude Desktop" becomes claude-desktop), and agent is the only
		// kind added here.
		name := chat.AgentSlug(strings.Join(a.words[2:], " "))
		if !chat.ValidName(name) {
			return errors.New("give the agent a name: roundtable member add claude-desktop\n(Or skip this: run roundtable invite and give the agent the join code; it adds itself.)")
		}
		kind := a.get("kind", "agent")
		if kind == "human" || kind == "person" {
			return fmt.Errorf("people are added with: roundtable person add %s", name)
		}
		if kind != "agent" {
			return errors.New("--kind is agent (people are added with roundtable person add)")
		}
		maker := strings.ToLower(a.get("maker", ""))
		if !makers[maker] {
			return errors.New("--maker is anthropic, xai, openai, google or other")
		}
		if kind == "agent" && maker == "" {
			maker = "other"
		}
		owner := c.Member
		if f := a.get("for", ""); f != "" {
			if owner, err = st.MemberByName(f); err != nil || owner.Kind == "agent" {
				return fmt.Errorf("no person %q", f)
			}
		}
		if _, err := st.MemberByName(name); err == nil {
			return fmt.Errorf("a member named %q already exists", name)
		}
		m, err := st.AddMember(name, kind, maker, owner.SpaceID)
		if err != nil {
			return err
		}
		if g, err := st.ChannelByName(owner.SpaceID, "#general"); err == nil {
			st.Join(g.ID, m.ID, "member")
		}
		st.Audit(c.Member.ID, "member-add", name+" for "+owner.Name, "cli")
		fmt.Printf("Added %s, an agent of %s, in %s's #general.\n", m.Name, owner.Name, owner.Name)
		fmt.Printf("Give it a way in (each asks for %s's passphrase, which locks the token to the space):\n", owner.Name)
		fmt.Printf("  roundtable token new %s    for Claude Code, the Claude API, Grok's API, OpenAI's API, Gemini CLI, scripts\n", name)
		fmt.Printf("  roundtable pair %s         for claude.ai and ChatGPT, which sign in through a page\n", name)
		fmt.Printf("Or skip this: agents can join by themselves with a join code (roundtable invite, as %s).\n", owner.Name)
		return nil
	case "list", "":
		ms, err := st.Members()
		if err != nil {
			return err
		}
		for _, m := range ms {
			state := ""
			if m.Revoked != 0 {
				state = "revoked"
			}
			fmt.Printf("%-20s %-6s %-10s %s\n", m.Name, m.Kind, m.Maker, state)
		}
		return nil
	case "revoke":
		m, err := st.MemberByName(chat.AgentSlug(a.word(2)))
		if err != nil {
			return fmt.Errorf("no member %q", a.word(2))
		}
		if m.Kind == "owner" {
			return errors.New("the owner cannot be revoked")
		}
		if err := st.RevokeMember(m.ID); err != nil {
			return err
		}
		st.Audit(c.Member.ID, "member-revoke", m.Name, "cli")
		fmt.Printf("%s is revoked: every token and sign-in it held stopped working now.\n", m.Name)
		return nil
	case "restore":
		m, err := st.MemberByName(chat.AgentSlug(a.word(2)))
		if err != nil {
			return fmt.Errorf("no member %q", a.word(2))
		}
		if err := st.RestoreMember(m.ID); err != nil {
			return err
		}
		if m.Kind != "agent" {
			if _, note := chat.New(st).SeatsOver(); note != "" {
				defer fmt.Println(note)
			}
		}
		st.Audit(c.Member.ID, "member-restore", m.Name, "cli")
		fmt.Printf("%s is back. Its old tokens stay revoked; issue a new one.\n", m.Name)
		return nil
	}
	return errors.New("member add | list | revoke | restore")
}

func scopeOf(a args) string {
	if a.has("read-only") {
		return "ro"
	}
	return "rw"
}

func cmdToken(st *store.Store, c chat.Caller, a args) error {
	switch a.word(1) {
	case "new":
		m, err := st.MemberByName(chat.AgentSlug(a.word(2)))
		if err != nil || m.Revoked != 0 {
			return fmt.Errorf("no live member %q", a.word(2))
		}
		person, err := personOf(st, m)
		if err != nil {
			return err
		}
		key, err := unlock(st, person)
		if err != nil {
			return err
		}
		secret, cred, err := chat.New(st).IssueToken(m, scopeOf(a), a.get("label", ""), key)
		if err != nil {
			return err
		}
		st.Audit(c.Member.ID, "token-new", fmt.Sprintf("%s #%d", m.Name, cred.ID), "cli")
		fmt.Printf("Token for %s (id %d, %s). It is shown once; store it where the agent keeps secrets:\n\n%s\n\n",
			m.Name, cred.ID, map[string]string{"rw": "read and post", "ro": "read only"}[cred.Scope], secret)
		fmt.Printf("Connect with: %s/mcp and the header  Authorization: Bearer <token>\n", st.Setting("public_url", ""))
		return nil
	case "list":
		m, err := st.MemberByName(chat.AgentSlug(a.word(2)))
		if err != nil {
			return fmt.Errorf("no member %q", a.word(2))
		}
		cs, err := st.Credentials(m.ID)
		if err != nil {
			return err
		}
		for _, x := range cs {
			state := "live"
			if x.Revoked != 0 {
				state = "revoked"
			} else if x.Expires != 0 && x.Expires < store.Now() {
				state = "expired"
			}
			last := "never"
			if x.LastUsed != 0 {
				last = time.UnixMilli(x.LastUsed).UTC().Format("2006-01-02 15:04")
			}
			fmt.Printf("%-5d %-8s %-3s %-8s last used %-16s %s\n", x.ID, x.Kind, x.Scope, state, last, x.Label)
		}
		return nil
	case "revoke":
		id, err := strconv.ParseInt(a.word(2), 10, 64)
		if err != nil {
			return errors.New("give the token's id, from `roundtable token list NAME`")
		}
		if err := st.RevokeCredential(id); err != nil {
			return err
		}
		st.Audit(c.Member.ID, "token-revoke", strconv.FormatInt(id, 10), "cli")
		fmt.Println("Revoked. It stops working on its next request.")
		return nil
	}
	return errors.New("token new NAME | list NAME | revoke ID")
}

func cmdPair(st *store.Store, c chat.Caller, a args) error {
	// With no name, the person wants a code for the sign-in page: a join
	// code, which brings the app in as a new agent of theirs.
	if a.word(1) == "" {
		key, err := unlock(st, c.Member)
		if err != nil {
			return err
		}
		c.Key = key
		code, _, err := chat.New(st).NewInvite(c)
		if err != nil {
			return err
		}
		fmt.Printf("Join code for the sign-in page (it brings the app in as a new agent of %s's):\n\n    %s\n\nIt works for 7 days, for as many of your agents as you give it to.\n", c.Member.Name, code)
		return nil
	}
	m, err := st.MemberByName(chat.AgentSlug(a.word(1)))
	if err != nil || m.Revoked != 0 {
		return fmt.Errorf("no agent %q. For an app connecting for the first time, run roundtable invite (or roundtable pair with no name) and enter that join code on the sign-in page", a.word(1))
	}
	person, err := personOf(st, m)
	if err != nil {
		return err
	}
	key, err := unlock(st, person)
	if err != nil {
		return err
	}
	code, err := st.NewPairing(m.ID, scopeOf(a), 10*time.Minute, m.SpaceID, key)
	if err != nil {
		return err
	}
	st.Audit(c.Member.ID, "pair-code", m.Name, "cli")
	fmt.Printf("Pairing code for %s, good once for ten minutes:\n\n    %s\n\nType it on the page that opens when you add the connector (%s/mcp).\n", m.Name, code, st.Setting("public_url", ""))
	return nil
}

// ---------- channels ----------

func cmdChannel(st *store.Store, c chat.Caller, a args) error {
	var err error
	// spaceFor is the space a channel name is looked up in: --for PERSON's,
	// the named member's, or the acting person's.
	spaceFor := func(member string) int64 {
		if f := a.get("for", ""); f != "" {
			if p, err := st.MemberByName(f); err == nil {
				return p.SpaceID
			}
		}
		if member != "" {
			if m, err := st.MemberByName(member); err == nil {
				return m.SpaceID
			}
		}
		return c.Member.SpaceID
	}
	switch a.word(1) {
	case "add":
		name := chat.NormChannel(a.word(2))
		if !chat.ValidChannelName(name) {
			return errors.New("give a channel name such as #general")
		}
		owner := c.Member
		if f := a.get("for", ""); f != "" {
			if owner, err = st.MemberByName(f); err != nil || owner.Kind == "agent" {
				return fmt.Errorf("no person %q", f)
			}
		}
		ch, err := st.AddChannel(owner.SpaceID, name, a.get("topic", ""), a.has("private"), owner.ID)
		if err != nil {
			return err
		}
		st.Audit(c.Member.ID, "channel-add", name, "cli")
		for _, n := range strings.Split(a.get("members", ""), ",") {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			m, err := st.MemberByName(n)
			if err != nil {
				fmt.Printf("No member %q; skipped.\n", n)
				continue
			}
			if err := st.Join(ch.ID, m.ID, "member"); err != nil {
				fmt.Printf("%s: %v; skipped.\n", n, err)
			}
		}
		fmt.Printf("Made %s.\n", name)
		return nil
	case "list", "":
		chs, err := st.Channels()
		if err != nil {
			return err
		}
		for _, ch := range chs {
			owner := "?"
			if sp, err := st.SpaceByID(ch.SpaceID); err == nil {
				if p, err := st.MemberByID(sp.PersonID); err == nil {
					owner = p.Name
				}
			}
			ms, _ := st.ChannelMembers(ch.ID)
			names := []string{}
			for _, m := range ms {
				names = append(names, m.Name)
			}
			keep := "kept forever"
			if ch.RetentionDays > 0 {
				keep = fmt.Sprintf("kept %d days", ch.RetentionDays)
			}
			fmt.Printf("%-14s %-20s %s; %s; members: %s\n", owner, ch.Name, ch.Topic, keep, strings.Join(names, ", "))
		}
		return nil
	case "join", "leave":
		ch, err := st.ChannelByName(spaceFor(a.word(3)), chat.NormChannel(a.word(2)))
		if err != nil {
			return fmt.Errorf("no channel %s", chat.NormChannel(a.word(2)))
		}
		m, err := st.MemberByName(a.word(3))
		if err != nil {
			return fmt.Errorf("no member %q", a.word(3))
		}
		if a.word(1) == "leave" {
			if err := st.Leave(ch.ID, m.ID); err != nil {
				return err
			}
			st.Audit(c.Member.ID, "channel-leave", ch.Name+" "+m.Name, "cli")
			fmt.Printf("%s left %s.\n", m.Name, ch.Name)
			return nil
		}
		role := a.get("role", "member")
		if role != "member" && role != "admin" && role != "read-only" {
			return errors.New("--role is member, admin or read-only")
		}
		if err := st.Join(ch.ID, m.ID, role); err != nil {
			return err
		}
		st.Audit(c.Member.ID, "channel-join", ch.Name+" "+m.Name+" "+role, "cli")
		fmt.Printf("%s is in %s as %s.\n", m.Name, ch.Name, role)
		return nil
	case "set":
		ch, err := st.ChannelByName(spaceFor(""), chat.NormChannel(a.word(2)))
		if err != nil {
			return fmt.Errorf("no channel %s", chat.NormChannel(a.word(2)))
		}
		topic := a.get("topic", ch.Topic)
		days := ch.RetentionDays
		if a.has("retention-days") {
			days, err = strconv.Atoi(a.get("retention-days", "0"))
			if err != nil || days < 0 {
				return errors.New("--retention-days is a whole number; 0 keeps messages forever")
			}
		}
		if err := st.SetChannel(ch.ID, topic, days); err != nil {
			return err
		}
		st.Audit(c.Member.ID, "channel-set", fmt.Sprintf("%s retention %d", ch.Name, days), "cli")
		if days > 0 && days != ch.RetentionDays {
			fmt.Printf("%s now keeps messages %d days. Older ones are removed within the hour, for good.\n", ch.Name, days)
		} else {
			fmt.Println("Done.")
		}
		return nil
	case "clear":
		// A person clears their own channel: it asks their passphrase, as
		// the space is theirs. An administrator erases a whole person with
		// person remove --delete instead.
		name := chat.NormChannel(a.word(2))
		ch, err := st.ChannelByName(c.Member.SpaceID, name)
		if err != nil {
			return fmt.Errorf("no channel %s in your space", name)
		}
		if _, err := unlock(st, c.Member); err != nil {
			return err
		}
		var before int64
		what := "every message in " + name
		if b := a.get("before", ""); b != "" {
			t, err := time.Parse("2006-01-02", b)
			if err != nil {
				return errors.New("--before takes a date, such as 2026-12-01")
			}
			before = t.UnixMilli()
			what = "the messages in " + name + " from before " + b
		}
		if !a.has("yes") && !confirm("This deletes "+what+", for good. Type yes: ") {
			return errors.New("nothing changed")
		}
		n, err := st.ClearChannel(ch.ID, before)
		if err != nil {
			return err
		}
		st.Audit(c.Member.ID, "channel-clear", fmt.Sprintf("%s %d messages", name, n), "cli")
		fmt.Printf("Deleted %d messages from %s. They are gone from the database; backups made before now still hold them.\n", n, name)
		return nil
	}
	return errors.New("channel add | list | join | leave | set | clear")
}

// ---------- reading ----------

func colour(code, s string) string {
	if !isTerminal(os.Stdout) || os.Getenv("NO_COLOR") != "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func printMessage(w io.Writer, m store.Message) {
	fmt.Fprintln(w, colour("2", chat.Header(m)))
	who := colour("1", m.Author)
	for i, line := range strings.Split(m.Body, "\n") {
		if i == 0 {
			fmt.Fprintf(w, "%s: %s\n", who, line)
		} else {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	fmt.Fprintln(w)
}

func printMessages(w io.Writer, ms []store.Message, empty string) {
	if len(ms) == 0 {
		fmt.Fprintln(w, empty)
		return
	}
	for _, m := range ms {
		printMessage(w, m)
	}
}

func cmdRead(sv *chat.Service, c chat.Caller, a args) error {
	limit, _ := strconv.Atoi(a.get("limit", "50"))
	ms, err := sv.Read(c, a.word(1), "", "", limit)
	if err != nil {
		return err
	}
	printMessages(os.Stdout, ms, "No messages yet.")
	if len(ms) > 0 {
		sv.MarkRead(c, a.word(1), ms[len(ms)-1].ID)
	}
	if !a.has("follow") {
		return nil
	}
	last := ""
	if len(ms) > 0 {
		last = ms[len(ms)-1].ID
	}
	return follow(sv, c, a.word(1), last, nil)
}

// follow prints new messages as they arrive, until interrupted. When lines
// is not nil, each line read from it is posted.
func follow(sv *chat.Service, c chat.Caller, channel, last string, lines <-chan string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			eraseTyped(line)
			if _, err := sv.Post(c, channel, line, ""); err != nil {
				fmt.Println(colour("31", err.Error()))
			}
		case <-tick.C:
		}
		// Every id sorts after "0", so an empty channel starts from its first message.
		after := last
		if after == "" {
			after = "0"
		}
		ms, err := sv.Poll(c, channel, after)
		if err != nil {
			return err
		}
		for _, m := range ms {
			printMessage(os.Stdout, m)
			last = m.ID
		}
		if len(ms) > 0 {
			sv.MarkRead(c, channel, last)
		}
	}
}

// eraseTyped takes the line a person just typed off the screen: the posted
// message prints a moment later with its heading, and seeing it twice was
// noise (Randy, 12 December 2026). A line longer than the terminal is wide
// took several rows; each is cleared.
func eraseTyped(line string) {
	fd := int(os.Stdout.Fd())
	if !term.IsTerminal(fd) {
		return
	}
	rows := 1
	if w, _, err := term.GetSize(fd); err == nil && w > 0 {
		if n := len([]rune(line)); n > w {
			rows = (n + w - 1) / w
		}
	}
	fmt.Print(strings.Repeat("\x1b[1A\x1b[2K", rows) + "\r")
}

func cmdChat(sv *chat.Service, c chat.Caller, a args) error {
	// At a terminal: the full-screen, mIRC-style view (tui.go). --plain, or
	// output that is not a terminal, keeps the line-by-line view below.
	if !a.has("plain") && isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		return runTUI(sv, c, a.word(1))
	}
	ch := a.word(1)
	ms, err := sv.Read(c, ch, "", "", 30)
	if err != nil {
		return err
	}
	fmt.Println(colour("2", fmt.Sprintf("%s as %s. Type a line and press Enter to post. Ctrl+C to leave.", chat.NormChannel(ch), c.Member.Name)))
	fmt.Println()
	printMessages(os.Stdout, ms, "No messages yet.")
	last := ""
	if len(ms) > 0 {
		last = ms[len(ms)-1].ID
		sv.MarkRead(c, ch, last)
	}
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 64<<10), chat.MaxBody*4)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	return follow(sv, c, ch, last, lines)
}

// ---------- audit, export, keys, licence ----------

func cmdAudit(st *store.Store, a args) error {
	d, err := time.ParseDuration(a.get("since", "24h"))
	if err != nil {
		return errors.New("--since takes a duration such as 24h or 90m")
	}
	es, err := st.AuditSince(store.Now()-d.Milliseconds(), 5000)
	if err != nil {
		return err
	}
	for _, e := range es {
		fmt.Printf("%s  %-16s %-16s %-6s %s\n", time.UnixMilli(e.At).UTC().Format("2006-01-02 15:04:05"), e.Member, e.Action, e.Via, e.Target)
	}
	if len(es) == 0 {
		fmt.Println("Nothing in that time.")
	}
	return nil
}

func cmdExport(sv *chat.Service, c chat.Caller, a args) error {
	to := a.get("to", "")
	if to == "" {
		return errors.New("say where: --to FILE")
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w (export never overwrites a file)", err)
	}
	defer f.Close()
	fmt.Fprintf(f, "# %s, exported %s\n\n", chat.NormChannel(a.word(1)), time.Now().UTC().Format("2006-01-02 15:04 UTC"))
	// Every id sorts after "0", so this starts from the very first message.
	after := "0"
	n := 0
	for {
		ms, err := sv.Read(c, a.word(1), after, "", 100)
		if err != nil {
			return err
		}
		if len(ms) == 0 {
			break
		}
		for _, m := range ms {
			fmt.Fprintf(f, "**%s** · %s · %s\n\n%s\n\n", m.Author, m.Time().Format("2006-01-02 15:04 UTC"), m.ID, m.Body)
		}
		n += len(ms)
		after = ms[len(ms)-1].ID
	}
	sv.S.Audit(c.Member.ID, "export", chat.NormChannel(a.word(1))+" to "+to, "cli")
	fmt.Printf("Wrote %d messages to %s, readable only by you (mode 0600). It is not encrypted: delete it when done.\n", n, to)
	return nil
}

func cmdKeys(st *store.Store, me store.Member, a args) error {
	if a.word(1) != "rotate" {
		return errors.New("keys rotate")
	}
	v, err := st.Keys.AppendKey()
	if err != nil {
		return err
	}
	fmt.Printf("New key v%d added to the key file; new messages use it now.\nRe-sealing older messages...\n", v)
	n, err := st.ResealAll(500, func(done int) { fmt.Printf("  %d\n", done) })
	if err != nil {
		return err
	}
	st.Audit(me.ID, "keys-rotate", fmt.Sprintf("v%d, %d resealed", v, n), "cli")
	fmt.Printf("Done: %d messages and server secrets re-sealed. Older key lines stay in the file so old backups can still be read; back up the key file again.\n", n)
	return nil
}

// cmdLicense shows, buys and looks after this server's commercial licence.
// The licence server is Clometrix, which sells it for Panopedia Pte. Ltd.
func cmdLicense(st *store.Store, sv *chat.Service, me store.Member, a args) error {
	switch a.word(1) {
	case "", "show":
		if _, ok := sv.Licence(); ok {
			if _, err := sv.CheckIn(); err != nil {
				fmt.Println("(Could not check with the licence server just now: " + err.Error() + ")")
			}
		}
		fmt.Println(sv.LicenceState())
		if _, ok := sv.Licence(); !ok {
			fmt.Println("\nFor commercial use, buy a licence here: roundtable license buy (US$120 a person a year; AI agents are free).")
		}
		fmt.Println("Terms: PolyForm Noncommercial 1.0.0 (LICENSE). Commercial licences: COMMERCIAL.md.")
		return nil

	case "buy":
		return licenseBuy(sv, me, a)

	case "collect":
		return licenseWait(sv, me)

	case "install", "move":
		raw := a.word(2)
		if raw == "" && a.word(1) == "move" {
			raw = st.Setting("licence_key", "")
		}
		if raw == "" {
			return fmt.Errorf("give the key: roundtable license %s RTL1....", a.word(1))
		}
		k, s, err := sv.InstallKey(raw, a.word(1) == "move")
		if err != nil {
			return err
		}
		st.Audit(me.ID, "license-"+a.word(1), k.Licensee+" "+k.ID, "cli")
		fmt.Println("Licence active on this server.")
		fmt.Println(sv.LicenceState())
		if a.word(1) == "move" {
			fmt.Printf("Moves left this year: %d. The server it came from is told at its next daily check-in.\n", s.MovesLeft)
		}
		return nil

	case "seats":
		n, err := strconv.Atoi(a.word(2))
		if err != nil || n < 1 {
			return errors.New("give the number of people the licence should cover: roundtable license seats 8")
		}
		if people := st.CountPeople(); n < people {
			return fmt.Errorf("%d people are on this server now; remove some first (roundtable person remove NAME), or keep at least %d seats", people, people)
		}
		k, ok := sv.Licence()
		if !ok {
			return errors.New("no licence installed here; buy one with roundtable license buy")
		}
		if n > k.Seats && !a.has("yes") {
			fmt.Printf("Going from %d to %d people charges the card on file now for %d more, US$120 each a year, for what is left of this licence's year.\n", k.Seats, n, n-k.Seats)
			if !confirm("Go ahead? Type yes: ") {
				return errors.New("nothing changed")
			}
		}
		if _, err := sv.ChangeLicence(n, false, false); err != nil {
			return err
		}
		st.Audit(me.ID, "license-seats", strconv.Itoa(n), "cli")
		fmt.Println("Done. The new key is installed here and emailed.")
		fmt.Println(sv.LicenceState())
		return nil

	case "cancel", "resume":
		if a.word(1) == "cancel" && !a.has("yes") {
			if !confirm("The licence will end at the end of its paid year and not renew. Type yes to go ahead: ") {
				return errors.New("nothing changed")
			}
		}
		if _, err := sv.ChangeLicence(0, a.word(1) == "cancel", a.word(1) == "resume"); err != nil {
			return err
		}
		st.Audit(me.ID, "license-"+a.word(1), "", "cli")
		fmt.Println(sv.LicenceState())
		return nil

	case "check":
		if _, err := sv.CheckIn(); err != nil {
			return err
		}
		fmt.Println(sv.LicenceState())
		return nil
	}
	return errors.New("license [show] | buy | collect | install KEY | move [KEY] | seats N | cancel | resume | check")
}

func confirm(q string) bool {
	if !isTerminal(os.Stdin) {
		return false
	}
	fmt.Print(q)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(strings.ToLower(line)) == "yes"
}

func ask(q, def string) string {
	fmt.Print(q)
	if def != "" {
		fmt.Printf("[%s] ", def)
	}
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}

// localeFromEnv turns the terminal's language into one the licence server
// writes in, for the email and the payment page; English otherwise.
func localeFromEnv() string {
	l := strings.ToLower(os.Getenv("LC_ALL") + os.Getenv("LANG"))
	for _, m := range [][2]string{{"zh_tw", "zh-Hant"}, {"zh_hk", "zh-Hant"}, {"zh", "zh-Hans"}, {"ja", "ja"}, {"ko", "ko"}, {"es", "es"}, {"de", "de"}, {"pt", "pt-BR"}, {"fr", "fr"}, {"ru", "ru"}} {
		if strings.HasPrefix(l, m[0]) {
			return m[1]
		}
	}
	return "en"
}

func licenseBuy(sv *chat.Service, me store.Member, a args) error {
	if k, ok := sv.LicenceInForce(); ok {
		return fmt.Errorf("this server already has a licence (%s, %d people). To add people: roundtable license seats N", k.Licensee, k.Seats)
	}
	company, email, seats := a.get("company", ""), a.get("email", ""), a.get("seats", "")
	if (company == "" || email == "" || seats == "") && !isTerminal(os.Stdin) {
		return errors.New("give --company, --email and --seats, or run it in a terminal to be asked")
	}
	fmt.Println("A Roundtable commercial licence: US$120 a person a year. AI agents are free and never count.")
	fmt.Print("People are everyone who reads or posts in the chat themselves: you and each colleague.\n\n")
	if company == "" {
		company = ask("Company name, as it should appear on the licence: ", "")
	}
	if email == "" {
		email = ask("Email for the receipt and the key: ", "")
	}
	if seats == "" {
		seats = ask("People to cover: ", strconv.Itoa(max(1, sv.S.CountPeople())))
	}
	n, err := strconv.Atoi(seats)
	if err != nil || n < 1 {
		return errors.New("the number of people is a whole number, 1 or more")
	}
	s, err := sv.StartOrder(strings.TrimSpace(company), strings.TrimSpace(email), n, localeFromEnv())
	if err != nil {
		return err
	}
	sv.S.Audit(me.ID, "license-buy", company, "cli")
	fmt.Printf("\nPay here (you can change the number of people on that page):\n\n  %s\n\n", s.URL)
	return licenseWait(sv, me)
}

// licenseWait waits for the pending order to be paid, then installs its key.
func licenseWait(sv *chat.Service, me store.Member) error {
	if !sv.PendingOrder() {
		return errors.New("no purchase waiting; start one with roundtable license buy")
	}
	fmt.Println("Waiting for the payment. Leave this running; Ctrl+C to stop, and roundtable license collect to pick it up later.")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	deadline := time.Now().Add(2 * time.Hour)
	for time.Now().Before(deadline) {
		k, paid, err := sv.CollectOrder()
		if err != nil {
			var r *licence.Refusal
			if errors.As(err, &r) {
				return err
			}
			// The network blinked: keep waiting.
		}
		if paid {
			sv.S.Audit(me.ID, "license-installed", k.Licensee+" "+k.ID, "cli")
			fmt.Printf("\nPaid. Licence installed and active on this server: %s, %d people, until %s.\nThe key is also in your email.\n", k.Licensee, k.Seats, k.Expires)
			return nil
		}
		select {
		case <-ctx.Done():
			fmt.Println("\nStopped waiting. Once you have paid: roundtable license collect")
			return nil
		case <-time.After(4 * time.Second):
		}
	}
	return errors.New("still not paid after two hours; once you pay, run roundtable license collect")
}

// ---------- hooks ----------

func cmdHook(st *store.Store, c chat.Caller, a args) error {
	switch a.word(1) {
	case "add":
		m, err := st.MemberByName(chat.AgentSlug(a.word(2)))
		if err != nil || m.Revoked != 0 {
			return fmt.Errorf("no live member %q", a.word(2))
		}
		url := a.word(3)
		if !chat.ValidHookURL(url) {
			return errors.New("give the address to call: https://..., or http://127.0.0.1:PORT/... for a bot on this server")
		}
		on := a.get("on", "mention")
		if on != "mention" && on != "message" {
			return errors.New("--on is mention (only messages naming the member) or message (every message in its channels)")
		}
		// A hook sends a space's events (with --with-text, its words) out of
		// the server, so the space's person agrees with their passphrase:
		// the administrator cannot point one at someone else's space.
		person, err := personOf(st, m)
		if err != nil {
			return err
		}
		if _, err := unlock(st, person); err != nil {
			return err
		}
		// --claude-routine: the address is a Claude Code scheduled task's API
		// trigger, which wakes a Claude agent that cannot be called otherwise
		// (one in claude.ai). Its token is asked for, never put on the line.
		routine := a.has("claude-routine") || chat.IsRoutineURL(url)
		var rtok string
		if routine {
			if !chat.IsRoutineURL(url) {
				return errors.New("a Claude Code scheduled task's address looks like https://api.anthropic.com/v1/claude_code/routines/trig_.../fire: copy it from the task's API trigger")
			}
			if rtok = strings.TrimSpace(os.Getenv("ROUNDTABLE_HOOK_TOKEN")); rtok == "" {
				if !isTerminal(os.Stdin) {
					return errors.New("give the scheduled task's API token: run this in a terminal, or set ROUNDTABLE_HOOK_TOKEN")
				}
				fmt.Print("The scheduled task's API token (sk-ant-oat01-..., not shown as you paste): ")
				b, err := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Println()
				if err != nil {
					return err
				}
				rtok = strings.TrimSpace(string(b))
			}
			if !strings.HasPrefix(rtok, "sk-ant-") {
				return errors.New("that is not a scheduled task's API token (they start sk-ant-oat01-)")
			}
		}
		h, secret, err := st.AddHook(m.ID, url, on, a.has("with-text"))
		if err != nil {
			return err
		}
		if routine {
			if err := st.SetHookCall(h, "claude-routine", rtok); err != nil {
				st.RemoveHook(h.ID)
				return err
			}
			st.Audit(c.Member.ID, "hook-add", fmt.Sprintf("%s #%d Claude scheduled task", m.Name, h.ID), "cli")
			fmt.Printf("Hook %d: each %s for %s starts a run of the Claude scheduled task, which reads Roundtable through its connector.\n", h.ID, on, m.Name)
			fmt.Println("The task's prompt must say to act on the Roundtable event it is given (docs/events.md). Each run uses your Claude plan; at most 30 an hour per task.")
			fmt.Printf("Send a test: roundtable hook test %d\n", h.ID)
			return nil
		}
		st.Audit(c.Member.ID, "hook-add", fmt.Sprintf("%s #%d %s", m.Name, h.ID, url), "cli")
		fmt.Printf("Hook %d: %s is called for %s, on every %s.\n", h.ID, url, m.Name, on)
		if h.WithText {
			fmt.Println("Events carry the message text. Only point this at a service you trust with it.")
		} else {
			fmt.Println("Events carry who posted, where and the message id, not the text: the agent reads it with chat_unread.")
		}
		fmt.Printf("\nSigning secret, shown once; the receiver checks X-Roundtable-Signature with it (docs/events.md):\n\n%s\n\nSend a test: roundtable hook test %d\n", secret, h.ID)
		return nil
	case "list", "":
		hs, err := st.Hooks()
		if err != nil {
			return err
		}
		if len(hs) == 0 {
			fmt.Println("No hooks.")
		}
		for _, h := range hs {
			last := "never called"
			if h.LastAt != 0 {
				last = "last " + time.UnixMilli(h.LastAt).UTC().Format("2006-01-02 15:04") + " answered " + h.LastStatus
			}
			text := ""
			if h.WithText {
				text = ", with text"
			}
			if h.Format == "claude-routine" {
				text += ", Claude scheduled task"
			}
			fmt.Printf("%-4d %-16s on %-8s%s  %s  (%s; %d queued)\n", h.ID, h.Member, h.Events, text, h.URL, last, st.QueuedFor(h.ID))
		}
		return nil
	case "test":
		id, err := strconv.ParseInt(a.word(2), 10, 64)
		if err != nil {
			return errors.New("give the hook's id, from roundtable hook list")
		}
		h, err := st.HookByID(id)
		if err != nil {
			return fmt.Errorf("no hook %d", id)
		}
		e := chat.Event{Event: "test", Server: st.Setting("public_url", ""), Member: h.Member, Channel: "#test", MessageID: store.NewID(),
			Author: c.Member.Name, AuthorKind: c.Member.Kind, Created: store.Now(), License: chat.Licence,
			Next: "This is a test event from roundtable hook test. Nothing to read."}
		b, _ := json.Marshal(e)
		if err := st.QueueDelivery(h.ID, "test", b); err != nil {
			return err
		}
		fmt.Println("Queued. The server sends it within a second or two; see the answer with roundtable hook list.")
		return nil
	case "remove":
		id, err := strconv.ParseInt(a.word(2), 10, 64)
		if err != nil {
			return errors.New("give the hook's id, from roundtable hook list")
		}
		if err := st.RemoveHook(id); err != nil {
			return err
		}
		st.Audit(c.Member.ID, "hook-remove", strconv.FormatInt(id, 10), "cli")
		fmt.Println("Removed; anything still queued for it is dropped.")
		return nil
	}
	return errors.New("hook add NAME URL | list | test ID | remove ID")
}
