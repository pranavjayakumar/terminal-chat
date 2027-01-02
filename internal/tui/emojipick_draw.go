package tui

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/skailama/tc/internal/sanitize"
)

// drawPicker draws the picker, or its fade-out after it closed.
func (m *Model) drawPicker(c *canvas, g geo) {
	if !m.pickShown() || m.overlayShown() {
		return
	}
	e := &m.emo
	b := m.pickSize(g)
	if b.cols < 1 || b.r.y1 <= 0 {
		return
	}
	m.pickLayout(b.cols)
	m.pickShow(b.grid)
	r := m.pickPlace(g, b)
	th := m.st.th
	k := ease(m.progress(e.at, dToast))
	live := e.open // a closing picker has no actions
	if !e.open {
		k = 1 - ease(m.progress(e.shutAt, dToast))
	}
	if k < 0.6 && b.framed && r.y1 < g.inY {
		r.y0++ // it rises into place
		r.y1++
	}
	m.floatGutter(c, g, r)
	if b.framed {
		m.shade(c, r)
	}
	old := c.setClip(r)
	defer c.setClip(old)
	act := func(a string) string {
		if !live {
			return ""
		}
		return a
	}
	w, h := r.x1-r.x0, r.y1-r.y0
	pbg := mix(th.bg, th.panel, k)
	line := mix(th.bg, th.line, k)
	ink := func(col rgb) cstyle { return fgc(mix(pbg, col, k)) }
	showEmoji := k >= 0.4 // emoji can't fade: they appear once the panel has

	// The frame's cells take the pane's own background, never a message's
	// tint, so the rounded corners stay clean.
	for x := r.x0; x < r.x1; x++ {
		base := th.bg
		if g.split && x >= g.RX {
			base = th.panel
		}
		c.fill(x, r.y0, 1, h, base, act("noop"))
	}
	lit := e.sel
	gx := r.x0 + 3 // grid's first column
	y := r.y0
	if !b.framed {
		gx = r.x0
		c.fill(r.x0, r.y0, w, h, pbg, act("noop"))
		m.pickSearch(c, r.x0, y, w, k, pbg, act("noop"))
		y++
	} else {
		m.box(c, r.x0, r.y0, w, h, line, pbg)
		c.fill(r.x0+1, r.y0+1, w-2, h-2, pbg, act("noop"))
		m.pickTitle(c, r, k, pbg, act)
		y++
		m.pickSearch(c, r.x0+2, y, w-4, k, pbg, act("noop"))
		y++
		if b.tabs {
			m.pickTabStrip(c, r, y, gx, b.cols, k, pbg, line, act)
			y += 2
		}
	}
	gridY := y
	for i := 0; i < b.grid; i++ {
		ri := e.top + i
		if ri >= len(e.rows) {
			break
		}
		row := e.rows[ri]
		yy := gridY + i
		if row.title {
			c.put(gx, yy, truncate(m.pickTitleText(row.sec), max(r.x1-gx-2, 1)), ink(th.faint), "")
			continue
		}
		for j := row.from; j < row.to; j++ {
			x := gx + (j-row.from)*4
			on := j == lit
			bg := pbg
			if on {
				bg = mix(pbg, th.accent, k)
			}
			a := act("emo:" + strconv.Itoa(j))
			st := cstyle{fg: th.fg, hasFg: true, bg: bg, hasBg: true}
			if on {
				st.attr |= aMonoRev
			}
			c.put(x, yy, "    ", st, a)
			if showEmoji {
				c.put(x+1, yy, e.items[j].e, st, a)
			}
		}
	}
	if b.framed {
		m.pickScrollbar(c, r, gridY, b.grid, k)
	}
	if b.preview {
		py := r.y1 - 3
		c.put(r.x0, py, "├"+strings.Repeat("─", w-2)+"┤", fgc(line), "")
		m.pickPreview(c, r, py+1, lit, k, showEmoji)
	}
	if b.framed {
		m.pickHints(c, r, k)
	}
}

func (m *Model) pickTitleText(sec int) string {
	e := &m.emo
	switch {
	case sec == pickSecFreq:
		return "Frequently used"
	case sec == pickSecHits && len(e.items) == 0:
		return "no emoji match “" + e.query + "”"
	case sec == pickSecHits:
		n := len(e.items)
		return strconv.Itoa(n) + " " + plural(n, "match", "matches")
	case sec >= 0 && sec < len(emojiCats):
		return emojiCats[sec].name
	}
	return ""
}

// pickTitle draws "React to bob" or "Insert emoji" and ✕ in the top edge.
func (m *Model) pickTitle(c *canvas, r rect, k float64, pbg rgb, act func(string) string) {
	th := m.st.th
	w := r.x1 - r.x0
	head, rest := "Insert emoji", ""
	if m.emo.react {
		head, rest = "React", "to "+strings.TrimPrefix(m.atName(m.target.Author), "@")
	}
	room := w - 9 // corners, the ✕ and a gap
	if room < 4 {
		return
	}
	x := c.put(r.x0+2, r.y0, " ", fgc(th.fg), "")
	if strWidth(head) > room {
		head, rest = truncate(head, room), ""
	}
	x = c.put(x, r.y0, head, fgb(mix(pbg, th.fg, k)), "")
	if rest != "" && room-strWidth(head) > 4 {
		x = c.put(x, r.y0, " "+truncate(rest, room-strWidth(head)-1), fgc(mix(pbg, th.faint, k)), "")
	}
	c.put(x, r.y0, " ", fgc(th.fg), "")
	cx := r.x1 - 5
	c.put(cx, r.y0, " ✕ ", fgc(mix(th.bg, th.dim, k)), act("emoclose"))
	c.tag(cx, r.y0, 3, 1, act("emoclose"), true, true)
}

// pickSearch draws the search box: ⌕, the query and a cursor, or the hint.
func (m *Model) pickSearch(c *canvas, x, y, w int, k float64, pbg rgb, act string) {
	th := m.st.th
	bg := mix(pbg, th.element, k)
	c.fill(x, y, w, 1, bg, act)
	if w < 4 {
		return
	}
	c.put(x+1, y, m.icon(icSearch), fgc(mix(bg, th.dim, k)).on(bg), "")
	tx, room := x+3, w-4
	q := m.emo.query
	if q == "" {
		c.put(tx, y, "▏", fgc(mix(bg, th.accent, k)).on(bg), "")
		tx++
		if m.emo.react && k >= 0.4 {
			// the recent reactions, one key each
			end := x + w - 1
			for i, e := range m.recentReacts() {
				if tx+4 > end {
					break
				}
				nx := c.put(tx, y, strconv.Itoa(i+1), fgb(mix(bg, th.accent, k)).on(bg), "")
				tx = c.put(nx+1, y, e, fgc(th.fg).on(bg), "") + 1
			}
			if left := end - tx; left >= 8 {
				c.put(tx, y, truncate("· search", left), fgc(mix(bg, th.faint, k)).on(bg), "")
			}
			return
		}
		c.put(tx, y, truncate("search · rocket, party, :+1:", room-1), fgc(mix(bg, th.faint, k)).on(bg), "")
		return
	}
	// The end of a long query stays in view.
	for strWidth(q) > room-1 && q != "" {
		_, n := utf8.DecodeRuneInString(q)
		q = q[n:]
	}
	tx = c.put(tx, y, q, fgc(mix(bg, th.fg, k)).on(bg), "")
	c.put(tx, y, "▏", fgc(mix(bg, th.accent, k)).on(bg), "")
}

// pickTabStrip draws the category tabs and the divider under them. When
// they don't all fit, the ones around the current section show.
func (m *Model) pickTabStrip(c *canvas, r rect, y, gx, cols int, k float64, pbg, line rgb, act func(string) string) {
	th := m.st.th
	tabs := pickTabs()
	cur := slices.Index(tabs, m.pickSection())
	start, end := window(len(tabs), max(cur, 0), min(cols, len(tabs)))
	c.put(r.x0, y+1, "├"+strings.Repeat("─", r.x1-r.x0-2)+"┤", fgc(line), "")
	for i := start; i < end; i++ {
		sec := tabs[i]
		x := gx + (i-start)*4
		a := act("emotab:" + strconv.Itoa(sec))
		icon := recentIcon
		if sec >= 0 {
			icon = emojiCats[sec].icon
		}
		bg := pbg
		if i == cur {
			bg = mix(pbg, th.element, k)
		}
		c.put(x, y, "    ", cstyle{fg: th.fg, hasFg: true, bg: bg, hasBg: true}, a)
		if k >= 0.4 {
			c.put(x+1, y, icon, cstyle{fg: th.fg, hasFg: true, bg: bg, hasBg: true}, a)
		}
		c.tag(x, y, 4, 1, a, true, true)
		if i == cur {
			c.put(x, y+1, "━━━━", fgc(mix(pbg, th.accent, k)), "")
		}
	}
}

// pickScrollbar marks the visible part of the grid on the right edge.
func (m *Model) pickScrollbar(c *canvas, r rect, y, grid int, k float64) {
	n := len(m.emo.rows)
	if n <= grid || grid <= 0 {
		return
	}
	th := m.st.th
	size := max(grid*grid/n, 1)
	pos := (grid - size) * m.emo.top / max(n-grid, 1)
	for i := range size {
		c.put(r.x1-1, y+pos+i, "┃", fgc(mix(th.bg, th.dim, k)), "")
	}
}

// pickPreview draws the lit emoji big enough to read: the emoji, its
// shortcode, its other names and keywords, and what Enter does.
func (m *Model) pickPreview(c *canvas, r rect, y, i int, k float64, showEmoji bool) {
	th := m.st.th
	e := &m.emo
	if i < 0 || i >= len(e.items) {
		return
	}
	it := e.items[i]
	verb := "⏎ insert"
	if e.react {
		verb = "⏎ react"
		if slices.Contains(m.currentTarget().Reactions[it.e], m.me.ID) {
			verb = "⏎ remove"
		}
	}
	verb = m.kn.of(verb)
	right := r.x1 - 3
	if r.x1-r.x0 >= 30 {
		right -= strWidth(verb)
		c.put(right, y, verb, fgc(mix(th.panel, th.accent, k)), "")
		right -= 2
	}
	x := r.x0 + 3
	if showEmoji {
		c.put(x, y, it.e, fgc(th.fg), "")
	}
	x += 4
	if it.def < 0 || x >= right {
		return
	}
	d := emojiTable[it.def]
	x = c.put(x, y, truncate(":"+d.name()+":", right-x), fgb(mix(th.panel, th.fg, k)), "")
	var more []string
	for n := range strings.FieldsSeq(d.names) {
		if n != d.name() {
			more = append(more, ":"+n+":")
		}
	}
	more = append(more, strings.Fields(d.keys)...)
	if room := right - x - 2; room >= 4 && len(more) > 0 {
		c.put(x+2, y, truncate(strings.Join(more, " "), room), fgc(mix(th.panel, th.faint, k)), "")
	}
}

// pickHints draws the keys in the bottom edge.
func (m *Model) pickHints(c *canvas, r rect, k float64) {
	th := m.st.th
	verb := "insert"
	if m.emo.react {
		verb = "react"
	}
	w := r.x1 - r.x0
	for _, h := range []string{" ←↑↓→ move · ⇥ category · ⏎ " + verb + " · esc ", " ←↑↓→ move · ⇥ category · esc ", " ←↑↓→ ⇥ ⏎ esc "} {
		h = m.kn.of(h)
		if w >= strWidth(h)+4 {
			c.put(r.x1-2-strWidth(h), r.y1-1, h, fgc(mix(th.bg, th.faint, k)), "")
			return
		}
	}
}

// drawReactTip shows who reacted while the pointer is on a reaction pill:
// "bob, carol reacted with :tada:".
func (m *Model) drawReactTip(c *canvas, g geo) {
	if !strings.HasPrefix(m.hover, "react:") || m.mode != modeNormal && m.mode != modeSelect {
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(m.hover, "react:"), ":", 3)
	if len(parts) < 3 {
		return
	}
	p := &m.main
	if parts[0] == "thr" {
		p = &m.thread
	}
	i := findRef(p.msgs, parts[1])
	if i < 0 {
		return
	}
	text := m.reactorsText(p.msgs[i].Reactions[parts[2]], parts[2])
	if text == "" {
		return
	}
	px, py := -1, -1
	for y := 0; y < g.statusY && px < 0; y++ {
		for x := 0; x < c.w; x++ {
			if c.actionAt(x, y) == m.hover {
				px, py = x, y
				break
			}
		}
	}
	if px < 0 {
		return
	}
	y := py - 1
	if y < g.msgTop {
		y = py + 1
	}
	text = " " + truncate(text, max(m.w-4, 1)) + " "
	tw := strWidth(text) + 2
	x := min(px, m.w-tw)
	if x < 0 || y < 0 || y >= g.statusY {
		return
	}
	th := m.st.th
	old := c.setClip(rect{0, 0, m.w, g.statusY})
	defer c.setClip(old)
	c.pill(x, y, text, fgc(th.bg).on(th.dim).with(aMonoRev), "")
}

// reactorsText is "you, bob and 3 others reacted with :tada:".
func (m *Model) reactorsText(us []uint64, emoji string) string {
	if len(us) == 0 {
		return ""
	}
	const show = 5
	var names []string
	for _, u := range us {
		if len(names) == show {
			break
		}
		n := "you"
		if u != m.me.ID {
			n = strings.TrimPrefix(m.atName(u), "@")
		}
		names = append(names, n)
	}
	who := strings.Join(names, ", ")
	if more := len(us) - len(names); more > 0 {
		who += " and " + strconv.Itoa(more) + " " + plural(more, "other", "others")
	} else if len(names) > 1 {
		who = strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	what := sanitize.Line(emoji)
	if n := emojiName(emoji); n != "" {
		what = ":" + n + ":"
	}
	return who + " reacted with " + what
}
