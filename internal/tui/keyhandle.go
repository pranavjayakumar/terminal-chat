package tui

import (
	"context"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/skailama/tc/internal/client"
)

// blinkFor is how long the cursor blinks after the last key.
const blinkFor = 5 * time.Second

func (m *Model) handleKey(k tea.KeyMsg) tea.Cmd {
	m.skipIntro() // a key ends the intro and still does its job
	defer m.staleOffers()
	if m.blinkIdle && !m.fx.off {
		m.blinkIdle = false
		return tea.Batch(m.input.Cursor.BlinkCmd(), m.handleKey0(k))
	}
	return m.handleKey0(k)
}

func (m *Model) handleKey0(k tea.KeyMsg) tea.Cmd {
	if cmd := m.keyActivity(); cmd != nil {
		return tea.Batch(cmd, m.handleKey1(k))
	}
	return m.handleKey1(k)
}

func (m *Model) handleKey1(k tea.KeyMsg) tea.Cmd {
	key := keyName(k)
	if key == kQuit {
		// Only while the hint is up: a stray Ctrl-C long after must not quit.
		if !m.ctrlC.IsZero() && m.now().Sub(m.ctrlC) <= infoTTL {
			return tea.Quit
		}
		m.ctrlC = m.now()
		m.setInfo(m.kn.of(ctrlCHint))
		return nil
	}
	if !m.ctrlC.IsZero() {
		m.ctrlC = time.Time{}
		if !m.noticeErr {
			m.clearNotice()
		}
	}
	if key != kEsc {
		m.escAt = time.Time{}
	}
	if key == kTalk {
		if cmd, ok := m.talkKey(); ok {
			return cmd
		}
	}
	if m.threadKey(k, key) {
		return nil
	}

	switch m.mode {
	case modeSwitcher:
		return m.switcherKey(k)
	case modeSearch:
		return m.searchKey(k)
	case modeActivity:
		return m.activityKey(k)
	case modeList:
		return m.listKey(keyName(k))
	case modeHelp:
		m.helpKey(key)
		return nil
	case modeVerify:
		m.verifyKey(key)
		return nil
	case modeDevices:
		return m.devicesKey(key)
	case modeDisable:
		return m.disableKey(key)
	case modeSettings:
		return m.settingsKey(key)
	case modeAgent:
		return m.agentPanelKey(k)
	case modeWatch:
		return m.watchKey(key)
	case modeViewer:
		if key == kSelCopy {
			if m.view.copy != "" {
				return m.copyCmd(m.view.copy)
			}
			return m.copyCmd(strings.Join(m.view.lines, "\n"))
		}
		m.viewerKey(key)
		if m.mode != modeViewer && len(m.afterSecret) > 0 {
			// Results that waited behind a one-time secret: show them now.
			held := m.afterSecret
			m.afterSecret = nil
			cmds := make([]tea.Cmd, len(held))
			for i, msg := range held {
				cmds[i] = func() tea.Msg { return msg }
			}
			return tea.Batch(cmds...)
		}
		return nil
	case modeConfirmDelete:
		m.mode = modeSelect
		m.clearNotice()
		if key == kConfirmYes {
			id := m.target.ID
			return m.call("delete", func(ctx context.Context) error { return m.c.Delete(ctx, id) })
		}
		return nil
	case modeEmoji:
		return m.emojiKey(k)
	case modeMsgMenu:
		return m.msgMenuKey(k)
	case modePanePick:
		return m.panePickKey(key)
	case modeSharePreview:
		return m.sharePreviewKey(key)
	case modeSelect:
		if cmd, handled := m.selectKey(k); handled {
			m.trimWiden()
			if m.focus() == &m.main {
				m.markRead() // the selection scrolled new messages into view
			}
			return cmd
		}
		m.leaveSelect()
	}
	return m.normalKey(k)
}

func (m *Model) normalKey(k tea.KeyMsg) tea.Cmd {
	key := keyName(k)
	empty := m.input.Value() == ""
	if m.compShown() {
		// The popup's keys come first, Esc included (before the mic or a ring).
		if cmd, ok := m.compKey(key); ok {
			return cmd
		}
	}
	switch {
	case key == kApproval:
		return m.jumpToApproval()
	case key == kTab && m.attachArmed():
		return m.attachPaste()
	case key == kTab && m.wrapArmed():
		m.wrapPaste()
		return nil
	case key == kTab && m.tabComplete():
		return nil
	case isSwitcher(key):
		m.openSwitcher()
		return nil
	case key == kActivity:
		m.openActivity()
		return nil
	case key == kEmoji:
		m.openPicker(false)
		return nil
	case key == kSidebar || key == kSidebarAlt:
		m.cycleSidebar()
		return nil
	case key == kSettings:
		m.openSettings("")
		return nil
	case key == kHelpAlt:
		m.openHelp()
		return nil
	case key == kBackChan:
		return m.backChannel()
	case key == kHuddle && m.active != 0:
		return m.huddleHere()
	case key == kWatch:
		return m.watchKeyNormal()
	case key == kMute && m.active != 0:
		return m.toggleMute(m.active)
	case menuKey(key) != "" && m.menuBarShown():
		return m.menuAction(menuKey(key))
	case key == kCtrlEnd || (key == kEnd && empty):
		p := m.focus()
		p.scroll, p.place = 0, false
		if p == &m.main {
			return m.markRead()
		}
		return nil
	case key == kClearLine:
		m.clearInput()
		return nil
	case isPrevChan(key):
		return m.cycle(-1, false)
	case isNextChan(key):
		return m.cycle(1, false)
	case isPrevUnread(key):
		return m.cycle(-1, true)
	case isNextUnread(key):
		return m.cycle(1, true)
	case key == kPgUp:
		return m.scrollBy(m.focus(), max(m.paneHeight(m.focus())-1, 1))
	case key == kPgDown:
		return m.scrollBy(m.focus(), -max(m.paneHeight(m.focus())-1, 1))
	case key == kEsc:
		// One Esc backs out one thing: a pane we stream first, then an
		// open mic (we're broadcasting either way), then a ring, then the
		// usual chain.
		if m.unpair() || m.cancelPending() {
			return nil
		}
		if m.micOff() {
			return nil
		}
		if m.al.Ring.Ch != 0 {
			m.stopRing(true) // dismissed
			return nil
		}
		switch {
		case m.editing != 0:
			m.cancelEdit()
		case m.thread.open():
			m.closeThread()
			m.layoutInput()
		case !empty:
			if !m.escAt.IsZero() && m.now().Sub(m.escAt) <= escWindow {
				m.escAt = time.Time{}
				m.clearInput()
				m.clearNotice()
				return nil
			}
			m.escAt = m.now()
			m.setNotice("Esc again to clear draft", false, false, escWindow)
		default:
			m.clearNotice()
		}
		return nil
	case key == kEnter:
		return m.submit()
	case key == kUp && empty:
		m.enterSelect()
		return nil
	}
	before := m.input.Value()
	var cmd tea.Cmd
	m.input.SetHeight(m.inputMax()) // see layoutInput
	if keyName(k) == "" && k.Type == tea.KeyRunes {
		// Multi-rune input is text: the textarea's own keymap would read
		// a typed "down" as cursor-down. InsertString sanitizes like typing.
		m.input.InsertString(string(k.Runes))
		// A paste (or a burst that may be one) never opens the popup, so a
		// pasted line followed by Enter is sent, not completed.
		m.closeComp()
		if m.input.Value() != before {
			m.dropWriteHints()
			if k.Paste {
				if before == "" {
					m.wr.pasteVal = m.input.Value() // the whole input was pasted
				}
				if !m.offerAttach(before, string(k.Runes)) {
					m.offerWrap(before)
				}
			}
		}
	} else {
		m.input, cmd = m.input.Update(k)
		if m.input.Value() != before {
			m.dropWriteHints()
			m.refreshComp()
		} else {
			m.hideComp() // a cursor move never opens it, so ↑/↓ and Enter stay theirs
		}
	}
	m.layoutInput()
	if v := m.input.Value(); v != before && v != "" && !strings.HasPrefix(v, "/") && m.editing == 0 {
		cmd = tea.Batch(cmd, m.sendTyping())
	}
	return cmd
}

func (m *Model) sendTyping() tea.Cmd {
	if m.active == 0 || m.status.State != client.Online || m.now().Sub(m.lastTyping) < 3*time.Second {
		return nil
	}
	m.lastTyping = m.now()
	ch, c := m.active, m.c
	return func() tea.Msg {
		_ = c.SendTyping(ch) // best effort
		return noopMsg{}
	}
}
