package proto

import "strings"

// CapSearchFilters is advertised in WELCOME when `search` takes the filters
// from, before, after and link, and runs with an empty q when one of them is
// set (PROTOCOL.md §5).
const CapSearchFilters = "search_filters"

// HasLink is search's `link` filter: the body holds "http://" or "https://",
// case-insensitively for ASCII only, as SQLite's LIKE matches it on the
// server (strings.EqualFold would also fold ſ to s).
func HasLink(body string) bool {
	b := []byte(body)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	s := string(b)
	return strings.Contains(s, "http://") || strings.Contains(s, "https://")
}

// Filtered reports whether m passes a's filters other than q and chan.
func (a SearchArgs) Filtered(m Message) bool {
	return (a.From == 0 || m.Author == a.From) &&
		(a.Before == 0 || m.Time < a.Before) &&
		(a.After == 0 || m.Time >= a.After) &&
		(!a.Link || HasLink(m.Body))
}

// HasFilter reports whether a sets a filter that lets q be empty.
func (a SearchArgs) HasFilter() bool {
	return a.From != 0 || a.Before != 0 || a.After != 0 || a.Link
}
