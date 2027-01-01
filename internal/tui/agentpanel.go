package tui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/skailama/tc/internal/agent"
	"github.com/skailama/tc/internal/agent/home"
	"github.com/skailama/tc/internal/agent/memory"
	"github.com/skailama/tc/internal/agent/tools"
	"github.com/skailama/tc/internal/proto"
	"github.com/skailama/tc/internal/sanitize"
)

// The agent panel (⌥K › Agent, or a click on my agent in the sidebar): one
// page, no tabs. State, spend and asks at the top, the mode, then one row
// per setting; Memory and Activity open a page of their own. Settings live
// in the agent home on its home machine (internal/agent/home); the channels
// it reads live on the server (agent.access). With no agent yet it offers
// the setup: a handle and an icon.

// agentHomeState is my agent's home as this machine sees it.
type agentHomeState struct {
	dir  string // the agent home ("" when tc doesn't know where)
	ok   bool   // its config.json is here
	here bool   // and it lives on this computer (agent.HomeHere)
	cfg  home.Config
	err  string // why the config can't be read
}

// loadAgentHome reads my agent's config.json (a small local file).
func (m *Model) loadAgentHome() {
	h := agentHomeState{dir: m.opt.AgentDir}
	if h.dir != "" {
		if _, err := os.Stat(home.PathsFor(h.dir).Config); err == nil {
			cfg, err := home.LoadConfig(h.dir)
			if err != nil {
				h.err = err.Error()
			} else {
				h.ok, h.cfg = true, cfg
				h.here = agent.HomeHere(filepath.Dir(h.dir))
			}
		}
	}
	m.ag.home = h
}

// agentPanel is the panel's state.
type agentPanel struct {
	page    string // "" the main page, or a sub-page (see agentPages)
	row     int
	scroll  int
	confirm string // a pending "y to confirm": "forget:<path>", "undo"
	editing bool   // the line input is open (setup handle, folder path)
	busy    bool

	status   agent.Status
	statusOK bool
	spent    float64
	asks     []askCount
	activity []agent.Activity
	notes    []memory.NoteInfo
	memErr   string
	note     memory.Note // the note page
	access   []uint64
	accessOK bool
	jobs     []tools.Job // schedules and reminders
	jobsErr  string
	ed       textarea.Model // the memory note editor
	edNote   memory.Note    // the note being edited (Path set; new notes have no Modified)
	adding   bool           // the line input names a new note

	icon, color int // setup choices
	err         string
}

type askCount struct {
	name string
	n    int
}

// Sub-pages.
const (
	apMain     = ""
	apReads    = "reads"
	apFolders  = "folders"
	apLimits   = "limits"
	apMemory   = "memory"
	apNote     = "note"
	apActivity = "activity"
	apSetup    = "setup"
	apIcon     = "icon"
	apJobs     = "schedules"
	apMemEdit  = "memedit"
)

// Main page rows, in order.
var apRows = []string{"Mode", "Approvals", "Icon", "Reads", "Folders", "Limits", "Schedules", "Memory", "Activity", "Personality"}

// apApprovals are the Approvals row's levels, in order, with their names.
var apApprovals = []struct {
	id   home.Approvals
	name string
}{
	{home.ApproveAlways, "Ask for everything"},
	{home.ApproveWorkOnly, "Only for code & PRs"},
	{home.ApproveNever, "Never"},
}

// stepApprovals moves the Approvals level by d (wrapping on ⏎).
func (m *Model) stepApprovals(d int, wrap bool) {
	i := slices.IndexFunc(apApprovals, func(a struct {
		id   home.Approvals
		name string
	}) bool {
		return a.id == m.ag.home.cfg.Approvals
	})
	if i < 0 {
		i = 1
	}
	if wrap {
		i = (i + d + len(apApprovals)) % len(apApprovals)
	} else {
		i = min(max(i+d, 0), len(apApprovals)-1)
	}
	lv := apApprovals[i].id
	m.saveAgentConfig(func(c *home.Config) { c.Approvals = lv })
}

type (
	agentAccessMsg struct {
		chans []uint64
		err   error
	}
	agentSetupMsg struct {
		a   proto.Agent
		err error
	}
	agentDMMsg struct {
		ch  uint64
		err error
	}
	agentIconMsg struct {
		a   proto.Agent
		err error
	}
)

// openAgentPanel opens the panel (or the setup when I have no agent).
func (m *Model) openAgentPanel() tea.Cmd {
	m.leaveSelect()
	m.mode = modeAgent
	m.fx.dialogAt = m.now()
	m.ag.panel = agentPanel{icon: 0, color: -1}
	m.loadAgentHome()
	if _, ok := m.myAgent(); !ok {
		m.ag.panel.page = apSetup
		m.line.Reset()
		m.line.Placeholder = "rocky"
		m.line.Prompt = ""
		m.line.Focus()
		m.ag.panel.editing = true
		return nil
	}
	m.refreshPanel()
	return m.fetchAccess()
}

func (m *Model) fetchAccess() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, reqTimeout)
		defer cancel()
		chans, err := m.c.AgentAccess(ctx)
		return agentAccessMsg{chans, err}
	}
}

// refreshPanel re-reads what the panel shows from the agent home.
func (m *Model) refreshPanel() {
	m.loadAgentHome()
	p := &m.ag.panel
	h := m.ag.home
	p.statusOK, p.spent, p.asks, p.activity = false, 0, nil, nil
	if !h.ok {
		return
	}
	state := home.PathsFor(h.dir).State
	if st, err := agent.ReadStatus(state); err == nil && st.State != "" {
		p.status, p.statusOK = st, true
	}
	now := time.Now() // the ledger's days are the supervisor's: wall-clock local days
	if l, err := agent.OpenLedger(state); err == nil {
		p.spent = l.Spent(now)
		for _, u := range m.userList {
			if n := l.Asks(u.ID, now); n > 0 {
				name := sanitize.Line(u.Name)
				if u.ID == m.me.ID {
					name = "you"
				}
				p.asks = append(p.asks, askCount{name, n})
			}
		}
		slices.SortStableFunc(p.asks, func(a, b askCount) int { return b.n - a.n })
	}
	if acts, err := agent.ReadActivity(state, 200); err == nil {
		slices.Reverse(acts)
		p.activity = acts
	}
	p.jobs, p.jobsErr = nil, ""
	if jobs, err := tools.LoadJobs(state); err != nil {
		p.jobsErr = err.Error()
	} else {
		p.jobs = jobs
	}
	p.notes, p.memErr = nil, ""
	if st, err := memory.Open(h.dir); err != nil {
		p.memErr = err.Error()
	} else if notes, err := st.List(); err != nil {
		p.memErr = err.Error()
	} else {
		p.notes = notes
	}
}

// runCost is what my agent's run cost: the audit log's entries inside it.
func (m *Model) runCost(run *agentRun) float64 {
	if !m.ag.home.ok {
		return 0
	}
	acts, err := agent.ReadActivity(home.PathsFor(m.ag.home.dir).State, 50)
	if err != nil {
		return 0
	}
	var usd float64
	for _, a := range acts {
		t := time.UnixMilli(a.T)
		if !t.Before(run.start.Add(-time.Second)) && !t.After(run.end.Add(time.Minute)) {
			usd += a.USD
		}
	}
	return usd
}

// saveAgentConfig writes a changed config and says so.
func (m *Model) saveAgentConfig(change func(*home.Config)) {
	h := &m.ag.home
	if !h.ok || !h.here {
		m.setInfo("its settings live on its home computer · open tc there")
		return
	}
	cfg := h.cfg
	change(&cfg)
	if err := home.SaveConfig(h.dir, cfg); err != nil {
		m.setErr("agent", err)
		return
	}
	h.cfg = cfg
}

// agentMsg handles the panel's async results; false: not one of them.
func (m *Model) agentMsg(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case agentAccessMsg:
		m.ag.panel.busy = false
		if msg.err != nil {
			if m.mode == modeAgent {
				m.ag.panel.err = errText(msg.err)
			}
			return nil, true
		}
		m.ag.panel.access, m.ag.panel.accessOK = msg.chans, true
		return nil, true
	case agentSetupMsg:
		p := &m.ag.panel
		p.busy = false
		if msg.err != nil {
			p.err = errText(msg.err)
			return nil, true
		}
		m.reloadAgents()
		m.loadAgentHome()
		m.setInfo(agentName(msg.a.Handle) + " is set up · it starts with tc background")
		p.page, p.row, p.editing, p.err = apMain, 0, false, ""
		m.line.Blur()
		m.refreshPanel()
		return tea.Batch(m.fetchAccess(), m.openAgentDM()), true
	case agentIconMsg:
		p := &m.ag.panel
		p.busy = false
		if msg.err != nil {
			p.err = errText(msg.err)
			return nil, true
		}
		m.reloadAgents()
		if m.ag.home.ok && m.ag.home.here {
			m.saveAgentConfig(func(c *home.Config) { c.Icon = msg.a.Icon })
		}
		m.setInfo(agentName(msg.a.Handle) + "'s icon is saved · everyone sees it now")
		if p.page == apIcon {
			p.page, p.row, p.err = apMain, slices.Index(apRows, "Icon"), ""
		}
		return nil, true
	case agentDMMsg:
		if msg.err != nil {
			m.setErr("agent DM", msg.err)
			return nil, true
		}
		m.reloadChans()
		m.reloadAgents()
		if m.mode == modeAgent {
			m.mode = modeNormal
		}
		return m.openChannel(msg.ch), true
	}
	return nil, false
}

// openAgentDM opens (creating if needed) my chat with my agent.
func (m *Model) openAgentDM() tea.Cmd {
	if m.ag.dm != 0 {
		if m.mode == modeAgent {
			m.mode = modeNormal
		}
		return m.openChannel(m.ag.dm)
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, reqTimeout)
		defer cancel()
		ch, err := m.c.OpenAgentDM(ctx)
		return agentDMMsg{ch.ID, err}
	}
}
