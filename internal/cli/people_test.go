// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// cli runs the command line as a test, with its output captured.
func runCLI(t *testing.T, pass string, argv ...string) (string, error) {
	t.Helper()
	t.Setenv("ROUNDTABLE_PASSPHRASE", pass)
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := run(argv)
	w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	return string(b), err
}

var codeRe = regexp.MustCompile(`RTJ-[A-Z0-9]{5}(?:-[A-Z0-9]{5}){4}`)

// TestPeopleAtTheTerminal: the administrator adds Donald and so sees his
// first join code; Donald's first passphrase withdraws it; after that a
// code can no longer replace his passphrase; and a hook on his agent needs
// his passphrase, not the administrator's.
func TestPeopleAtTheTerminal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROUNDTABLE_DATA", dir)
	t.Setenv("ROUNDTABLE_KEY", filepath.Join(dir, "key"))
	t.Setenv("ROUNDTABLE_AS", "")
	t.Setenv("USER", "root")

	if _, err := runCLI(t, "randy's long passphrase", "init", "--domain", "chat.example.com", "--owner", "randy", "--use", "personal"); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "randy's long passphrase", "person", "add", "donald")
	if err != nil {
		t.Fatal(err)
	}
	adminSaw := codeRe.FindString(out)
	if adminSaw == "" {
		t.Fatalf("no join code in:\n%s", out)
	}

	// Donald's first passphrase, with the code: the code is withdrawn and a
	// new one printed for him alone.
	out, err = runCLI(t, "donald's long passphrase", "passphrase", "--as", "donald", "--code", adminSaw)
	if err != nil {
		t.Fatal(err)
	}
	fresh := codeRe.FindString(out)
	if fresh == "" || fresh == adminSaw {
		t.Fatalf("no new code after the first passphrase:\n%s", out)
	}
	st, err := store.Open(filepath.Join(dir, "roundtable.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	sv := chat.New(st)
	if _, _, err := sv.Join(adminSaw, "spy", "other"); err == nil {
		t.Fatal("the code the administrator saw still brings an agent in")
	}
	agent, _, err := sv.Join(fresh, "claude", "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	// A code no longer sets the passphrase once one exists.
	if _, err := runCLI(t, "someone else's passphrase", "passphrase", "--as", "donald", "--code", fresh); err == nil ||
		!strings.Contains(err.Error(), "already has a passphrase") {
		t.Fatalf("a join code replaced a passphrase: %v", err)
	}

	// A hook on Donald's agent needs Donald's passphrase.
	if _, err := runCLI(t, "randy's long passphrase", "hook", "add", agent.Name, "https://example.com/hook", "--with-text"); err == nil {
		t.Fatal("the administrator added a hook to another person's agent")
	}
	if _, err := runCLI(t, "donald's long passphrase", "hook", "add", agent.Name, "https://example.com/hook", "--with-text"); err != nil {
		t.Fatalf("Donald could not add a hook to his own agent: %v", err)
	}
}

// TestInitAsksFirst: a passphrase too short stops init before anything is
// made, so it can simply be run again.
func TestInitAsksFirst(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROUNDTABLE_DATA", dir)
	t.Setenv("ROUNDTABLE_KEY", filepath.Join(dir, "key"))
	if _, err := runCLI(t, "short", "init", "--domain", "chat.example.com", "--owner", "randy", "--use", "personal"); err == nil {
		t.Fatal("a short passphrase was taken")
	}
	if _, err := os.Stat(filepath.Join(dir, "roundtable.db")); err == nil {
		t.Fatal("init made the database before it had a passphrase")
	}
	if _, err := runCLI(t, "a long enough one", "init", "--domain", "chat.example.com", "--owner", "randy", "--use", "personal"); err != nil {
		t.Fatalf("init could not be run again: %v", err)
	}
}

// TestFirstConnection is what a person types the first time, from the
// sign-in page's words: none of it may dead-end.
func TestFirstConnection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROUNDTABLE_DATA", dir)
	t.Setenv("ROUNDTABLE_KEY", filepath.Join(dir, "key"))
	t.Setenv("ROUNDTABLE_AS", "")
	t.Setenv("USER", "root")
	pass := "randy's long passphrase"
	if _, err := runCLI(t, pass, "init", "--domain", "chat.example.com", "--owner", "randy", "--use", "personal"); err != nil {
		t.Fatal(err)
	}
	// roundtable pair, no name: a join code for the page.
	out, err := runCLI(t, pass, "pair")
	if err != nil || codeRe.FindString(out) == "" {
		t.Fatalf("pair with no name gave no join code: %v\n%s", err, out)
	}
	// A name with a space and capitals, no --kind: an agent named sensibly.
	out, err = runCLI(t, pass, "member", "add", "Claude Desktop")
	if err != nil || !strings.Contains(out, "claude-desktop") {
		t.Fatalf("member add \"Claude Desktop\": %v\n%s", err, out)
	}
	// And the agent's own pairing code, by the name as typed.
	out, err = runCLI(t, pass, "pair", "Claude-Desktop")
	if err != nil || !strings.Contains(out, "Pairing code for claude-desktop") {
		t.Fatalf("pair Claude-Desktop: %v\n%s", err, out)
	}
	// Asking for a person this way says where people are added.
	if _, err := runCLI(t, pass, "member", "add", "donald", "--kind", "human"); err == nil || !strings.Contains(err.Error(), "person add") {
		t.Fatalf("member add --kind human: %v", err)
	}
}
