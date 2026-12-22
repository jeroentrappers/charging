// Package live pushes charger availability changes to open browsers over a
// websocket, so a results list or map stays current without reloading.
//
// Statuses are written by two processes (the ingest scheduler's polls and the
// API's push spool), so the hub doesn't listen for writes. It polls instead:
// every interval it reads the current state of every charger some client is
// watching, with the same freshness rule as the REST endpoints, and sends each
// client only the chargers of its own that changed. That also catches a
// charger going stale, which no write announces. The cost scales with the
// number of distinct watched chargers, not with the write rate.
package live

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/appmire/charging/internal/store"
)

// Source reads the current state of the given chargers.
type Source func(ctx context.Context, ids []int64) ([]store.LiveState, error)

const (
	// MaxWatch caps the chargers one client may watch. The Find page watches
	// every member of the grouped results it shows: 50 rows, several hundred
	// chargers in a dense city.
	MaxWatch = 1000
	// maxTotalWatch caps the distinct chargers polled per tick.
	maxTotalWatch = 50000
	// queryChunk bounds the ids per query.
	queryChunk = 5000
	// sendBuffer is how many pending update batches a slow client may queue
	// before it is dropped (it reconnects and refetches).
	sendBuffer = 8
)

// Hub tracks clients and what they watch, and fans out changes.
type Hub struct {
	src      Source
	interval time.Duration
	log      *slog.Logger

	mu      sync.Mutex
	clients map[*Client]struct{}
	refs    map[int64]int             // watched id -> number of clients watching it
	last    map[int64]store.LiveState // last state seen per watched id
}

// Client is one connection's subscription. Updates arrive on C; the hub
// closes it if the client falls too far behind.
type Client struct {
	C       chan []store.LiveState
	ids     map[int64]struct{}
	dropped bool
}

func NewHub(src Source, interval time.Duration, log *slog.Logger) *Hub {
	return &Hub{
		src: src, interval: interval, log: log,
		clients: map[*Client]struct{}{},
		refs:    map[int64]int{},
		last:    map[int64]store.LiveState{},
	}
}

// Join registers a client with an empty watch set.
func (h *Hub) Join() *Client {
	c := &Client{C: make(chan []store.LiveState, sendBuffer), ids: map[int64]struct{}{}}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

// Leave unregisters a client.
func (h *Hub) Leave(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	h.setWatchLocked(c, nil)
	delete(h.clients, c)
	if !c.dropped {
		close(c.C)
	}
}

// Watch replaces the client's watch set (capped at MaxWatch). States the hub
// already holds for newly watched chargers are sent at once, so a client never
// misses a change that was broadcast before it subscribed.
func (h *Hub) Watch(c *Client, ids []int64) {
	if len(ids) > MaxWatch {
		ids = ids[:MaxWatch]
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	added := h.setWatchLocked(c, ids)
	var known []store.LiveState
	for _, id := range added {
		if l, ok := h.last[id]; ok {
			known = append(known, l)
		}
	}
	if len(known) > 0 {
		h.sendLocked(c, known)
	}
}

// setWatchLocked swaps c's watch set and maintains refs; returns the ids added.
func (h *Hub) setWatchLocked(c *Client, ids []int64) []int64 {
	next := make(map[int64]struct{}, len(ids))
	var added []int64
	for _, id := range ids {
		if _, dup := next[id]; dup {
			continue
		}
		next[id] = struct{}{}
		if _, had := c.ids[id]; !had {
			added = append(added, id)
			h.refs[id]++
		}
	}
	for id := range c.ids {
		if _, keep := next[id]; keep {
			continue
		}
		if h.refs[id]--; h.refs[id] <= 0 {
			delete(h.refs, id)
			delete(h.last, id)
		}
	}
	c.ids = next
	return added
}

// sendLocked queues a batch for c, dropping c if its buffer is full.
func (h *Hub) sendLocked(c *Client, batch []store.LiveState) {
	if c.dropped {
		return
	}
	select {
	case c.C <- batch:
	default:
		c.dropped = true
		close(c.C)
	}
}

// Stats reports connected clients and distinct watched chargers.
func (h *Hub) Stats() (clients, watched int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients), len(h.refs)
}

// Run polls until ctx ends.
func (h *Hub) Run(ctx context.Context) {
	t := time.NewTicker(h.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.Tick(ctx)
		}
	}
}

// Tick reads every watched charger once and sends each client its changes.
func (h *Hub) Tick(ctx context.Context) {
	h.mu.Lock()
	ids := make([]int64, 0, len(h.refs))
	for id := range h.refs {
		if len(ids) == maxTotalWatch {
			break
		}
		ids = append(ids, id)
	}
	h.mu.Unlock()
	if len(ids) == 0 {
		return
	}

	var states []store.LiveState
	for i := 0; i < len(ids); i += queryChunk {
		j := min(i+queryChunk, len(ids))
		qctx, cancel := context.WithTimeout(ctx, h.interval)
		part, err := h.src(qctx, ids[i:j])
		cancel()
		if err != nil {
			h.log.Warn("live: read states", "ids", j-i, "err", err)
			return
		}
		states = append(states, part...)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	changed := map[int64]store.LiveState{}
	for _, l := range states {
		if _, watched := h.refs[l.ID]; !watched {
			continue // unwatched while we were reading
		}
		if prev, ok := h.last[l.ID]; ok && sameState(prev, l) {
			continue
		}
		h.last[l.ID] = l
		changed[l.ID] = l
	}
	if len(changed) == 0 {
		return
	}
	for c := range h.clients {
		var batch []store.LiveState
		for id := range c.ids {
			if l, ok := changed[id]; ok {
				batch = append(batch, l)
			}
		}
		if len(batch) > 0 {
			h.sendLocked(c, batch)
		}
	}
}

func sameState(a, b store.LiveState) bool {
	if a.AvailableCount != b.AvailableCount || a.Stale != b.Stale {
		return false
	}
	if (a.UpdatedAt == nil) != (b.UpdatedAt == nil) {
		return false
	}
	return a.UpdatedAt == nil || a.UpdatedAt.Equal(*b.UpdatedAt)
}
