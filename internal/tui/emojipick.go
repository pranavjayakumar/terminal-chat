package tui

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/skailama/tc/internal/client"
	"github.com/skailama/tc/internal/sanitize"
)

// The emoji picker: a floating panel with a search box, category tabs, a
// grid and a preview row. In select mode (+, the ☺ toolbar button, the ☺+
// pill) it sits by the selected message and reacts to it; from the input
// (⌥E) it sits above the input box and inserts at the cursor.

const (
	pickCols    = 10 // emoji per grid row at full width
	pickGrid    = 8  // grid rows at full height
	pickMaxQ    = 32 // runes in the search box
	pickSecFreq = -1 // section of the frequently used row
	pickSecHits = -2 // section of search results
)

type pickItem struct {
	e   string
	def int // emojiTable row, -1 for a literal emoji typed into the search
	sec int // emojiCats index, pickSecFreq or pickSecHits
}

// pickRow is one grid row: a section title, or items[from:to].
type pickRow struct {
	sec      int
	title    bool
	from, to int
}

type emojiPicker struct {
	open   bool
	react  bool // reacting to m.target; otherwise inserting into the input
	back   mode // the mode Esc returns to
	query  string
	all    []pickItem // every item for the query
	items  []pickItem // all, with the frequently used row cut to two grid rows
	rows   []pickRow
	cols   int // rows are laid out for this many columns
	sel    int // index into items
	top    int // first grid row on screen
	at     time.Time
	shutAt time.Time // closed: it fades out from here

	// Where the selected message's first row was drawn in the last frame.
	anchored   bool
	ax, ay, aw int
	ayEnd      int // its last row
}

// pickBox is the picker's geometry for the current screen.
type pickBox struct {
	r       rect
	cols    int
	grid    int  // grid rows on screen
	framed  bool // rounded frame with title and hints
	tabs    bool // the category row and its divider
	preview bool // the divider and preview row at the bottom
}

// pickSize sizes the panel; r has the size only, pickPlace positions it.
func (m *Model) pickSize(g geo) pickBox {
	bottom := g.inY - 1
	if !g.boxed {
		bottom = g.inY
	}
	availW := m.w - g.L // never under the sidebar
	if !m.emo.react {
		availW = g.inW
	}
	availH := bottom - g.top
	var b pickBox
	if availW < 4 || availH < 1 {
		return b
	}
	b.cols = min(pickCols, (availW-6)/4)
	w := 4*b.cols + 6
	b.framed = b.cols >= 1 && availH >= 4
	if !b.framed {
		b.cols = max(min(pickCols, availW/4), 1)
		w = 4 * b.cols
		b.grid = availH - 1
		b.r = rect{0, 0, w, availH}
		return b
	}
	h := 0
	switch {
	case availH >= 9:
		b.tabs, b.preview = true, true
		b.grid = min(pickGrid, availH-7)
		h = b.grid + 7
	default:
		b.grid = min(pickGrid, availH-3)
		h = b.grid + 3
	}
	b.r = rect{0, 0, w, h}
	return b
}

// pickPlace puts the panel by the selected message (react) or above the
// input box's left edge (insert), always inside [g.top, the input).
func (m *Model) pickPlace(g geo, b pickBox) rect {
	bottom := g.inY - 1
	if !g.boxed {
		bottom = g.inY
	}
	w, h := b.r.x1, b.r.y1
	x, y := g.inX, bottom-h
	if m.emo.react {
		x, y = m.w-w, bottom-h
		if e := &m.emo; e.anchored {
			// Below the message, else above it, so it stays readable;
			// over its body (under the name row) only when neither fits.
			x = e.ax + e.aw - w
			switch {
			case e.ayEnd+1+h <= bottom:
				y = e.ayEnd + 1
			case e.ay-h >= g.top:
				y = e.ay - h
			default:
				y = e.ay + 1
			}
		}
		x = min(max(x, g.L), m.w-w)
	}
	y = min(max(y, g.top), bottom-h)
	return rect{x, y, x + w, y + h}
}

// openPicker opens the picker: react to the selected message, or insert.
func (m *Model) openPicker(react bool) {
	back := modeNormal
	if react {
		sel, ok := m.selected()
		if !ok || sel.Deleted {
			return
		}
		if sel.ID == 0 {
			m.setInfo("not sent yet — react once it is")
			return
		}
		m.target = sel
		back = modeSelect
	} else {
		m.hideComp()
	}
	m.emo = emojiPicker{open: true, react: react, back: back, at: m.now()}
	m.mode = modeEmoji
	m.fillPicker()
}

// closePicker goes back to the mode the picker came from; fade lets it
// fade out (Esc, a pick) rather than vanish (a channel switch).
func (m *Model) closePicker(fade bool) {
	if !m.emo.open {
		return
	}
	m.emo.open = false
	m.emo.shutAt = time.Time{}
	if fade {
		m.emo.shutAt = m.now()
	}
	if m.mode == modeEmoji {
		m.mode = m.emo.back
	}
	if m.mode == modeSelect {
		if _, ok := m.selected(); !ok {
			m.leaveSelect()
		}
	}
}

// fillPicker rebuilds the items for the query: every category with the
// frequently used row first, or the search results.
func (m *Model) fillPicker() {
	e := &m.emo
	e.all = e.all[:0]
	freq := m.freqList()
	if q := strings.ToLower(strings.TrimSpace(e.query)); q != "" {
		if lit, ok := resolveEmoji(q); ok && gridSafe(lit) && emojiDefOf(lit) < 0 && !isASCII(q) {
			e.all = append(e.all, pickItem{e: lit, def: -1, sec: pickSecHits})
		}
		for _, h := range searchEmoji(q, freq, true, 0) {
			e.all = append(e.all, pickItem{e: emojiTable[h.def].e, def: h.def, sec: pickSecHits})
		}
	} else {
		for _, f := range freq {
			if gridSafe(f) {
				e.all = append(e.all, pickItem{e: f, def: emojiDefOf(f), sec: pickSecFreq})
			}
		}
		for i, d := range emojiTable {
			e.all = append(e.all, pickItem{e: d.e, def: i, sec: int(d.cat)})
		}
	}
	e.sel, e.top, e.cols, e.rows, e.items = 0, 0, 0, nil, e.items[:0]
	m.hover = "" // its index named another emoji
	m.pickLayout(max(m.pickSize(m.geo()).cols, 1))
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// pickLayout lays the items out in cols columns: a title row per section,
// then its emoji. The frequently used row shows at most two grid rows. A
// new column count (a resize) keeps the same emoji selected.
func (m *Model) pickLayout(cols int) {
	e := &m.emo
	if e.cols == cols && e.rows != nil {
		return
	}
	var keep pickItem
	if e.sel >= 0 && e.sel < len(e.items) {
		keep = e.items[e.sel]
	}
	e.cols, e.rows, e.items = cols, e.rows[:0], e.items[:0]
	nfreq := 0
	for _, it := range e.all {
		if it.sec == pickSecFreq {
			if nfreq++; nfreq > 2*cols {
				continue
			}
		}
		if n := len(e.items); n == 0 || e.items[n-1].sec != it.sec {
			e.rows = append(e.rows, pickRow{sec: it.sec, title: true, from: n, to: n})
		}
		e.items = append(e.items, it)
	}
	if len(e.items) == 0 {
		e.rows = append(e.rows, pickRow{sec: pickSecHits, title: true})
	}
	// Split each section's run of items into grid rows.
	var rows []pickRow
	for i, t := range e.rows {
		end := len(e.items)
		if i+1 < len(e.rows) {
			end = e.rows[i+1].from
		}
		rows = append(rows, t)
		for k := t.from; k < end; k += cols {
			rows = append(rows, pickRow{sec: t.sec, from: k, to: min(k+cols, end)})
		}
	}
	e.rows = rows
	if keep.e != "" {
		if i := slices.Index(e.items, keep); i >= 0 {
			e.sel = i
		}
	}
	e.sel = min(e.sel, max(len(e.items)-1, 0))
}

// pickRowOf is the grid row holding item i, or -1.
func (m *Model) pickRowOf(i int) int {
	for r, row := range m.emo.rows {
		if !row.title && i >= row.from && i < row.to {
			return r
		}
	}
	return -1
}

// pickShow scrolls so the selection is on screen, with its section's title
// when the selection is in the section's first row.
func (m *Model) pickShow(grid int) {
	e := &m.emo
	r := m.pickRowOf(e.sel)
	if r < 0 || grid <= 0 {
		return
	}
	first := r
	if r > 0 && e.rows[r-1].title {
		first = r - 1
	}
	if first < e.top {
		e.top = first
	}
	if r >= e.top+grid {
		e.top = r - grid + 1
	}
	e.top = min(max(e.top, 0), max(len(e.rows)-grid, 0))
}

// pickSection is the section the selection is in.
func (m *Model) pickSection() int {
	if e := &m.emo; e.sel >= 0 && e.sel < len(e.items) {
		return e.items[e.sel].sec
	}
	return pickSecHits
}

// pickTabs are the tab strip's sections: frequently used, then each
// category.
func pickTabs() []int {
	out := []int{pickSecFreq}
	for i := range emojiCats {
		out = append(out, i)
	}
	return out
}

// pickJump selects the first emoji of section sec and scrolls its title to
// the top; a search is cleared first.
func (m *Model) pickJump(sec int, b pickBox) {
	e := &m.emo
	if e.query != "" {
		e.query = ""
		m.fillPicker()
		m.pickLayout(b.cols)
	}
	for r, row := range e.rows {
		if row.title && row.sec == sec {
			e.sel, e.top = row.from, r
			e.top = min(e.top, max(len(e.rows)-b.grid, 0))
			return
		}
	}
}

// emojiKey handles a key while the picker is open.
func (m *Model) emojiKey(k tea.KeyMsg) tea.Cmd {
	e := &m.emo
	b := m.pickSize(m.geo())
	m.pickLayout(max(b.cols, 1))
	key := keyName(k)
	move := func(r int) { // to grid row r, same column where it can
		if r < 0 || r >= len(e.rows) {
			return
		}
		cur := m.pickRowOf(e.sel)
		col := 0
		if cur >= 0 {
			col = e.sel - e.rows[cur].from
		}
		e.sel = e.rows[r].from + min(col, e.rows[r].to-e.rows[r].from-1)
	}
	step := func(dir int) { // the next emoji row up (-1) or down (1)
		for r := m.pickRowOf(e.sel) + dir; r >= 0 && r < len(e.rows); r += dir {
			if !e.rows[r].title {
				move(r)
				return
			}
		}
	}
	switch key {
	case kEsc, kEmoji:
		m.closePicker(true)
		return nil
	case kEnter:
		return m.pickEmoji(e.sel)
	case kLeft:
		e.sel = max(e.sel-1, 0)
	case kRight:
		e.sel = min(e.sel+1, max(len(e.items)-1, 0))
	case kUp, "ctrl+p":
		step(-1)
	case kDown, "ctrl+n":
		step(1)
	case kPgUp, kPgDown:
		dir := 1
		if key == kPgUp {
			dir = -1
		}
		for range max(b.grid-1, 1) {
			step(dir)
		}
	case kTab, kShiftTab:
		tabs := pickTabs()
		i := slices.Index(tabs, m.pickSection())
		switch {
		case i < 0 && key == kTab:
			i = 0
		case i < 0:
			i = len(tabs) - 1
		case key == kTab:
			i = (i + 1) % len(tabs)
		default:
			i = (i - 1 + len(tabs)) % len(tabs)
		}
		m.pickJump(tabs[i], b)
		return nil
	case "backspace", "ctrl+h":
		if e.query != "" {
			_, n := utf8.DecodeLastRuneInString(e.query)
			m.setPickQuery(e.query[:len(e.query)-n])
		}
		return nil
	case kClearLine:
		m.setPickQuery("")
		return nil
	default:
		if k.Type == tea.KeyRunes && !k.Alt && !k.Paste && len(k.Runes) == 1 && k.Runes[0] >= '1' && k.Runes[0] <= '9' {
			if cmd, ok := m.pickRecent(int(k.Runes[0] - '0')); ok {
				return cmd
			}
		}
		if k.Type == tea.KeyRunes && !k.Alt && key != kSwitcher {
			m.setPickQuery(e.query + string(k.Runes))
		} else if k.Type == tea.KeySpace {
			m.setPickQuery(e.query + " ")
		}
		return nil
	}
	m.pickShow(b.grid)
	return nil
}

// setPickQuery changes the search: one line, no controls or bidi marks,
// at most pickMaxQ runes.
func (m *Model) setPickQuery(q string) {
	q = dropBidi(sanitize.Line(strings.TrimLeftFunc(q, unicode.IsSpace)))
	if rs := []rune(q); len(rs) > pickMaxQ {
		q = string(rs[:pickMaxQ])
	}
	if q == m.emo.query {
		return
	}
	m.emo.query = q
	m.fillPicker()
}

// pickEmoji uses item i: reacts to the target (or takes its reaction back
// when it is already mine) or inserts it at the input's cursor.
func (m *Model) pickEmoji(i int) tea.Cmd {
	e := &m.emo
	if i < 0 || i >= len(e.items) {
		return nil
	}
	emoji := e.items[i].e
	react := e.react
	m.closePicker(true)
	m.noteEmoji(emoji)
	if !react {
		m.input.SetHeight(m.inputMax()) // see layoutInput
		m.input.InsertString(emoji)
		m.layoutInput()
		return nil
	}
	return m.reactWith(m.currentTarget(), emoji)
}

// currentTarget is the message being reacted to as it is now: reactions
// from elsewhere may have arrived while the picker was open.
func (m *Model) currentTarget() client.Message {
	for _, p := range []*pane{&m.main, &m.thread} {
		for _, x := range p.msgs {
			if x.ID == m.target.ID {
				return x
			}
		}
	}
	return m.target
}

// reactWith toggles my reaction emoji on message x.
func (m *Model) reactWith(x client.Message, emoji string) tea.Cmd {
	id, mine := x.ID, slices.Contains(x.Reactions[emoji], m.me.ID)
	if !mine {
		m.noteReact(emoji)
	}
	return m.call("react", func(ctx context.Context) error {
		if mine {
			return m.c.Unreact(ctx, id, emoji)
		}
		return m.c.React(ctx, id, emoji)
	})
}

// pickMouse handles a click on the picker's actions.
func (m *Model) pickMouse(kind, rest string) tea.Cmd {
	if m.mode != modeEmoji {
		return nil
	}
	switch kind {
	case "emo":
		i, err := strconv.Atoi(rest)
		if err != nil {
			return nil
		}
		return m.pickEmoji(i)
	case "emotab":
		sec, err := strconv.Atoi(rest)
		if err != nil {
			return nil
		}
		b := m.pickSize(m.geo())
		m.pickLayout(max(b.cols, 1))
		m.pickJump(sec, b)
	case "emoclose":
		m.closePicker(true)
	}
	return nil
}

// pickWheel scrolls the grid; the selection follows into the view so the
// preview and Enter match what is on screen.
func (m *Model) pickWheel(up bool) {
	e := &m.emo
	b := m.pickSize(m.geo())
	m.pickLayout(max(b.cols, 1))
	if up {
		e.top -= 3
	} else {
		e.top += 3
	}
	e.top = min(max(e.top, 0), max(len(e.rows)-b.grid, 0))
	m.hover = ""
	if r := m.pickRowOf(e.sel); r >= e.top && r < e.top+b.grid {
		return
	}
	for r := e.top; r < e.top+b.grid && r < len(e.rows); r++ {
		if !e.rows[r].title {
			e.sel = e.rows[r].from
			return
		}
	}
}

func (m *Model) pickShown() bool {
	return m.emo.open && m.mode == modeEmoji || m.running(m.emo.shutAt, dToast)
}
