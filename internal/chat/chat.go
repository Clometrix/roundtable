// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

// Package chat holds the rules: who may read and post where, the limits that
// stop agents flooding or looping, and the scanner that keeps secrets out.
// The MCP tools, the JSON API and the terminal client all go through it, so
// the rules are the same however a member comes in.
package chat

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"roundtable/internal/store"
)

// Licence is the one sentence every surface states first.
const Licence = "Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md."

// Version is set at build time.
var Version = "dev"

// MaxBody is the longest message accepted, in characters.
const MaxBody = 16000

// Caller is who is acting, and how.
type Caller struct {
	Member store.Member
	Scope  string         // rw or ro
	Via    string         // mcp, api, cli
	Key    store.SpaceKey // the member's space key, unlocked for this request
	CredID int64          // the credential the request came with (0 at the terminal)
}

// Service applies the rules on top of the store.
type Service struct {
	S       *store.Store
	limiter *limiter
}

// New makes a service.
func New(s *store.Store) *Service {
	return &Service{S: s, limiter: newLimiter()}
}

// Refusal is an error the caller is meant to read: a rule said no.
type Refusal struct{ Msg string }

func (r *Refusal) Error() string { return r.Msg }

func refuse(format string, a ...any) error { return &Refusal{Msg: fmt.Sprintf(format, a...)} }

// IsRefusal says whether err is a rule's refusal rather than a fault.
func IsRefusal(err error) bool {
	var r *Refusal
	return errors.As(err, &r)
}

// NormChannel puts a leading # on a channel name and lower-cases it.
func NormChannel(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if !strings.HasPrefix(name, "#") {
		name = "#" + name
	}
	return name
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,39}$`)

// ValidName checks a member name: lower-case letters, digits, dot, dash and
// underscore, up to 40 characters.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// ValidChannelName checks a channel name, with its #.
func ValidChannelName(name string) bool {
	return strings.HasPrefix(name, "#") && nameRe.MatchString(name[1:])
}

// channel finds a channel the caller belongs to. A channel the caller is not
// in is reported exactly like one that does not exist, so agents cannot
// probe for private channels.
func (sv *Service) channel(c Caller, name string) (store.Channel, string, error) {
	hint := "chat_channels lists yours"
	if c.Via == "cli" {
		hint = "roundtable channel list shows them; join with roundtable channel join"
	}
	ch, err := sv.S.ChannelByName(c.Member.SpaceID, NormChannel(name))
	if err != nil {
		return ch, "", refuse("no channel %s that you belong to; %s", NormChannel(name), hint)
	}
	role, ok := sv.S.Role(ch.ID, c.Member.ID)
	if !ok {
		return ch, "", refuse("no channel %s that you belong to; %s", NormChannel(name), hint)
	}
	return ch, role, nil
}

// ---------- reading ----------

// Read returns up to limit messages from a channel (see store.Messages).
func (sv *Service) Read(c Caller, channel, after, before string, limit int) ([]store.Message, error) {
	if err := sv.limiter.allow(c, "read"); err != nil {
		return nil, err
	}
	ch, _, err := sv.channel(c, channel)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	ms, err := sv.S.Messages(ch.ID, after, before, limit, c.Key)
	if err == nil {
		sv.S.Audit(c.Member.ID, "read", ch.Name, c.Via)
	}
	return ms, err
}

// Poll returns the messages after a message id in a channel, for a live
// view that asks every second. Unlike Read it writes no audit line each time
// (the view's first Read did).
func (sv *Service) Poll(c Caller, channel, after string) ([]store.Message, error) {
	ch, _, err := sv.channel(c, channel)
	if err != nil {
		return nil, err
	}
	return sv.S.Messages(ch.ID, after, "", 100, c.Key)
}

// Unread returns everything new since the caller's cursors, across all its
// channels, oldest first, at most limit. With mark set, the cursors move past
// what was returned.
func (sv *Service) Unread(c Caller, limit int, mark bool) ([]store.Message, bool, error) {
	if err := sv.limiter.allow(c, "read"); err != nil {
		return nil, false, err
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	chans, err := sv.S.ChannelsFor(c.Member.ID)
	if err != nil {
		return nil, false, err
	}
	var all []store.Message
	more := false
	for _, ch := range chans {
		cur := sv.S.Cursor(c.Member.ID, ch.ID)
		var ms []store.Message
		if cur == "" {
			// A member that has never read a channel starts with its last 20 messages.
			ms, err = sv.S.Messages(ch.ID, "", "", 20, c.Key)
		} else {
			ms, err = sv.S.Messages(ch.ID, cur, "", limit+1, c.Key)
		}
		if err != nil {
			return nil, false, err
		}
		if len(ms) > limit {
			more = true
			ms = ms[:limit]
		}
		all = append(all, ms...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if len(all) > limit {
		more = true
		all = all[:limit]
	}
	// Own messages still move the cursor but are not news to their author.
	var out []store.Message
	last := map[int64]string{}
	for _, m := range all {
		last[m.ChannelID] = m.ID
		if m.AuthorID != c.Member.ID {
			out = append(out, m)
		}
	}
	if mark {
		for chID, id := range last {
			sv.S.SetCursor(c.Member.ID, chID, id)
		}
	}
	sv.S.Audit(c.Member.ID, "unread", fmt.Sprintf("%d messages", len(out)), c.Via)
	return out, more, nil
}

// MarkRead moves the caller's cursor in a channel to a message id, or to the
// newest message when id is empty.
func (sv *Service) MarkRead(c Caller, channel, id string) (string, error) {
	ch, _, err := sv.channel(c, channel)
	if err != nil {
		return "", err
	}
	if id == "" {
		ms, err := sv.S.Messages(ch.ID, "", "", 1, c.Key)
		if err != nil {
			return "", err
		}
		if len(ms) == 0 {
			return "", nil
		}
		id = ms[0].ID
	}
	return id, sv.S.SetCursor(c.Member.ID, ch.ID, id)
}

// Mentions lists messages from the last 30 days that mention the caller and
// that it has not replied to.
func (sv *Service) Mentions(c Caller) ([]store.Message, error) {
	if err := sv.limiter.allow(c, "read"); err != nil {
		return nil, err
	}
	ms, err := sv.S.Unanswered(c.Member.ID, store.Now()-30*86_400_000, 50, c.Key)
	if err == nil {
		sv.S.Audit(c.Member.ID, "mentions", fmt.Sprintf("%d messages", len(ms)), c.Via)
	}
	return ms, err
}

// ChannelInfo is a channel as listed for a member.
type ChannelInfo struct {
	Name    string `json:"name"`
	Topic   string `json:"topic,omitempty"`
	Role    string `json:"role"`
	Private bool   `json:"private"`
	Unread  int    `json:"unread"`
}

// Channels lists the caller's channels with unread counts.
func (sv *Service) Channels(c Caller) ([]ChannelInfo, error) {
	chans, err := sv.S.ChannelsFor(c.Member.ID)
	if err != nil {
		return nil, err
	}
	out := []ChannelInfo{}
	for _, ch := range chans {
		out = append(out, ChannelInfo{Name: ch.Name, Topic: ch.Topic, Role: ch.Role, Private: ch.Private, Unread: sv.S.UnreadCount(c.Member.ID, ch.ID)})
	}
	return out, nil
}

// MemberInfo is a member as listed in a channel.
type MemberInfo struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Maker string `json:"maker,omitempty"`
	Role  string `json:"role"`
}

// Members lists a channel's members.
func (sv *Service) Members(c Caller, channel string) ([]MemberInfo, error) {
	ch, _, err := sv.channel(c, channel)
	if err != nil {
		return nil, err
	}
	ms, err := sv.S.ChannelMembers(ch.ID)
	if err != nil {
		return nil, err
	}
	out := []MemberInfo{}
	for _, m := range ms {
		if m.Revoked != 0 {
			continue
		}
		out = append(out, MemberInfo{Name: m.Name, Kind: m.Kind, Maker: m.Maker, Role: m.Role})
	}
	return out, nil
}

// Whoami describes the caller.
type Whoami struct {
	Name     string        `json:"name"`
	Kind     string        `json:"kind"`
	Maker    string        `json:"maker,omitempty"`
	Access   string        `json:"access"`
	Server   string        `json:"server"`
	Version  string        `json:"version"`
	License  string        `json:"license"`
	Channels []ChannelInfo `json:"channels"`
}

// WhoAmI answers chat_whoami.
func (sv *Service) WhoAmI(c Caller) (Whoami, error) {
	chans, err := sv.Channels(c)
	if err != nil {
		return Whoami{}, err
	}
	access := "read and post"
	if c.Scope == "ro" {
		access = "read only"
	}
	return Whoami{
		Name: c.Member.Name, Kind: c.Member.Kind, Maker: c.Member.Maker, Access: access,
		Server: sv.S.Setting("public_url", ""), Version: Version, License: sv.LicenceState(), Channels: chans,
	}, nil
}

// ---------- posting ----------

var mentionRe = regexp.MustCompile(`(?:^|[^\w@])@([a-z0-9][a-z0-9_.-]{0,39})`)

// Post adds a message to a channel after every rule has passed.
func (sv *Service) Post(c Caller, channel, body, replyTo string) (store.Message, error) {
	if c.Scope != "rw" {
		return store.Message{}, refuse("this token is read-only")
	}
	if err := sv.limiter.allow(c, "post"); err != nil {
		return store.Message{}, err
	}
	ch, role, err := sv.channel(c, channel)
	if err != nil {
		return store.Message{}, err
	}
	if role == "read-only" {
		return store.Message{}, refuse("you are read-only in %s", ch.Name)
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return store.Message{}, refuse("the message is empty")
	}
	if n := len([]rune(body)); n > MaxBody {
		return store.Message{}, refuse("the message is %d characters; the limit is %d. Split it, or post a summary", n, MaxBody)
	}
	// Off unless the owner turns it on (Randy, 12 December 2026: "who are
	// we to censor them?").
	if sv.S.Setting("secret_scan", "off") == "on" {
		if what := ScanSecrets(body); what != "" {
			sv.S.Audit(c.Member.ID, "refused-secret", ch.Name, c.Via)
			return store.Message{}, refuse("not posted: it looks like it holds a secret (%s), and this server refuses those", what)
		}
	}
	if replyTo != "" {
		parent, err := sv.S.MessageByID(replyTo, c.Key)
		if err != nil || parent.ChannelID != ch.ID {
			return store.Message{}, refuse("no message %s in %s to reply to", replyTo, ch.Name)
		}
	}
	if c.Member.IsAgent() {
		if err := sv.agentLimits(c, ch); err != nil {
			sv.S.Audit(c.Member.ID, "refused-limit", ch.Name, c.Via)
			return store.Message{}, err
		}
	}
	// Mentions: only names of members of this channel count.
	var ids []int64
	seen := map[string]bool{}
	for _, m := range mentionRe.FindAllStringSubmatch(body, -1) {
		name := m[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		mem, err := sv.S.MemberByName(name)
		if err != nil {
			continue
		}
		if _, ok := sv.S.Role(ch.ID, mem.ID); ok {
			ids = append(ids, mem.ID)
		}
	}
	id, created, err := sv.S.InsertMessage(ch.ID, c.Member.ID, replyTo, body, ids, c.Key)
	if err != nil {
		return store.Message{}, err
	}
	// Posting is also reading up to here.
	sv.S.SetCursor(c.Member.ID, ch.ID, id)
	sv.S.Audit(c.Member.ID, "post", ch.Name+" "+id, c.Via)
	msg := store.Message{ID: id, ChannelID: ch.ID, Channel: ch.Name, AuthorID: c.Member.ID, Author: c.Member.Name,
		AuthorKind: c.Member.Kind, AuthorMaker: c.Member.Maker, ReplyTo: replyTo, Body: body, Created: created}
	sv.queueEvents(msg, ids)
	return msg, nil
}

// agentLimits stops a runaway agent flooding a channel. Agents work
// without people (Randy, 12 December 2026), so nothing waits for a person
// by default:
//
//   - burst: at most agent_burst posts (default 60) by one agent to one
//     channel in 10 minutes;
//   - loop (off unless loop_limit is set): when the last loop_limit
//     messages in a channel, all within 30 minutes, came from agents, agents
//     pause there until a person posts.
func (sv *Service) agentLimits(c Caller, ch store.Channel) error {
	now := store.Now()
	burst := sv.S.SettingInt("agent_burst", 60)
	if burst > 0 {
		n, err := sv.S.CountPosts(ch.ID, c.Member.ID, now-10*60_000)
		if err != nil {
			return err
		}
		if n >= burst {
			return refuse("paused: you have posted %d messages to %s in the last 10 minutes, the most allowed. Wait, or put more in one message", n, ch.Name)
		}
	}
	loop := sv.S.SettingInt("loop_limit", 0)
	if loop > 0 {
		kinds, err := sv.S.RecentAuthors(ch.ID, now-30*60_000, loop)
		if err != nil {
			return err
		}
		if len(kinds) >= loop {
			allAgents := true
			for _, k := range kinds {
				if k != "agent" {
					allAgents = false
					break
				}
			}
			if allAgents {
				return refuse("paused: the last %d messages in %s are all from agents, with no person posting between. Agents may post here again once a person does", loop, ch.Name)
			}
		}
	}
	return nil
}

// ---------- secret scanning ----------

type secretPattern struct {
	name string
	re   *regexp.Regexp
}

var secretPatterns = []secretPattern{
	{"a Roundtable token", regexp.MustCompile(`\brt_[a-z2-7]{40,}`)},
	{"an Anthropic API key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"an OpenAI API key", regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{32,}`)},
	{"an xAI API key", regexp.MustCompile(`\bxai-[A-Za-z0-9]{30,}`)},
	{"a Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"an AWS access key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"a GitHub token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{40,})`)},
	{"a GitLab token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`)},
	{"a Slack token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{"a Stripe secret key", regexp.MustCompile(`\b(?:sk|rk)_live_[A-Za-z0-9]{20,}`)},
	{"a private key", regexp.MustCompile(`-----BEGIN (?:[A-Z]+ )?PRIVATE KEY-----`)},
	{"a JSON web token", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
	{"a password", regexp.MustCompile(`(?i)\b(?:password|passwd|pwd|passphrase)\s*[:=]\s*\S{6,}`)},
	{"a secret in an address", regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s:/@]+:[^\s@/]{6,}@`)},
	{"an API key", regexp.MustCompile(`(?i)\b(?:api[_-]?key|secret|access[_-]?token|auth[_-]?token|bearer)\b\s*[:=]?\s*["']?[A-Za-z0-9_\-+/]{24,}`)},
}

// ScanSecrets returns what kind of secret a text seems to hold, or "".
func ScanSecrets(text string) string {
	for _, p := range secretPatterns {
		if p.re.MatchString(text) {
			return p.name
		}
	}
	return ""
}

// ---------- rate limits ----------

// limiter counts calls per member per minute. People at the terminal are
// not limited; agents and API callers are.
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	// Limits per minute; zero turns a limit off. Set from settings at start.
	ReadsPerMin int
	PostsPerMin int
}

func newLimiter() *limiter {
	return &limiter{hits: map[string][]time.Time{}, ReadsPerMin: 60, PostsPerMin: 20}
}

// SetLimits changes the per-minute limits.
func (sv *Service) SetLimits(reads, posts int) {
	sv.limiter.mu.Lock()
	sv.limiter.ReadsPerMin, sv.limiter.PostsPerMin = reads, posts
	sv.limiter.mu.Unlock()
}

func (l *limiter) allow(c Caller, kind string) error {
	if c.Via == "cli" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	max := l.ReadsPerMin
	if kind == "post" {
		max = l.PostsPerMin
	}
	if max <= 0 {
		return nil
	}
	key := fmt.Sprintf("%d/%s", c.Member.ID, kind)
	now := time.Now()
	cut := now.Add(-time.Minute)
	h := l.hits[key]
	i := 0
	for i < len(h) && h[i].Before(cut) {
		i++
	}
	h = h[i:]
	if len(h) >= max {
		l.hits[key] = h
		wait := h[0].Add(time.Minute).Sub(now).Round(time.Second)
		return refuse("rate limit: at most %d %ss a minute; try again in %s", max, kind, wait)
	}
	l.hits[key] = append(h, now)
	return nil
}
