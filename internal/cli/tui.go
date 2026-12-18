// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import (
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// The full-screen chat, laid out like mIRC (Randy, 12 December 2026,
// 19:16): the channel bar at the top, the topic, the messages as
// "[19:16] <claude> text" with each nick in its own colour, the nick list
// on the right (@ an admin, + an agent), a status line, and the input at
// the bottom. /join #channel and /quit, Tab between channels, PgUp and
// PgDn to scroll. It reads and posts through the same rules as everything
// else (internal/chat), as the person whose passphrase opened the space.

type tui struct {
	sv     *chat.Service
	c      chat.Caller
	s      tcell.Screen
	chans  []chat.ChannelInfo
	cur    string
	msgs   map[string][]store.Message
	last   map[string]string
	nicks  []chat.MemberInfo
	input  []rune
	pos    int
	hist   []string
	histAt int
	scroll int // rows scrolled up from the newest
	// top is the most the open channel can scroll before its oldest loaded
	// message, worked out each draw; begun marks a channel whose very first
	// message is loaded, so PgUp past the top asks for nothing more (0.8.3)
	top   int
	begun map[string]bool
	// loc is the time zone times are shown in: the timezone setting, else
	// the server\'s own (0.8.4: a server kept on UTC showed UTC times)
	loc    *time.Location
	colour map[string]tcell.Color
	status string
	tick   int
	// The open channel's messages laid out as rows, kept between draws
	// (0.8.8, Randy, 18 December 2026: "laggy to type ... scroll is slow
	// too"): every key and every second's poll drew again, and each draw
	// wrapped up to 1,000 messages from scratch, measuring every
	// character. Now they are laid out again only when what they show
	// changes: the channel, the width, the messages or a nick's colour.
	rows    []row
	rowsKey string
	// colourGen counts colours given out, so a new one lays the rows out again
	colourGen int
}

const nickListWidth = 18

// nickColours are the colours nicks are drawn in, picked by the name, so a
// member keeps one colour everywhere, as in mIRC.
var nickColours = []tcell.Color{
	tcell.ColorDodgerBlue, tcell.ColorLime, tcell.ColorOrange, tcell.ColorFuchsia, tcell.ColorAqua,
	tcell.ColorYellow, tcell.ColorTomato, tcell.ColorViolet, tcell.ColorSpringGreen, tcell.ColorHotPink,
}

// colourOf is a member's colour in this view: each member of the open
// channel its own, in nick-list order, so up to len(nickColours) never
// share one; anyone else (a member who has left) by their name.
func (t *tui) colourOf(name string) tcell.Color {
	if c, ok := t.colour[name]; ok {
		return c
	}
	return nickColour(name)
}

// setNicks takes a channel's members and gives each a colour.
func (t *tui) setNicks(ns []chat.MemberInfo) {
	t.nicks = sortedNicks(ns)
	if t.colour == nil {
		t.colour = map[string]tcell.Color{}
	}
	used := map[tcell.Color]bool{}
	for _, n := range t.nicks {
		if c, ok := t.colour[n.Name]; ok {
			used[c] = true
		}
	}
	for _, n := range t.nicks {
		if _, ok := t.colour[n.Name]; ok {
			continue
		}
		// The next colour not in use, in the palette's order, which puts
		// the most different colours first.
		c := nickColour(n.Name)
		for _, x := range nickColours {
			if !used[x] {
				c = x
				break
			}
		}
		t.colour[n.Name] = c
		used[c] = true
		t.colourGen++
	}
}

func nickColour(name string) tcell.Color {
	h := fnv.New32a()
	h.Write([]byte(name))
	return nickColours[h.Sum32()%uint32(len(nickColours))]
}

// runTUI opens the full-screen chat on channel (or the first channel) until
// /quit or Ctrl+C.
func runTUI(sv *chat.Service, c chat.Caller, channel string) error {
	s, err := tcell.NewScreen()
	if err != nil {
		return err
	}
	if err := s.Init(); err != nil {
		return err
	}
	defer s.Fini()
	t := newTUI(sv, c, s)
	if err := t.open(channel); err != nil {
		return err
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(time.Second)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				s.PostEvent(tcell.NewEventInterrupt(nil))
			}
		}
	}()
	t.render()
	for {
		ev := s.PollEvent()
		if ev == nil {
			return nil
		}
		if t.handle(ev) {
			return nil
		}
		t.render()
	}
}

func newTUI(sv *chat.Service, c chat.Caller, s tcell.Screen) *tui {
	loc := time.Local
	if tz := sv.S.Setting("timezone", ""); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	return &tui{sv: sv, c: c, s: s, msgs: map[string][]store.Message{}, last: map[string]string{}, begun: map[string]bool{}, loc: loc}
}

// open loads the channel list and switches to channel ("" for the first).
func (t *tui) open(channel string) error {
	if err := t.refreshChannels(); err != nil {
		return err
	}
	if len(t.chans) == 0 {
		return errorf("you are in no channel yet; make one with roundtable channel add #name")
	}
	if channel == "" {
		channel = t.chans[0].Name
	}
	return t.switchTo(chat.NormChannel(channel))
}

func errorf(msg string) error { return &chat.Refusal{Msg: msg} }

func (t *tui) refreshChannels() error {
	cs, err := t.sv.Channels(t.c)
	if err != nil {
		return err
	}
	t.chans = cs
	return nil
}

// switchTo shows a channel, loading its newest messages the first time.
func (t *tui) switchTo(name string) error {
	if _, ok := t.msgs[name]; !ok {
		ms, err := t.sv.Read(t.c, name, "", "", 100)
		if err != nil {
			return err
		}
		t.msgs[name] = ms
		if len(ms) < 100 {
			t.begun[name] = true
		}
		if len(ms) > 0 {
			t.last[name] = ms[len(ms)-1].ID
		}
	}
	t.cur = name
	t.scroll = 0
	t.markRead()
	ns, _ := t.sv.Members(t.c, name)
	t.setNicks(ns)
	return nil
}

// older loads the hundred messages before the oldest one loaded in the open
// channel, unless its first message is already here. The view stays where it
// was: scroll counts rows from the newest, so rows added above move nothing.
func (t *tui) older() {
	ms := t.msgs[t.cur]
	if t.begun[t.cur] || len(ms) == 0 {
		return
	}
	prev, err := t.sv.Read(t.c, t.cur, "", ms[0].ID, 100)
	if err != nil {
		t.status = err.Error()
		return
	}
	if len(prev) < 100 {
		t.begun[t.cur] = true
	}
	t.msgs[t.cur] = append(prev, ms...)
}

func (t *tui) markRead() {
	if id := t.last[t.cur]; id != "" {
		t.sv.MarkRead(t.c, t.cur, id)
	}
	for i := range t.chans {
		if t.chans[i].Name == t.cur {
			t.chans[i].Unread = 0
		}
	}
}

// poll fetches what is new in the open channel, and every few seconds the
// unread counts of the others and the nick list.
func (t *tui) poll() {
	after := t.last[t.cur]
	if after == "" {
		after = "0"
	}
	ms, err := t.sv.Poll(t.c, t.cur, after)
	if err != nil {
		t.status = err.Error()
		return
	}
	if len(ms) > 0 {
		t.msgs[t.cur] = append(t.msgs[t.cur], ms...)
		if n := len(t.msgs[t.cur]); n > 1000 {
			t.msgs[t.cur] = t.msgs[t.cur][n-1000:]
		}
		t.last[t.cur] = ms[len(ms)-1].ID
		if t.scroll == 0 {
			t.markRead()
		}
	}
	t.tick++
	if t.tick%5 == 0 {
		cur := t.cur
		if t.refreshChannels() == nil {
			for i := range t.chans {
				if t.chans[i].Name == cur && t.scroll == 0 {
					t.chans[i].Unread = 0
				}
			}
		}
		if ns, err := t.sv.Members(t.c, t.cur); err == nil {
			t.setNicks(ns)
		}
	}
}

// handle reacts to one event; it returns true to quit.
func (t *tui) handle(ev tcell.Event) bool {
	switch e := ev.(type) {
	case *tcell.EventInterrupt:
		t.poll()
	case *tcell.EventResize:
		t.s.Sync()
	case *tcell.EventKey:
		return t.key(e)
	}
	return false
}

func (t *tui) key(e *tcell.EventKey) bool {
	switch e.Key() {
	case tcell.KeyCtrlC, tcell.KeyCtrlD:
		return true
	case tcell.KeyEnter:
		line := strings.TrimSpace(string(t.input))
		t.input, t.pos = nil, 0
		if line != "" {
			t.hist = append(t.hist, line)
		}
		t.histAt = len(t.hist)
		return t.submit(line)
	case tcell.KeyBackspace, tcell.KeyBackspace2:
		if t.pos > 0 {
			t.input = append(t.input[:t.pos-1], t.input[t.pos:]...)
			t.pos--
		}
	case tcell.KeyDelete:
		if t.pos < len(t.input) {
			t.input = append(t.input[:t.pos], t.input[t.pos+1:]...)
		}
	case tcell.KeyLeft:
		if t.pos > 0 {
			t.pos--
		}
	case tcell.KeyRight:
		if t.pos < len(t.input) {
			t.pos++
		}
	case tcell.KeyHome, tcell.KeyCtrlA:
		t.pos = 0
	case tcell.KeyEnd, tcell.KeyCtrlE:
		t.pos = len(t.input)
	case tcell.KeyCtrlU:
		t.input, t.pos = nil, 0
	case tcell.KeyUp:
		if t.histAt > 0 {
			t.histAt--
			t.input = []rune(t.hist[t.histAt])
			t.pos = len(t.input)
		}
	case tcell.KeyDown:
		if t.histAt < len(t.hist)-1 {
			t.histAt++
			t.input = []rune(t.hist[t.histAt])
		} else {
			t.histAt, t.input = len(t.hist), nil
		}
		t.pos = len(t.input)
	case tcell.KeyPgUp:
		_, h := t.s.Size()
		// At the oldest message loaded, the hundred before it come in
		// first, so scrolling goes back through the whole history (0.8.3:
		// only the newest hundred could be read)
		if t.scroll >= t.top {
			t.older()
		}
		t.scroll += max(1, h-6)
	case tcell.KeyPgDn:
		_, h := t.s.Size()
		t.scroll = max(0, t.scroll-max(1, h-6))
		if t.scroll == 0 {
			t.markRead()
		}
	case tcell.KeyTab, tcell.KeyBacktab:
		t.cycle(e.Key() == tcell.KeyTab)
	case tcell.KeyRune:
		r := e.Rune()
		t.input = append(t.input[:t.pos], append([]rune{r}, t.input[t.pos:]...)...)
		t.pos++
	}
	return false
}

func (t *tui) cycle(forward bool) {
	if len(t.chans) < 2 {
		return
	}
	i := 0
	for j, ch := range t.chans {
		if ch.Name == t.cur {
			i = j
		}
	}
	if forward {
		i = (i + 1) % len(t.chans)
	} else {
		i = (i - 1 + len(t.chans)) % len(t.chans)
	}
	if err := t.switchTo(t.chans[i].Name); err != nil {
		t.status = err.Error()
	}
}

// submit posts a line, or runs it as a command; it returns true to quit.
func (t *tui) submit(line string) bool {
	if line == "" {
		return false
	}
	t.status = ""
	if strings.HasPrefix(line, "/") && !strings.HasPrefix(line, "//") {
		cmd, arg, _ := strings.Cut(line[1:], " ")
		arg = strings.TrimSpace(arg)
		switch strings.ToLower(cmd) {
		case "quit", "exit", "q":
			return true
		case "join", "j":
			if arg == "" {
				t.status = "/join #channel"
				return false
			}
			t.refreshChannels()
			if err := t.switchTo(chat.NormChannel(arg)); err != nil {
				t.status = err.Error()
			}
		case "help":
			t.status = "/join #channel  /quit  Tab: next channel  PgUp/PgDn: scroll  Up/Down: earlier lines"
		default:
			t.status = "no command /" + cmd + "; there are /join #channel, /quit and /help"
		}
		return false
	}
	if strings.HasPrefix(line, "//") {
		line = line[1:]
	}
	if _, err := t.sv.Post(t.c, t.cur, line, ""); err != nil {
		t.status = err.Error()
		return false
	}
	t.scroll = 0
	t.poll()
	return false
}

// ---------- drawing ----------

func width(s string) int { return uniseg.StringWidth(s) }

// put draws s from x on row y, at most w cells wide, and returns the next x.
func (t *tui) put(x, y int, s string, st tcell.Style, w int) int {
	end := x + w
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		rs := g.Runes()
		cw := g.Width()
		if cw == 0 {
			continue
		}
		if x+cw > end {
			break
		}
		t.s.SetContent(x, y, rs[0], rs[1:], st)
		x += cw
	}
	return x
}

func (t *tui) fill(y int, st tcell.Style) {
	w, _ := t.s.Size()
	for x := 0; x < w; x++ {
		t.s.SetContent(x, y, ' ', nil, st)
	}
}

// row is one screen line of the message pane: pieces drawn side by side.
type row []piece

type piece struct {
	text string
	st   tcell.Style
}

// lines turns the open channel's messages into rows w cells wide.
func (t *tui) lines(w int) []row {
	base := tcell.StyleDefault
	dim := base.Foreground(tcell.ColorGray)
	var out []row
	byID := map[string]string{}
	for _, m := range t.msgs[t.cur] {
		byID[m.ID] = m.Author
	}
	day := ""
	for _, m := range t.msgs[t.cur] {
		tm := m.Time().In(t.loc)
		if d := tm.Format("Monday 2 January 2006"); d != day {
			day = d
			out = append(out, row{{"-- " + d + " --", dim}})
		}
		stamp := "[" + tm.Format("15:04") + "] "
		nick := "<" + m.Author + "> "
		nickSt := base.Foreground(t.colourOf(m.Author))
		if m.AuthorID == t.c.Member.ID {
			nickSt = nickSt.Bold(true)
		}
		// Each message's text in its author's colour, as the nick, so who
		// said what shows down the whole conversation (0.8.2, Randy: "Still
		// no colours in messages"); set explicitly, never the terminal's own
		// default, which is green in some themes (0.8.1)
		textSt := base.Foreground(t.colourOf(m.Author))
		if m.AuthorID != t.c.Member.ID && mentions(m.Body, t.c.Member.Name) {
			// A line that names you stands out on a background no nick
			// colour uses.
			textSt = base.Background(tcell.NewRGBColor(0x5a, 0x3c, 0x00)).Foreground(tcell.ColorWhite).Bold(true)
		}
		body := m.Body
		if m.ReplyTo != "" {
			if who, ok := byID[m.ReplyTo]; ok {
				body = "» " + who + ": " + body
			} else {
				body = "» " + body
			}
		}
		indent := width(stamp)
		first := true
		for _, para := range strings.Split(body, "\n") {
			lead := []piece{{strings.Repeat(" ", indent), base}}
			avail := w - indent
			if first {
				lead = []piece{{stamp, dim}, {nick, nickSt}}
				avail = w - width(stamp) - width(nick)
			}
			for i, part := range wrap(para, avail, w-indent) {
				r := row{}
				if i == 0 {
					r = append(r, lead...)
				} else {
					r = append(r, piece{strings.Repeat(" ", indent), base})
				}
				r = append(r, piece{part, textSt})
				out = append(out, r)
			}
			first = false
		}
	}
	return out
}

// laidOut is lines(w), kept until the channel, the width, its messages or
// the nick colours change (0.8.8).
func (t *tui) laidOut(w int) []row {
	ms := t.msgs[t.cur]
	first, last := "", ""
	if len(ms) > 0 {
		first, last = ms[0].ID, ms[len(ms)-1].ID
	}
	key := t.cur + "|" + strconv.Itoa(w) + "|" + strconv.Itoa(len(ms)) + "|" + first + "|" + last + "|" + strconv.Itoa(t.colourGen)
	if key != t.rowsKey || t.rows == nil {
		t.rows, t.rowsKey = t.lines(w), key
	}
	return t.rows
}

func mentions(body, name string) bool {
	i := strings.Index(strings.ToLower(body), "@"+name)
	if i < 0 {
		return false
	}
	after := body[i+1+len(name):]
	return after == "" || !(unicode.IsLetter(rune(after[0])) || unicode.IsDigit(rune(after[0])) || after[0] == '-' || after[0] == '_')
}

// wrap breaks text into pieces: the first at most first cells wide, the
// rest at most rest, at spaces where it can.
func wrap(text string, first, rest int) []string {
	if first < 1 {
		first = 1
	}
	if rest < 1 {
		rest = 1
	}
	var out []string
	limit := first
	for {
		if width(text) <= limit {
			return append(out, text)
		}
		cut, w, lastSpace := 0, 0, -1
		g := uniseg.NewGraphemes(text)
		for g.Next() {
			cw := g.Width()
			if w+cw > limit {
				break
			}
			w += cw
			from, to := g.Positions()
			if g.Str() == " " {
				lastSpace = from
			}
			cut = to
		}
		if lastSpace > 0 {
			cut = lastSpace
		}
		if cut == 0 {
			cut = len(string([]rune(text)[0]))
		}
		out = append(out, text[:cut])
		text = strings.TrimLeft(text[cut:], " ")
		limit = rest
	}
}

func (t *tui) render() {
	s := t.s
	s.Clear()
	w, h := s.Size()
	if w < 20 || h < 6 {
		t.put(0, 0, "Make the window larger.", tcell.StyleDefault, w)
		s.Show()
		return
	}
	bar := tcell.StyleDefault.Background(tcell.ColorNavy).Foreground(tcell.ColorWhite)
	active := tcell.StyleDefault.Background(tcell.ColorWhite).Foreground(tcell.ColorNavy).Bold(true)
	unreadSt := bar.Foreground(tcell.ColorYellow).Bold(true)
	dim := tcell.StyleDefault.Foreground(tcell.ColorGray)

	// The channel bar.
	t.fill(0, bar)
	x := 0
	for _, ch := range t.chans {
		label := " " + ch.Name + " "
		st := bar
		if ch.Name == t.cur {
			st = active
		} else if ch.Unread > 0 {
			label = " " + ch.Name + "(" + itoa(ch.Unread) + ") "
			st = unreadSt
		}
		x = t.put(x, 0, label, st, w-x) + 1
	}

	// The topic.
	topic := t.cur
	for _, ch := range t.chans {
		if ch.Name == t.cur && ch.Topic != "" {
			topic += ": " + ch.Topic
		}
	}
	t.put(0, 1, topic, tcell.StyleDefault.Bold(true), w)

	// Messages and nick list.
	nw := 0
	if w >= 60 {
		nw = nickListWidth
	}
	mw := w - nw
	if nw > 0 {
		mw--
	}
	top, bottom := 2, h-3
	paneH := bottom - top + 1
	rows := t.laidOut(mw - 1) // a space before the nick list
	maxScroll := max(0, len(rows)-paneH)
	t.top = maxScroll
	if t.scroll > maxScroll {
		t.scroll = maxScroll
	}
	end := len(rows) - t.scroll
	start := max(0, end-paneH)
	y := bottom - (end - start) + 1
	for _, r := range rows[start:end] {
		x := 0
		for _, p := range r {
			x = t.put(x, y, p.text, p.st, mw-x)
		}
		y++
	}
	if nw > 0 {
		for yy := top; yy <= bottom; yy++ {
			s.SetContent(mw, yy, '│', nil, dim)
		}
		t.put(mw+2, top, itoa(len(t.nicks))+" here", dim, nw-2)
		for i, n := range t.nicks {
			if top+1+i > bottom {
				break
			}
			mark := " "
			if n.Role == "admin" {
				mark = "@"
			} else if n.Kind == "agent" {
				mark = "+"
			}
			xx := t.put(mw+1, top+1+i, mark, dim, 1)
			t.put(xx, top+1+i, n.Name, tcell.StyleDefault.Foreground(t.colourOf(n.Name)), nw-2)
		}
	}

	// The status line.
	t.fill(h-2, bar)
	status := "[" + time.Now().In(t.loc).Format("15:04") + "] [" + t.c.Member.Name + "] [" + t.cur + "]"
	if t.scroll > 0 {
		status += " [scrolled: PgDn for newer]"
	}
	if t.status != "" {
		status += " " + t.status
	} else {
		status += " Tab: next channel  PgUp/PgDn: scroll  /join #channel  /quit"
	}
	t.put(0, h-2, status, bar, w)

	// The input.
	prompt := "[" + t.cur + "] "
	pw := width(prompt)
	t.put(0, h-1, prompt, tcell.StyleDefault.Foreground(tcell.ColorGray), w)
	avail := w - pw - 1
	from := 0
	if t.pos > avail {
		from = t.pos - avail
	}
	vis := string(t.input[from:])
	t.put(pw, h-1, vis, tcell.StyleDefault, w-pw)
	s.ShowCursor(pw+width(string(t.input[from:t.pos])), h-1)
	s.Show()
}

func sortedNicks(ns []chat.MemberInfo) []chat.MemberInfo {
	out := append([]chat.MemberInfo(nil), ns...)
	rank := func(n chat.MemberInfo) int {
		switch {
		case n.Role == "admin":
			return 0
		case n.Kind != "agent":
			return 1
		}
		return 2
	}
	sort.SliceStable(out, func(i, j int) bool {
		if rank(out[i]) != rank(out[j]) {
			return rank(out[i]) < rank(out[j])
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func itoa(n int) string {
	if n > 999 {
		return "999+"
	}
	return strconv.Itoa(n)
}
