package live

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/appmire/charging/internal/store"
)

// Protocol (JSON text frames):
//
//	client → server  {"type":"watch","ids":[123,456]}   replaces the watch set
//	server → client  {"type":"status","updates":[{"id":123,"available_count":1,
//	                  "status_updated_at":"…","availability_stale":false}]}
//
// Updates carry the same fields as the charger endpoints, so the client can
// patch its results in place. The server pings every pingEvery; a client that
// misses a pong, or falls sendBuffer batches behind, is disconnected and is
// expected to reconnect and refetch.

const (
	pingEvery    = 30 * time.Second
	writeTimeout = 10 * time.Second
	maxMessage   = 64 << 10 // a watch of MaxWatch ids fits comfortably
)

type inMsg struct {
	Type string  `json:"type"`
	IDs  []int64 `json:"ids"`
}

type outMsg struct {
	Type    string            `json:"type"`
	Updates []store.LiveState `json:"updates"`
}

// Handler upgrades to a websocket and serves one client. originPatterns lists
// extra allowed Origin hosts (same-origin is always allowed), e.g. a dev server.
func (h *Hub) Handler(originPatterns []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: originPatterns})
		if err != nil {
			return // Accept has written the error response
		}
		conn.SetReadLimit(maxMessage)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		c := h.Join()
		defer h.Leave(c)

		// Reader: watch messages. Any read error ends the connection.
		go func() {
			defer cancel()
			for {
				var m inMsg
				if err := wsjson.Read(ctx, conn, &m); err != nil {
					return
				}
				if m.Type == "watch" {
					h.Watch(c, m.IDs)
				}
			}
		}()

		ping := time.NewTicker(pingEvery)
		defer ping.Stop()
		for {
			select {
			case <-ctx.Done():
				conn.Close(websocket.StatusNormalClosure, "")
				return
			case batch, ok := <-c.C:
				if !ok {
					conn.Close(websocket.StatusTryAgainLater, "too slow")
					return
				}
				wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
				err := wsjson.Write(wctx, conn, outMsg{Type: "status", Updates: batch})
				wcancel()
				if err != nil {
					return
				}
			case <-ping.C:
				pctx, pcancel := context.WithTimeout(ctx, writeTimeout)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					return
				}
			}
		}
	}
}
