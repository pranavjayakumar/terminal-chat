package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/skailama/tc/internal/proto"
	"github.com/skailama/tc/internal/sanitize"
)

// searchQuery is a parsed /search: plain terms plus the filters from:@user,
// in:#channel, has:link, before:YYYY-MM-DD and after:YYYY-MM-DD.
// before and after exclude the day they name, as in Slack.
type searchQuery struct {
	terms         []string
	from, in      string // as typed, "@" and "#" included
	link          bool
	before, after time.Time
}

// parseSearch splits s into terms and filters. A word in double quotes is
// always text ("from:@bob" searches for that text), and so is an unknown
// filter (to:@bob). A known filter given twice, or with a missing or
// malformed value, is an error. Dates are midnight in loc.
func parseSearch(s string, loc *time.Location) (searchQuery, error) {
	var q searchQuery
	seen := map[string]bool{}
	for _, w := range searchWords(s) {
		key, val, ok := strings.Cut(w.text, ":")
		if w.quoted || !ok {
			q.terms = append(q.terms, w.text)
			continue
		}
		key = strings.ToLower(key)
		if !slices.Contains([]string{"from", "in", "has", "before", "after"}, key) {
			q.terms = append(q.terms, w.text)
			continue
		}
		if seen[key] {
			return q, fmt.Errorf("%s: given twice", key)
		}
		seen[key] = true
		if val == "" {
			return q, fmt.Errorf("%s: needs a value", key)
		}
		switch key {
		case "from":
			q.from = val
		case "in":
			q.in = val
		case "has":
			if !strings.EqualFold(val, "link") {
				return q, errors.New("has: only has:link is supported")
			}
			q.link = true
		case "before", "after":
			d, err := time.ParseInLocation(time.DateOnly, val, loc)
			if err != nil {
				return q, fmt.Errorf("%s: wants a date like 2026-12-31, not %s", key, sanitize.Line(val))
			}
			if d.UnixMilli() <= 0 {
				return q, fmt.Errorf("%s: no messages are that old", key)
			}
			if key == "before" {
				q.before = d
			} else {
				q.after = d.AddDate(0, 0, 1)
			}
		}
	}
	if !q.before.IsZero() && !q.after.Before(q.before) {
		return q, errors.New("after: and before: leave no day between them (both leave out the day they name)")
	}
	return q, nil
}

type searchWord struct {
	text   string
	quoted bool
}

// searchWords splits s at spaces outside double quotes. Quotes are dropped;
// an unclosed one runs to the end.
func searchWords(s string) []searchWord {
	var out []searchWord
	var b strings.Builder
	var in, quoted bool
	flush := func() {
		if b.Len() > 0 {
			out = append(out, searchWord{b.String(), quoted})
		}
		b.Reset()
		quoted = false
	}
	for _, r := range s {
		switch {
		case r == '"':
			in, quoted = !in, true
		case unicode.IsSpace(r) && !in:
			flush()
		default:
			b.WriteRune(r)
		}
	}
	flush()
	return out
}

// searchArgs resolves q's names against what the model knows.
func (m *Model) searchArgs(q searchQuery) (proto.SearchArgs, error) {
	a := proto.SearchArgs{Q: strings.Join(q.terms, " "), Link: q.link}
	if q.from != "" {
		id, ok := m.findUser(q.from)
		for _, ag := range m.ag.byOwner {
			// An agent posts as its owner, so only the owner can be searched.
			if !ok && strings.EqualFold(ag.Handle, strings.TrimPrefix(q.from, "@")) {
				return a, fmt.Errorf("from: @%s is an agent; its messages are under from:@%s", sanitize.Line(ag.Handle), sanitize.Line(m.users[ag.Owner].Name))
			}
		}
		if !ok {
			return a, fmt.Errorf("from: no user %s", sanitize.Line(q.from))
		}
		a.From = id
	}
	if q.in != "" {
		if strings.HasPrefix(q.in, "@") {
			return a, errors.New("in: takes a #channel; DMs aren't supported")
		}
		id, ok := m.findChan(q.in)
		if !ok {
			return a, fmt.Errorf("in: no channel %s", sanitize.Line(q.in))
		}
		a.Chan = id
	}
	if !q.before.IsZero() {
		a.Before = q.before.UnixMilli()
	}
	if !q.after.IsZero() {
		a.After = q.after.UnixMilli()
	}
	if strings.TrimSpace(a.Q) == "" && !a.HasFilter() {
		if a.Chan != 0 {
			return a, errors.New("in: needs search terms or another filter")
		}
		return a, errors.New("usage: /search terms [from:@u in:#c has:link before:/after:YYYY-MM-DD]")
	}
	return a, nil
}
