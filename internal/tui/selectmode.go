package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/skailama/tc/internal/client"
	"github.com/skailama/tc/internal/sanitize"
)

// ---- scrolling ----

func (m *Model) paneWidth(p *pane) int {
	d := m.dims()
	if p == &m.thread {
		return d.thrW
	}
	return d.msgW
}

func (m *Model) clampScroll(p *pane) {
	if !p.open() {
		return
	}
	w, h := m.paneWidth(p), m.paneHeight(p)
	if w <= 0 || h <= 0 {
		return
	}
	lines, _ := m.paneLines(p, w)
	p.scroll = min(max(p.scroll, 0), max(len(lines)-h, 0))
}

// scrollBy scrolls p up by n lines (down if negative); reaching the top of
// the channel pane loads older messages.
func (m *Model) scrollBy(p *pane, n int) tea.Cmd {
	if !p.open() {
		return nil
	}
	w, h := m.paneWidth(p), m.paneHeight(p)
	if w <= 0 || h <= 0 {
		return nil
	}
	lines, _ := m.paneLines(p, w)
	top := max(len(lines)-h, 0)
	p.scroll = min(max(p.scroll+n, 0), top)
	p.place = false
	m.hover = "" // the list moved under the pointer
	if p == &m.main {
		m.markRead() // scrolling down reads what comes into view
		if n > 0 && p.scroll == top {
			return m.loadOlder()
		}
	}
	return nil
}

// ---- select mode ----

func (m *Model) enterSelect() {
	p := m.focus()
	if len(p.msgs) == 0 {
		return
	}
	m.mode = modeSelect
	p.sel = len(p.msgs) - 1
	m.ensureVisible(p)
	m.updatePlaceholder()
}

func (m *Model) leaveSelect() {
	m.mode = modeNormal
	m.main.sel, m.thread.sel = -1, -1
	if m.jump.wide != 0 {
		m.endWiden(true)
		m.main.scroll, m.main.place = 0, false
	}
	m.updatePlaceholder()
}

func (m *Model) selected() (client.Message, bool) {
	p := m.focus()
	if p.sel < 0 || p.sel >= len(p.msgs) {
		return client.Message{}, false
	}
	return p.msgs[p.sel], true
}

// ensureVisible scrolls so the selected message is on screen.
func (m *Model) ensureVisible(p *pane) {
	p.place = false
	w, h := m.paneWidth(p), m.paneHeight(p)
	if w <= 0 || h <= 0 || p.sel < 0 {
		return
	}
	lines, owner := m.paneLines(p, w)
	first, last := -1, -1
	for i, o := range owner {
		if o == p.sel {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		return
	}
	total := len(lines)
	// Visible range is [total-h-scroll, total-scroll).
	if bottom := total - p.scroll; last >= bottom {
		p.scroll = total - last - 1
	}
	if top := total - h - p.scroll; first < top {
		p.scroll = total - h - first
	}
	p.scroll = min(max(p.scroll, 0), max(total-h, 0))
}

// selectByPage moves the selection about one screen of lines up (dir -1)
// or down (dir 1).
func (m *Model) selectByPage(p *pane, dir int) {
	w, h := m.paneWidth(p), m.paneHeight(p)
	if w <= 0 || p.sel < 0 {
		return
	}
	_, owner := m.paneLines(p, w)
	cur := -1
	for i, o := range owner {
		if o == p.sel {
			cur = i
			if dir < 0 {
				break
			}
		}
	}
	if cur < 0 {
		return
	}
	target := min(max(cur+dir*max(h-1, 1), 0), len(owner)-1)
	// Land on the nearest message line in the direction of travel.
	for target >= 0 && target < len(owner) && owner[target] < 0 {
		target -= dir
	}
	if target >= 0 && target < len(owner) && owner[target] >= 0 && owner[target] != p.sel {
		p.sel = owner[target]
	} else if dir < 0 {
		p.sel = 0
	} else {
		p.sel = len(p.msgs) - 1
	}
	m.ensureVisible(p)
}

func (m *Model) selectKey(k tea.KeyMsg) (tea.Cmd, bool) {
	p := m.focus()
	key := keyName(k)
	switch key {
	case kEsc:
		m.leaveSelect()
		return nil, true
	case kUp:
		if p.sel > 0 {
			p.sel--
			m.ensureVisible(p)
		} else if p == &m.main {
			return m.loadOlder(), true
		}
		return nil, true
	case kDown:
		if p.sel < len(p.msgs)-1 {
			p.sel++
			m.ensureVisible(p)
		} else {
			m.leaveSelect()
			p.scroll, p.place = 0, false
			return m.markRead(), true
		}
		return nil, true
	case kPgUp:
		m.selectByPage(p, -1)
		return nil, true
	case kPgDown:
		m.selectByPage(p, 1)
		return nil, true
	case kHome, "g":
		p.sel = 0
		m.ensureVisible(p)
		return nil, true
	case kEnd, kCtrlEnd, "G":
		p.sel = len(p.msgs) - 1
		m.ensureVisible(p)
		return nil, true
	case kSelMine:
		for i := len(p.msgs) - 1; i >= 0; i-- {
			if x := p.msgs[i]; m.ownMsg(x) && !x.Deleted {
				p.sel = i
				m.ensureVisible(p)
				return nil, true
			}
		}
		m.setInfo("no message of yours loaded here")
		return nil, true
	}
	sel, ok := m.selected()
	if !ok {
		return nil, false
	}
	if cmd, ok := m.approvalKey(key); ok {
		return cmd, true
	}
	if (key == kEnter || key == " " || key == kSelUnfold) && m.ag.folds[sel.ID] != nil {
		m.toggleFold(sel.ID)
		m.ensureVisible(m.focus())
		return nil, true
	}
	mine := m.ownMsg(sel)
	switch key {
	case kSelEdit:
		if !mine || sel.ID == 0 || sel.Deleted {
			m.setInfo("you can only edit your own sent messages")
			return nil, true
		}
		if !sel.Sec.Trusted() {
			// Encrypted channels: only verified messages carry the id an
			// encrypted edit refers to.
			m.setInfo("this message can't be edited")
			return nil, true
		}
		m.leaveSelect()
		// A jump can leave select mode with a draft in the input: keep it
		// in its slot; cancelEdit puts it back.
		m.setDraft(m.dk, m.input.Value())
		m.editing = sel.ID
		m.editOrig = sanitize.Text(sel.Body)
		if hidesBody(sel) {
			m.editOrig = "" // the 📎 stand-in isn't text to edit: what is typed becomes the caption
		}
		m.input.SetValue(m.editOrig)
		m.layoutInput()
		m.setHint("editing — Enter to save, Esc to cancel")
		return nil, true
	case kSelDelete:
		if sel.Failed != "" {
			if err := m.c.DiscardFailed(sel.Local); err != nil {
				m.setErr("discard", err)
			}
			return nil, true
		}
		if !mine || sel.ID == 0 || sel.Deleted {
			m.setInfo("you can only delete your own sent messages")
			return nil, true
		}
		m.target = sel
		m.mode = modeConfirmDelete
		m.setHint("delete this message? y to confirm")
		return nil, true
	case kSelReply:
		if sel.Failed != "" {
			if err := m.c.RetryFailed(sel.Local); err != nil {
				m.setErr("retry", err)
			}
			return nil, true
		}
		root := sel.ID
		if sel.Thread != 0 {
			root = sel.Thread
		}
		if root == 0 {
			return nil, true
		}
		m.leaveSelect()
		cmd := m.openThread(root)
		m.layoutInput()
		return cmd, true
	case kSelReact, kEmoji:
		m.openPicker(true)
		return nil, true
	case kSelCopy:
		return m.copyCmd(sanitize.Text(sel.Body)), true
	case kSelCode:
		code := codeOnly(sel.Body)
		if sel.Deleted || code == "" {
			m.setInfo("no code block in this message")
			return nil, true
		}
		return m.copyCmd(code), true
	case kSelPin:
		if sel.ID == 0 || sel.Deleted {
			return nil, true
		}
		id, pinned := sel.ID, sel.Pinned
		return m.callThen("pin", func(ctx context.Context) (tea.Msg, error) {
			if pinned {
				return infoMsg("unpinned"), m.c.Unpin(ctx, id)
			}
			return infoMsg("pinned"), m.c.Pin(ctx, id)
		}), true
	case kSelView:
		m.openViewer(sel)
		return nil, true
	case kSelQuote:
		m.quoteSelected(sel)
		return nil, true
	case kSelLink:
		return m.openSelectedLink(sel), true
	case kSelSave, kSelOpen:
		if len(sel.Files) == 0 || sel.Deleted {
			return nil, false // no file: the letter leaves select mode and is typed, as before
		}
		return m.saveFiles(sel, -1, key == kSelOpen), true
	case kSelMenu, kEnter:
		m.openMsgMenu()
		return nil, true
	}
	return nil, false
}

// cancelEdit ends an edit: its text leaves the input and the draft that was
// there when the edit began (held in m.drafts meanwhile) comes back.
func (m *Model) cancelEdit() {
	if m.editing == 0 {
		return
	}
	m.editing, m.editOrig = 0, ""
	m.input.SetValue(m.drafts[m.dk])
	m.hideComp()
	m.layoutInput()
	m.clearNotice()
}
