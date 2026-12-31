package tui

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/skailama/tc/internal/proto"
)

func TestParseSearch(t *testing.T) {
	loc := time.FixedZone("x", -5*3600)
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, loc) }
	for _, tc := range []struct {
		in   string
		want searchQuery
		err  string
	}{
		{in: "deploy plan", want: searchQuery{terms: []string{"deploy", "plan"}}},
		{in: "from:@bob deploy", want: searchQuery{terms: []string{"deploy"}, from: "@bob"}},
		{in: "FROM:bob In:#ops", want: searchQuery{from: "bob", in: "#ops"}},
		{in: "from:@a from:@b", err: "from: given twice"},
		{in: "has:link", want: searchQuery{link: true}},
		{in: "has:LINK x", want: searchQuery{terms: []string{"x"}, link: true}},
		{in: "has:pie", err: "only has:link"},
		{in: "has:", err: "has: needs a value"},
		{in: `"has:pie"`, want: searchQuery{terms: []string{"has:pie"}}},
		{in: "after:2026-12-01 before:2026-12-03", want: searchQuery{after: day(2026, 12, 2), before: day(2026, 12, 3)}},
		{in: "after:2026-12-01 before:2026-12-02", err: "no day between"},
		{in: "after:2026-12-05 before:2026-12-01", err: "no day between"},
		{in: "to:@bob re:x", want: searchQuery{terms: []string{"to:@bob", "re:x"}}},
		{in: "http://x.example", want: searchQuery{terms: []string{"http://x.example"}}},
		{in: "before:2026-12-24", want: searchQuery{before: day(2026, 12, 24)}},
		{in: "after:2026-12-31", want: searchQuery{after: day(2027, 1, 1)}},
		{in: `"from:@bob" says`, want: searchQuery{terms: []string{"from:@bob", "says"}}},
		{in: `"deploy plan" now`, want: searchQuery{terms: []string{"deploy plan", "now"}}},
		{in: `x "unclosed from:@bob`, want: searchQuery{terms: []string{"x", "unclosed from:@bob"}}},
		{in: `""`, want: searchQuery{}},
		{in: "  ", want: searchQuery{}},
		{in: "before:2026-13-01", err: "before: wants a date"},
		{in: "after:yesterday", err: "after: wants a date"},
		{in: "before:2026-2-1", err: "before: wants a date"},
		{in: "after:2026-02-30", err: "after: wants a date"},
		{in: "from:", err: "from: needs a value"},
		{in: "in: deploy", err: "in: needs a value"},
		{in: "before:1969-12-31", err: "no messages are that old"},
		{in: "after:1969-12-31", err: "no messages are that old"},
	} {
		got, err := parseSearch(tc.in, loc)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: err %v, want %q", tc.in, err, tc.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: got %+v %v, want %+v", tc.in, got, err, tc.want)
		}
	}
}

func TestSearchCommandFilters(t *testing.T) {
	m, f := newTestModelFake(t, 80, 24)
	loc := m.now().Location()
	after := time.Date(2026, 12, 2, 0, 0, 0, 0, loc).UnixMilli()
	before := time.Date(2026, 12, 24, 0, 0, 0, 0, loc).UnixMilli()
	for _, tc := range []struct {
		in   string
		want proto.SearchArgs
	}{
		{"/search from:@bob in:#backend has:link deploy", proto.SearchArgs{Q: "deploy", From: 2, Chan: 11, Link: true}},
		{"/search from:@me after:2026-12-01 before:2026-12-24", proto.SearchArgs{From: 1, After: after, Before: before}},
		{`/search "in:#nowhere"`, proto.SearchArgs{Q: "in:#nowhere"}},
	} {
		f.mu.Lock()
		f.searched = nil
		f.mu.Unlock()
		m.input.SetValue(tc.in)
		run(m, m.submit())
		f.mu.Lock()
		got := f.searched
		f.mu.Unlock()
		if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
			t.Errorf("%s: searched %+v, want %+v", tc.in, got, tc.want)
		}
		if m.mode != modeSearch {
			t.Errorf("%s: mode %v", tc.in, m.mode)
		}
		m.mode = modeNormal
	}
	for _, in := range []string{"/search from:@nobody x", "/search in:#nowhere x", "/search in:#backend", "/search in:@bob x", "/search", "/search before:soon"} {
		m.input.SetValue(in)
		run(m, m.submit())
		if m.input.Value() != in || !m.noticeErr || m.mode == modeSearch {
			t.Errorf("%s: input %q, notice %q, mode %v (want it kept, with an error)", in, m.input.Value(), m.notice, m.mode)
		}
		m.input.SetValue("")
	}
}

// An agent posts as its owner, so from:@agent names the owner instead of
// failing as an unknown user.
func TestSearchFromAgent(t *testing.T) {
	f := agentFake()
	m := New(context.Background(), f, Options{Out: &syncBuf{}, Notifier: &fakeNotifier{}, styles: testStyles(true)})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.SetValue("/search from:@juno")
	run(m, m.submit())
	if !m.noticeErr || !strings.Contains(m.notice, "from:@bob") {
		t.Errorf("notice %q", m.notice)
	}
}
