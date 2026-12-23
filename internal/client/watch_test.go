package client

import (
	"context"
	"testing"
	"time"

	"github.com/skailama/tc/internal/screen"
)

// A picture the viewer can see is already counted in WatchStats. The
// receive side holds v.mu throughout, which is what a WatchStats call
// racing the decoder looks like.
func TestWatchStatsCountVisiblePicture(t *testing.T) {
	c := &Client{updates: make(chan Update, 1)}
	v := newPaneView(1, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.decodeLoop(ctx, v)

	var enc screen.Encoder
	upd, _, err := enc.Encode(screen.Parse("$ make\r\nstep 1 of 5\r\n", 80, 24), "pane", true)
	if err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.in <- decItem{upd: upd}
	deadline := time.Now().Add(5 * time.Second)
	for {
		v.dmu.Lock()
		ver := v.ver
		v.dmu.Unlock()
		if ver == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("update never applied")
		}
		time.Sleep(time.Millisecond)
	}
	if st := v.statsLocked(); st.Applied != 1 || st.BadUpdate != 0 {
		t.Fatalf("picture visible but stats %+v", st)
	}

	v.in <- decItem{upd: []byte{0xff}}
	for {
		if st := v.statsLocked(); st.BadUpdate == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bad update never counted")
		}
		time.Sleep(time.Millisecond)
	}
}
