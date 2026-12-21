package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	livehub "github.com/appmire/charging/internal/live"
	"github.com/appmire/charging/internal/store"
)

// The websocket must upgrade through the full middleware stack (the analytics
// recorder wraps the ResponseWriter) and must not get the /chargers deadline.
func TestLiveRoute_UpgradesThroughMiddleware(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := livehub.NewHub(func(_ context.Context, ids []int64) ([]store.LiveState, error) {
		out := make([]store.LiveState, 0, len(ids))
		for _, id := range ids {
			out = append(out, store.LiveState{ID: id, AvailableCount: 1})
		}
		return out, nil
	}, time.Hour, log)
	s := &server{log: log, liveHub: hub}
	srv := httptest.NewServer(s.routes("*"))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/live", nil)
	if err != nil {
		t.Fatalf("dial /live: %v", err)
	}
	defer conn.CloseNow()
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "watch", "ids": []int64{9}}); err != nil {
		t.Fatal(err)
	}
	got := make(chan map[string]any, 1)
	go func() {
		var m map[string]any
		if wsjson.Read(ctx, conn, &m) == nil {
			got <- m
		}
	}()
	for {
		hub.Tick(ctx)
		select {
		case m := <-got:
			if m["type"] != "status" {
				t.Fatalf("message = %v", m)
			}
			return
		case <-ctx.Done():
			t.Fatal("no update over /live")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestLiveOriginPatterns(t *testing.T) {
	if got := liveOriginPatterns("*"); len(got) != 1 || got[0] != "*" {
		t.Errorf(`"*" -> %v`, got)
	}
	got := liveOriginPatterns("https://charging.appmire.be, http://localhost:5173")
	if len(got) != 2 || got[0] != "charging.appmire.be" || got[1] != "localhost:5173" {
		t.Errorf("list -> %v", got)
	}
}
