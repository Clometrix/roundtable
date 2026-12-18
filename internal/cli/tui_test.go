// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// screenText is what a simulated screen shows, one string a row.
func screenText(s tcell.SimulationScreen) []string {
	cells, w, h := s.GetContents()
	out := make([]string, h)
	for y := 0; y < h; y++ {
		var b strings.Builder
		for x := 0; x < w; x++ {
			c := cells[y*w+x]
			if len(c.Runes) == 0 {
				b.WriteRune(' ')
			} else {
				b.WriteString(string(c.Runes))
			}
		}
		out[y] = strings.TrimRight(b.String(), " ")
	}
	return out
}

func typeLine(t *tui, line string) bool {
	for _, r := range line {
		t.handle(tcell.NewEventKey(tcell.KeyRune, r, tcell.ModNone))
	}
	return t.handle(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone))
}

// TestFullScreenChat: the mIRC-style view shows the channel bar, messages
// as [hh:mm] <nick> text, the nick list with @ and +, and posts what is
// typed; /join switches channel and /quit leaves.
func TestFullScreenChat(t *testing.T) {
	dir := t.TempDir()
	line, _ := store.NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, err := store.Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sv := chat.New(st)
	randy, key, _, _ := sv.NewPerson("randy", "owner", 0)
	claude, _ := sv.AddAgent(randy.SpaceID, "claude", "anthropic")
	st.AddChannel(randy.SpaceID, "#dev", "Builds", false, randy.ID)
	me := chat.Caller{Member: randy, Scope: "rw", Via: "cli", Key: key}
	sv.Post(chat.Caller{Member: claude, Scope: "rw", Via: "cli", Key: key}, "#general", "Hello @randy, the build is green", "")

	s := tcell.NewSimulationScreen("UTF-8")
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(100, 20)
	v := newTUI(sv, me, s)
	if err := v.open("#general"); err != nil {
		t.Fatal(err)
	}
	v.render()
	all := strings.Join(screenText(s), "\n")
	for _, want := range []string{" #dev ", "#general\n#general", "<claude> Hello @randy, the build is green", "@randy", "+claude", "[#general] "} {
		if !strings.Contains(all, want) {
			t.Fatalf("screen lacks %q:\n%s", want, all)
		}
	}

	// Each member present has a colour of their own.
	seen := map[tcell.Color]string{}
	for _, n := range v.nicks {
		c := v.colourOf(n.Name)
		if other, dup := seen[c]; dup {
			t.Fatalf("%s and %s share a colour", n.Name, other)
		}
		seen[c] = n.Name
	}

	// Typed and Entered: posted once, shown once, as <randy>.
	if typeLine(v, "Looks good, ship it") {
		t.Fatal("a message quit the chat")
	}
	v.render()
	all = strings.Join(screenText(s), "\n")
	if strings.Count(all, "Looks good, ship it") != 1 || !strings.Contains(all, "<randy> Looks good, ship it") {
		t.Fatalf("posted line:\n%s", all)
	}
	if ms, _ := st.Messages(1, "", "", 10, key); len(ms) != 2 {
		t.Fatalf("want 2 messages stored, got %d", len(ms))
	}

	// /join switches; an unknown command says what there is; /quit leaves.
	typeLine(v, "/join dev")
	v.render()
	if v.cur != "#dev" || !strings.Contains(strings.Join(screenText(s), "\n"), "#dev: Builds") {
		t.Fatalf("after /join dev: %s\n%s", v.cur, strings.Join(screenText(s), "\n"))
	}
	typeLine(v, "/nope")
	if !strings.Contains(v.status, "/join #channel") {
		t.Fatalf("unknown command: %q", v.status)
	}
	if !typeLine(v, "/quit") {
		t.Fatal("/quit did not leave")
	}

	// A long message wraps under its text, and a narrow window drops the
	// nick list rather than the words.
	s.SetSize(50, 12)
	v.switchTo("#general")
	sv.Post(me, "#general", strings.Repeat("word ", 30), "")
	v.poll()
	v.render()
	rows := screenText(s)
	for _, r := range rows {
		if len([]rune(r)) > 50 {
			t.Fatalf("a row wider than the screen: %q", r)
		}
	}
	if strings.Contains(strings.Join(rows, "\n"), "+claude") {
		t.Fatal("nick list drawn in a 50-column window")
	}
}

func TestWrap(t *testing.T) {
	got := wrap("the quick brown fox jumps", 10, 8)
	want := []string{"the quick", "brown", "fox", "jumps"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("wrap: %q", got)
	}
	if got := wrap("abcdefghijkl", 5, 5); strings.Join(got, "|") != "abcde|fghij|kl" {
		t.Fatalf("wrap with no spaces: %q", got)
	}
}

// TestScrollBack: PgUp past the oldest message loaded brings in the hundred
// before it, so the whole history can be read, not only the newest hundred
// (0.8.3), and stops asking once the first message is here.
func TestScrollBack(t *testing.T) {
	dir := t.TempDir()
	line, _ := store.NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, err := store.Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sv := chat.New(st)
	randy, key, _, _ := sv.NewPerson("randy", "owner", 0)
	me := chat.Caller{Member: randy, Scope: "rw", Via: "cli", Key: key}
	for i := 1; i <= 250; i++ {
		if _, _, err := st.InsertMessage(1, randy.ID, "", fmt.Sprintf("message %d", i), nil, key); err != nil {
			t.Fatal(err)
		}
	}

	s := tcell.NewSimulationScreen("UTF-8")
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(100, 20)
	v := newTUI(sv, me, s)
	if err := v.open("#general"); err != nil {
		t.Fatal(err)
	}
	v.render()
	if n := len(v.msgs["#general"]); n != 100 {
		t.Fatalf("first load: %d messages, want 100", n)
	}
	for i := 0; i < 200 && !strings.Contains(strings.Join(screenText(s), "\n"), "message 1\n"); i++ {
		v.handle(tcell.NewEventKey(tcell.KeyPgUp, 0, tcell.ModNone))
		v.render()
	}
	if n := len(v.msgs["#general"]); n != 250 {
		t.Fatalf("after scrolling back: %d messages loaded, want 250", n)
	}
	if !v.begun["#general"] {
		t.Fatal("the first message is loaded but the channel is not marked begun")
	}
	if !strings.Contains(strings.Join(screenText(s), "\n"), "> message 1") {
		t.Fatalf("message 1 never shown:\n%s", strings.Join(screenText(s), "\n"))
	}
}

// TestTimezone: the timezone setting decides the times shown, whatever the
// server's own zone (0.8.4).
func TestTimezone(t *testing.T) {
	dir := t.TempDir()
	line, _ := store.NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, err := store.Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sv := chat.New(st)
	randy, key, _, _ := sv.NewPerson("randy", "owner", 0)
	me := chat.Caller{Member: randy, Scope: "rw", Via: "cli", Key: key}
	st.InsertMessage(1, randy.ID, "", "what time is it", nil, key)
	st.SetSetting("timezone", "Asia/Singapore")

	s := tcell.NewSimulationScreen("UTF-8")
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(100, 20)
	v := newTUI(sv, me, s)
	if v.loc.String() != "Asia/Singapore" {
		t.Fatalf("zone %s, want Asia/Singapore", v.loc)
	}
	v.open("#general")
	v.render()
	want := "[" + v.msgs["#general"][0].Time().In(v.loc).Format("15:04") + "] <randy> what time is it"
	if !strings.Contains(strings.Join(screenText(s), "\n"), want) {
		t.Fatalf("screen lacks %q:\n%s", want, strings.Join(screenText(s), "\n"))
	}
}

// TestRowsKept: typing and redrawing lay the messages out once; a new
// message, a new width or another channel lays them out again (0.8.8).
func TestRowsKept(t *testing.T) {
	dir := t.TempDir()
	line, _ := store.NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, err := store.Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sv := chat.New(st)
	randy, key, _, _ := sv.NewPerson("randy", "owner", 0)
	me := chat.Caller{Member: randy, Scope: "rw", Via: "cli", Key: key}
	long := strings.Repeat("a long line of chat text, ", 200)
	for i := 1; i <= 100; i++ {
		if _, _, err := st.InsertMessage(1, randy.ID, "", fmt.Sprintf("message %d %s", i, long), nil, key); err != nil {
			t.Fatal(err)
		}
	}
	s := tcell.NewSimulationScreen("UTF-8")
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(100, 30)
	v := newTUI(sv, me, s)
	if err := v.open("#general"); err != nil {
		t.Fatal(err)
	}
	v.render()
	kept := v.rows
	if len(kept) == 0 {
		t.Fatal("no rows laid out")
	}
	for _, r := range "hello" {
		v.handle(tcell.NewEventKey(tcell.KeyRune, r, tcell.ModNone))
		v.render()
	}
	if &v.rows[0] != &kept[0] {
		t.Fatal("typing laid the messages out again")
	}
	if _, _, err := st.InsertMessage(1, randy.ID, "", "a new one", nil, key); err != nil {
		t.Fatal(err)
	}
	v.poll()
	v.render()
	if &v.rows[0] == &kept[0] {
		t.Fatal("a new message did not lay the messages out again")
	}
	if !strings.Contains(strings.Join(screenText(s), "\n"), "a new one") {
		t.Fatal("the new message is not on screen")
	}
	kept = v.rows
	s.SetSize(80, 30)
	v.render()
	if &v.rows[0] == &kept[0] {
		t.Fatal("a new width did not lay the messages out again")
	}
}

// BenchmarkKeyDraw: a key press's draw with a hundred long messages.
func BenchmarkKeyDraw(b *testing.B) {
	dir := b.TempDir()
	line, _ := store.NewKeyLine(1)
	os.WriteFile(filepath.Join(dir, "key"), []byte(line), 0o640)
	st, _ := store.Open(filepath.Join(dir, "rt.db"), filepath.Join(dir, "key"))
	defer st.Close()
	sv := chat.New(st)
	randy, key, _, _ := sv.NewPerson("randy", "owner", 0)
	me := chat.Caller{Member: randy, Scope: "rw", Via: "cli", Key: key}
	long := strings.Repeat("a long line of chat text, ", 200)
	for i := 1; i <= 100; i++ {
		st.InsertMessage(1, randy.ID, "", long, nil, key)
	}
	s := tcell.NewSimulationScreen("UTF-8")
	s.Init()
	defer s.Fini()
	s.SetSize(120, 40)
	v := newTUI(sv, me, s)
	v.open("#general")
	v.render()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.handle(tcell.NewEventKey(tcell.KeyRune, 'x', tcell.ModNone))
		v.render()
	}
}
