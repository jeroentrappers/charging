package live

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/appmire/charging/internal/store"
)

// fakeSource serves states from a map the test mutates.
type fakeSource struct {
	mu     sync.Mutex
	states map[int64]store.LiveState
	reads  [][]int64
}

func (f *fakeSource) set(id int64, avail int, stale bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := time.Date(2026, 12, 21, 12, 0, avail, 0, time.UTC)
	f.states[id] = store.LiveState{ID: id, AvailableCount: avail, UpdatedAt: &t, Stale: stale}
}

func (f *fakeSource) read(_ context.Context, ids []int64) ([]store.LiveState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, append([]int64(nil), ids...))
	var out []store.LiveState
	for _, id := range ids {
		if l, ok := f.states[id]; ok {
			out = append(out, l)
		}
	}
	return out, nil
}

func newTestHub() (*Hub, *fakeSource) {
	f := &fakeSource{states: map[int64]store.LiveState{}}
	return NewHub(f.read, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil))), f
}

// drain returns the ids in all batches queued for c, without blocking.
func drain(c *Client) map[int64]store.LiveState {
	got := map[int64]store.LiveState{}
	for {
		select {
		case b, ok := <-c.C:
			if !ok {
				return got
			}
			for _, l := range b {
				got[l.ID] = l
			}
		default:
			return got
		}
	}
}

func TestHub_SendsOnlyChangesToWatchers(t *testing.T) {
	ctx := context.Background()
	h, f := newTestHub()
	f.set(1, 1, false)
	f.set(2, 0, false)
	f.set(3, 2, false)

	a, b := h.Join(), h.Join()
	h.Watch(a, []int64{1, 2})
	h.Watch(b, []int64{2, 3})

	h.Tick(ctx) // first sight of every watched charger
	if got := drain(a); len(got) != 2 || got[1].AvailableCount != 1 {
		t.Fatalf("a first tick = %v; want ids 1,2", got)
	}
	if got := drain(b); len(got) != 2 {
		t.Fatalf("b first tick = %v; want ids 2,3", got)
	}

	h.Tick(ctx) // nothing changed
	if got := drain(a); len(got) != 0 {
		t.Fatalf("unchanged tick sent %v", got)
	}

	f.set(2, 1, false) // shared charger frees up
	f.set(3, 2, true)  // b's charger goes stale without a new reading
	h.Tick(ctx)
	if got := drain(a); len(got) != 1 || got[2].AvailableCount != 1 {
		t.Fatalf("a after change = %v; want only id 2 free", got)
	}
	if got := drain(b); len(got) != 2 || !got[3].Stale {
		t.Fatalf("b after change = %v; want 2 and stale 3", got)
	}

	if c, w := h.Stats(); c != 2 || w != 3 {
		t.Fatalf("stats = %d clients / %d watched; want 2 / 3", c, w)
	}
}

func TestHub_LateWatcherGetsKnownStateAndUnwatchStopsReads(t *testing.T) {
	ctx := context.Background()
	h, f := newTestHub()
	f.set(7, 3, false)
	a := h.Join()
	h.Watch(a, []int64{7})
	h.Tick(ctx)
	drain(a)

	// A client that subscribes after the broadcast still gets the state.
	b := h.Join()
	h.Watch(b, []int64{7, 7}) // duplicates are ignored
	if got := drain(b); len(got) != 1 || got[7].AvailableCount != 3 {
		t.Fatalf("late watcher got %v; want the known state of 7", got)
	}

	// Once nobody watches it, it is no longer read.
	h.Watch(a, nil)
	h.Leave(b)
	f.reads = nil
	h.Tick(ctx)
	if len(f.reads) != 0 {
		t.Fatalf("read %v with nothing watched", f.reads)
	}
	if _, w := h.Stats(); w != 0 {
		t.Fatalf("watched = %d; want 0", w)
	}
}

func TestHub_DropsSlowClient(t *testing.T) {
	ctx := context.Background()
	h, f := newTestHub()
	c := h.Join()
	h.Watch(c, []int64{1})
	for i := 0; i <= sendBuffer; i++ { // one more change than the buffer holds
		f.set(1, i, false)
		h.Tick(ctx)
	}
	n := 0
	for range c.C { // closed after the buffered batches
		n++
	}
	if n != sendBuffer {
		t.Fatalf("got %d batches before the drop; want %d", n, sendBuffer)
	}
	h.Leave(c) // must not panic on the already-closed channel
}

func TestHub_WatchCapped(t *testing.T) {
	h, _ := newTestHub()
	c := h.Join()
	ids := make([]int64, MaxWatch+50)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	h.Watch(c, ids)
	if _, w := h.Stats(); w != MaxWatch {
		t.Fatalf("watched = %d; want cap %d", w, MaxWatch)
	}
}

func TestHandler_EndToEnd(t *testing.T) {
	h, f := newTestHub()
	f.set(42, 1, false)
	srv := httptest.NewServer(h.Handler(nil))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := wsjson.Write(ctx, conn, inMsg{Type: "watch", IDs: []int64{42}}); err != nil {
		t.Fatal(err)
	}
	// Tick until the server has registered the watch and sent the state.
	got := make(chan outMsg, 1)
	go func() {
		var m outMsg
		if wsjson.Read(ctx, conn, &m) == nil {
			got <- m
		}
	}()
	for {
		h.Tick(ctx)
		select {
		case m := <-got:
			if m.Type != "status" || len(m.Updates) != 1 || m.Updates[0].ID != 42 || m.Updates[0].AvailableCount != 1 {
				t.Fatalf("message = %+v; want status for 42", m)
			}
			return
		case <-ctx.Done():
			t.Fatal("no status message received")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestHandler_RejectsForeignOrigin(t *testing.T) {
	h, _ := newTestHub()
	srv := httptest.NewServer(h.Handler([]string{"app.example"}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{
		HTTPHeader: map[string][]string{"Origin": {"https://evil.example"}},
	})
	if err == nil {
		t.Fatal("foreign origin was accepted")
	}
	if resp != nil && resp.StatusCode != 403 {
		t.Fatalf("status = %d; want 403", resp.StatusCode)
	}
}
