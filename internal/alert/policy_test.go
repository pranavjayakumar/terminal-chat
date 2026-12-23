package alert

import (
	"testing"

	"github.com/skailama/tc/internal/client"
	"github.com/skailama/tc/internal/proto"
)

type cache struct {
	chans   map[uint64][]client.Message
	threads map[uint64][]client.Message
	limit   int
}

func (c *cache) Messages(ch uint64, limit int) []client.Message {
	c.limit = limit
	return c.chans[ch]
}
func (c *cache) Thread(root uint64) []client.Message { return c.threads[root] }

func TestCurrentIn(t *testing.T) {
	msg := func(id, ch, th uint64, body string) client.Message {
		return client.Message{Message: proto.Message{ID: id, Chan: ch, Thread: th, Body: body}}
	}
	c := &cache{
		chans:   map[uint64][]client.Message{10: {msg(0, 10, 0, "unsent"), msg(1, 10, 0, "edited")}},
		threads: map[uint64][]client.Message{1: {msg(2, 10, 1, "reply edited")}},
	}
	if got, ok := CurrentIn(c, proto.Message{ID: 1, Chan: 10, Body: "old"}); !ok || got.Body != "edited" {
		t.Errorf("channel message = %q, %v", got.Body, ok)
	}
	if c.limit != currentPage {
		t.Errorf("read %d messages, want the UI's page of %d", c.limit, currentPage)
	}
	if got, ok := CurrentIn(c, proto.Message{ID: 2, Chan: 10, Thread: 1}); !ok || got.Body != "reply edited" {
		t.Errorf("reply = %q, %v", got.Body, ok)
	}
	// A reply is looked up in its thread only, and an unsent message (ID 0)
	// never matches.
	for _, x := range []proto.Message{{ID: 1, Chan: 10, Thread: 7}, {ID: 3, Chan: 10}, {Chan: 10}} {
		if got, ok := CurrentIn(c, x); ok {
			t.Errorf("CurrentIn(%+v) = %+v, want gone", x, got)
		}
	}
}
