package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/skailama/tc/internal/client"
	"github.com/skailama/tc/internal/proto"
	"github.com/skailama/tc/internal/sanitize"
)

// /whois @user (#216): what this client already knows about someone, in
// the list overlay. Local only: no request goes to the server.

// KeyTrustBackend is implemented by backends that can say how far this
// device trusts a user's keys (*client.Client does).
type KeyTrustBackend interface {
	KeyTrust(user uint64) client.KeyTrust
}

var _ KeyTrustBackend = (*client.Client)(nil)

// whoisScan is how many of a shared channel's newest messages /whois looks
// through for the user's last one.
const whoisScan = 200

func (m *Model) whois(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: /whois @user")
	}
	u, ok := m.findUser(args[0])
	if !ok {
		return fmt.Errorf("unknown user %s", sanitize.Line(args[0]))
	}
	m.list = listState{title: "whois " + m.atName(u), rows: m.whoisRows(u)}
	m.mode = modeList
	return nil
}

func (m *Model) whoisRows(id uint64) []string {
	u := m.users[id]
	row := func(k, v string) string { return fmt.Sprintf("%-10s%s", k, v) }
	name := sanitize.Line(u.Display)
	if name == "" {
		name = "(no display name)"
	}
	if id == m.me.ID {
		name += " (you)"
	}
	rows := []string{row("name", name), row("handle", m.atName(id))}
	var role []string
	if u.Admin {
		role = append(role, "admin")
	}
	if u.Bot {
		role = append(role, "bot (webhook)")
	}
	if u.Disabled {
		role = append(role, "disabled")
	}
	if len(role) > 0 {
		rows = append(rows, row("role", strings.Join(role, ", ")))
	}
	if !u.Bot {
		rows = append(rows, row("presence", m.whoisPresence(id)))
	}
	post, shared := m.whoisChannels(id)
	rows = append(rows, row("last post", post))
	if id != m.me.ID {
		if len(shared) == 0 {
			rows = append(rows, row("channels", "none in common"))
		} else {
			rows = append(rows, row("channels", fmt.Sprintf("%d: %s", len(shared), strings.Join(shared, ", "))))
		}
		// The bot flag is the server's word: never let it hide a key change.
		if !u.Bot || len(m.c.PendingKeys(id)) > 0 {
			if k := m.whoisKeys(id); k != "" {
				rows = append(rows, row("keys", k))
			}
		}
	}
	if !u.Bot {
		rows = append(rows, row("devices", m.whoisDevices(id)))
	}
	return rows
}

func (m *Model) whoisPresence(id uint64) string {
	// Presence is cleared while the session is down: nobody is known to
	// be offline then.
	if m.status.Stopped || m.status.State != client.Online {
		return "unknown (" + m.statusText() + ")"
	}
	p := m.presence[id]
	s := p.State
	if s == "" {
		s = proto.PresOffline
	}
	if st := sanitize.Line(p.Status); st != "" {
		s += ": " + st
	}
	return s
}

// whoisChannels returns when id last posted a top-level message in a
// channel we share (from the local cache) and the shared channels' names
// (DMs left out).
func (m *Model) whoisChannels(id uint64) (string, []string) {
	var shared []string
	var last proto.Message
	for _, v := range m.chans {
		if !v.Member || !slices.Contains(v.Members, id) {
			continue
		}
		if v.Kind != proto.ChanDM && id != m.me.ID {
			shared = append(shared, "#"+sanitize.Line(v.Name))
		}
		for _, x := range m.c.Messages(v.ID, whoisScan) {
			if x.ID != 0 && x.Author == id && !x.FromAgent() && x.Time > last.Time {
				last = x.Message
			}
		}
	}
	if last.Time == 0 {
		return "none in recent history", shared
	}
	ago := "just now"
	if d := m.now().Sub(time.UnixMilli(last.Time)); d >= time.Minute {
		ago = agoText(d) + " ago"
	}
	return ago + " in " + sanitize.Line(m.chanTitle(last.Chan)), shared
}

// whoisKeys is the trust-store state of id's SSH keys ("" if the backend
// can't tell).
func (m *Model) whoisKeys(id uint64) string {
	n := m.atName(id)
	if len(m.c.PendingKeys(id)) > 0 {
		return "changed · /accept-key " + n + ", then /verify " + n
	}
	kb, ok := m.c.(KeyTrustBackend)
	if !ok {
		return ""
	}
	switch kb.KeyTrust(id) {
	case client.KeysVerified:
		return "verified"
	case client.KeysFirstUse:
		return "not verified · /verify " + n
	}
	return "none yet"
}

// whoisDevices counts id's active devices from the local cache, and those
// /devices calls unverified (not signed by a key pinned here); /devices
// refreshes and lists them.
func (m *Model) whoisDevices(id uint64) string {
	hint := " · /devices " + m.atName(id)
	if id == m.me.ID {
		hint = " · /devices"
	}
	var n, unverified int
	for _, d := range m.c.Devices(id) {
		if d.Revoked || d.Former {
			continue
		}
		n++
		if !d.Verified {
			unverified++
		}
	}
	if n == 0 {
		return "none known" + hint
	}
	s := fmt.Sprintf("%d active", n)
	if unverified > 0 {
		s += fmt.Sprintf(", %d unverified", unverified)
	}
	return s + hint
}
