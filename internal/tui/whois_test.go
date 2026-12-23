package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/skailama/tc/internal/client"
	"github.com/skailama/tc/internal/e2ecrypto"
	"github.com/skailama/tc/internal/proto"
)

func (f *fakeClient) KeyTrust(user uint64) client.KeyTrust {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tr.keyTrust[user]
}

// whoisAt opens /whois line at w×h with the clock an hour after bob's last
// message in #general (newFake: id 138, base+25h28m).
func whoisAt(t *testing.T, w, h int, line string, setup func(*Model, *fakeClient)) (*Model, string) {
	t.Helper()
	m, f := newTestModelFake(t, w, h)
	base := time.Date(2026, 10, 8, 10, 40, 0, 0, time.Local)
	m.now = func() time.Time { return base.Add(26*time.Hour + 28*time.Minute) }
	if setup != nil {
		setup(m, f)
	}
	runInput(t, m, line)
	if m.mode != modeList {
		t.Fatalf("%s: mode %v, notice %q", line, m.mode, m.notice)
	}
	return m, checkView(t, m, line)
}

func TestWhoisShowsWhatTheClientKnows(t *testing.T) {
	_, v := whoisAt(t, 200, 60, "/whois @bob", func(m *Model, f *fakeClient) {
		f.dv.list = map[uint64][]client.DeviceInfo{2: {
			{ID: e2ecrypto.DevID{1}, User: 2, Verified: true},
			{ID: e2ecrypto.DevID{2}, User: 2},
			{ID: e2ecrypto.DevID{3}, User: 2, Verified: true, Revoked: true},
		}}
		f.tr.keyTrust = map[uint64]client.KeyTrust{2: client.KeysFirstUse}
	})
	for _, want := range []string{
		"whois @bob",
		"name      (no display name)",
		"handle    @bob",
		"presence  away: lunch",
		"last post 1h ago in #general",
		"channels  2: #backend, #general",
		"keys      not verified · /verify @bob",
		"devices   2 active, 1 unverified · /devices @bob",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "role") {
		t.Errorf("a role row for a plain member:\n%s", v)
	}
}

func TestWhoisKeysAndRoles(t *testing.T) {
	_, v := whoisAt(t, 200, 60, "/whois carol", func(m *Model, f *fakeClient) {
		f.users[2].Admin = true
		f.tr.keyTrust = map[uint64]client.KeyTrust{3: client.KeysVerified}
		m.reloadUsers()
	})
	for _, want := range []string{"name      Carol C", "presence  offline", "keys      verified", "channels  2: #general, #secret", "devices   none known"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	_, v = whoisAt(t, 200, 60, "/whois @bob", func(m *Model, f *fakeClient) {
		f.users[1].Admin = true
		f.tr.keyTrust = map[uint64]client.KeyTrust{2: client.KeysVerified}
		f.tr.pending = map[uint64][]string{2: {"SHA256:new"}}
		m.reloadUsers()
	})
	for _, want := range []string{"role      admin", "keys      changed · /accept-key @bob, then /verify @bob"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	_, v = whoisAt(t, 200, 60, "/whois @averyveryverylongusername", nil)
	for _, want := range []string{"keys      none yet", "last post none in recent history", "channels  none in common"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
}

func TestWhoisMe(t *testing.T) {
	_, v := whoisAt(t, 200, 60, "/whois @me", nil)
	if !strings.Contains(v, "handle    @alice") || !strings.Contains(v, "(you)") {
		t.Fatalf("not me:\n%s", v)
	}
	if !strings.Contains(v, "devices   none known · /devices") || strings.Contains(v, "/devices @alice") {
		t.Fatalf("my devices hint:\n%s", v)
	}
	if strings.Contains(v, "keys      ") || strings.Contains(v, "channels  ") {
		t.Fatalf("trust or shared channels with myself:\n%s", v)
	}
}

// Names and away text come from other users: sanitized like any message.
func TestWhoisHostileText(t *testing.T) {
	m, v := whoisAt(t, 80, 24, "/whois carol", func(m *Model, f *fakeClient) {
		f.users[2].Display = "Carol\x1b]0;pwned\a\x1b[31m ‮evil"
		m.reloadUsers()
		m.presence[3] = client.Presence{State: proto.PresAway, Status: "\x1b[2Jgone\a"}
	})
	if !strings.Contains(v, "away: [2Jgone") || !strings.Contains(v, "Carol") {
		t.Fatalf("hostile text not shown sanitized:\n%s", v)
	}
	press(m, "esc")
	if m.mode != modeNormal {
		t.Fatalf("Esc left mode %v", m.mode)
	}
}

func TestWhoisFitsSmallAndLarge(t *testing.T) {
	for _, sz := range [][2]int{{40, 12}, {200, 60}, {20, 6}} {
		for _, who := range []string{"@bob", "@averyveryverylongusername", "@me"} {
			m, _ := whoisAt(t, sz[0], sz[1], "/whois "+who, nil)
			for _, k := range []string{"down", "down", "down", "down", "down", "down", "down", "down", "pgup", "end"} {
				press(m, k)
				checkView(t, m, "/whois "+who+" "+k)
			}
			press(m, "esc")
			checkView(t, m, "esc")
		}
	}
}

func TestWhoisErrors(t *testing.T) {
	m := newTestModel(t, 80, 24)
	for line, want := range map[string]string{
		"/whois @nobody":     "unknown user @nobody",
		"/whois":             "usage: /whois @user",
		"/whois @bob @carol": "usage: /whois @user",
	} {
		runInput(t, m, line)
		if !m.noticeErr || !strings.Contains(m.notice, want) || m.mode != modeNormal {
			t.Errorf("%q: notice %q (err %v) mode %v", line, m.notice, m.noticeErr, m.mode)
		}
		if strings.Contains(m.notice, "\n") {
			t.Errorf("%q: notice spans lines: %q", line, m.notice)
		}
		m.clearInput()
	}
}

// Presence is cleared while disconnected: /whois says it doesn't know
// rather than calling everyone offline.
func TestWhoisOfflineUnknownPresence(t *testing.T) {
	_, v := whoisAt(t, 200, 60, "/whois @bob", func(m *Model, f *fakeClient) {
		m.status = client.Status{State: client.Connecting}
	})
	if !strings.Contains(v, "presence  unknown (") || strings.Contains(v, "away: lunch") {
		t.Fatalf("presence while connecting:\n%s", v)
	}
	if !strings.Contains(v, "last post 1h ago in #general") {
		t.Fatalf("last post while connecting:\n%s", v)
	}
}

func TestWhoisBot(t *testing.T) {
	_, v := whoisAt(t, 200, 60, "/whois @bob", func(m *Model, f *fakeClient) {
		f.users[1].Bot = true
		m.reloadUsers()
	})
	if !strings.Contains(v, "role      bot (webhook)") {
		t.Fatalf("no bot role:\n%s", v)
	}
	for _, no := range []string{"presence  ", "keys      ", "devices   "} {
		if strings.Contains(v, no) {
			t.Errorf("bot has a %q row:\n%s", no, v)
		}
	}
}

// A server can't hide a pending key change by calling the user a bot.
func TestWhoisBotKeyChange(t *testing.T) {
	_, v := whoisAt(t, 200, 60, "/whois @bob", func(m *Model, f *fakeClient) {
		f.users[1].Bot = true
		f.tr.pending = map[uint64][]string{2: {"SHA256:new"}}
		m.reloadUsers()
	})
	if !strings.Contains(v, "keys      changed · /accept-key @bob") {
		t.Fatalf("key change hidden for a bot:\n%s", v)
	}
}
