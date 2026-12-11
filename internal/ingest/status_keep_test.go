package ingest

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/store"
)

// TestUpsertConnectorKeepsStatusWhenFeedHasNone: Monta's daily location pass
// carries no status; it must not wipe the status the crawl wrote, nor make it
// look fresh. A real status from a feed still replaces it.
func TestUpsertConnectorKeepsStatusWhenFeedHasNone(t *testing.T) {
	st := setup(t)
	ctx := context.Background()
	if err := st.UpsertCPO(ctx, store.CPO{ID: "keep", Name: "Keep", OCPIBaseURL: "https://example.invalid", SourceType: "monta", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	conn := model.Connector{CPOID: "keep", EVSEUID: "BE*MON*E1", ConnectorID: "1", Lat: 51.05, Lon: 3.72}

	// First sight without a status: a row exists, empty.
	id, err := eng.upsertConnector(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if got := statusOf(t, st, id); got != "" {
		t.Fatalf("new charger status = %q, want empty", got)
	}
	// The crawl writes a status; age it.
	if err := st.UpsertStatus(ctx, id, "CHARGING", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE charger_status SET updated_at = now() - interval '3 hours' WHERE charger_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	// The next location pass, still without a status, keeps it and its age.
	if _, err := eng.upsertConnector(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(t, st, id); got != "CHARGING" {
		t.Fatalf("status after a status-less pass = %q, want CHARGING kept", got)
	}
	var fresh bool
	if err := st.Pool.QueryRow(ctx, `SELECT updated_at > now() - interval '1 hour' FROM charger_status WHERE charger_id=$1`, id).Scan(&fresh); err != nil {
		t.Fatal(err)
	}
	if fresh {
		t.Fatal("a status-less pass made the kept status look fresh")
	}
	// A feed status still wins.
	conn.EVSEStatus = "AVAILABLE"
	if _, err := eng.upsertConnector(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(t, st, id); got != "AVAILABLE" {
		t.Fatalf("status = %q, want AVAILABLE", got)
	}
}

func statusOf(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	var s string
	if err := st.Pool.QueryRow(context.Background(), `SELECT status FROM charger_status WHERE charger_id=$1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}
