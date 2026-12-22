package ingest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/ocpi"
	"github.com/appmire/charging/internal/source"
	"github.com/appmire/charging/internal/store"
)

func mockSource(t *testing.T) (*store.Store, *Engine, *mockFeed, source.Source) {
	t.Helper()
	st := setup(t)
	feed := newMockFeed("test-token")
	srv := feed.server()
	t.Cleanup(srv.Close)
	cpo := store.CPO{
		ID: "mockcpo", Name: "Mock CPO", OCPIBaseURL: srv.URL + "/", OCPIVersion: "2.1.1",
		SourceType: "ocpi", PollCron: "0 4 * * *", StatusCron: "*/5 * * * *", Enabled: true,
	}
	must(t, st.UpsertCPO(context.Background(), cpo))
	return st, NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil))), feed, source.Source{CPO: cpo, Token: "test-token"}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Price passes and on-demand lookups write statuses as well, so an availability
// pass must compare with what is stored rather than with what it last saw.
func TestAvailability_CorrectsStatusWrittenByAnotherPath(t *testing.T) {
	st, eng, feed, src := mockSource(t)
	ctx := context.Background()
	feed.set([]ocpi.Location{sampleLocation("AVAILABLE")}, nil)
	must(t, eng.RunAvailability(ctx, src))
	feed.set([]ocpi.Location{sampleLocation("CHARGING")}, nil)
	must(t, eng.RunPrices(ctx, src))
	id := singleChargerID(t, st)
	if got := statusOf(t, st, id); got != "CHARGING" {
		t.Fatalf("after the price pass: %s", got)
	}
	feed.set([]ocpi.Location{sampleLocation("AVAILABLE")}, nil)
	must(t, eng.RunAvailability(ctx, src))
	if got := statusOf(t, st, id); got != "AVAILABLE" {
		t.Fatalf("feed says AVAILABLE, stored %s", got)
	}
}

// A pass without any tariffs closes nothing (more likely an outage), but the next
// good pass must still close a price that was withdrawn around it.
func TestPrices_WithdrawalClosesAfterATariffOutage(t *testing.T) {
	st, eng, feed, src := mockSource(t)
	ctx := context.Background()
	locs := []ocpi.Location{
		locWithTariff("LOC1", "EVSE1", "TAR1", "51.05432", "3.72500"),
		locWithTariff("LOC2", "EVSE2", "TAR2", "51.05500", "3.72600"),
	}
	feed.set(locs, []ocpi.Tariff{tariffWithID("TAR1", 0.45), tariffWithID("TAR2", 0.55)})
	must(t, eng.RunPrices(ctx, src))
	feed.set(locs, nil)
	must(t, eng.RunPrices(ctx, src))
	if open, _ := openAndTotalVersions(t, st, "EVSE2"); open != 1 {
		t.Fatalf("a tariff outage closed a price")
	}
	feed.set(locs, []ocpi.Tariff{tariffWithID("TAR1", 0.45)})
	must(t, eng.RunPrices(ctx, src))
	if open, _ := openAndTotalVersions(t, st, "EVSE2"); open != 0 {
		t.Fatalf("EVSE2's price was withdrawn but is still open")
	}
	if open, _ := openAndTotalVersions(t, st, "EVSE1"); open != 1 {
		t.Fatalf("EVSE1's price was closed")
	}
}

// Stored euro figures follow our own price calculation and the calendar, without
// opening a new version.
func TestRepriceOpen_CorrectsDerivedFiguresInPlace(t *testing.T) {
	st, eng, feed, src := mockSource(t)
	ctx := context.Background()
	feed.set([]ocpi.Location{sampleLocation("AVAILABLE")}, []ocpi.Tariff{sampleTariff(0.45, time.Now())})
	must(t, eng.RunPrices(ctx, src))
	id := singleChargerID(t, st)
	want := *currentPrice(t, st, id)
	if _, changed, err := eng.RepriceOpen(ctx); err != nil || changed != 0 {
		t.Fatalf("a correct price was rewritten: changed=%d err=%v", changed, err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE tariff_version SET comparable_price_eur=99, comparable_prices='{"x":1}'`); err != nil {
		t.Fatal(err)
	}
	if seen, changed, err := eng.RepriceOpen(ctx); err != nil || seen != 1 || changed != 1 {
		t.Fatalf("seen=%d changed=%d err=%v", seen, changed, err)
	}
	if got := *currentPrice(t, st, id); got != want {
		t.Errorf("price = %v, want %v", got, want)
	}
	assertCounts(t, st, 1, 1, 1)
}

// A push that could not be stored because the database was away goes back into
// the queue instead of being deleted.
func TestSpool_RequeuesWhenDatabaseIsUnavailable(t *testing.T) {
	st := setup(t)
	dir := t.TempDir()
	proc, failed, inc := filepath.Join(dir, "processing"), filepath.Join(dir, "failed"), filepath.Join(dir, "incoming")
	for _, d := range []string{proc, failed, inc} {
		must(t, os.MkdirAll(d, 0o755))
	}
	old := spoolRetryDelay
	spoolRetryDelay = time.Millisecond
	t.Cleanup(func() { spoolRetryDelay = old })

	body := `{"evses":[{"evseId":"DE*ELI*E1","operational_status":"Operational","availability_status":"Not in use"}]}`
	must(t, os.WriteFile(filepath.Join(proc, "1.json"), []byte(body), 0o644))
	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)))

	gone, cancel := context.WithCancel(context.Background())
	cancel() // every statement fails, as during a restart
	eng.processSpoolBatch(gone, proc, failed, []string{"1.json"})
	if _, err := os.Stat(filepath.Join(inc, "1.json")); err != nil {
		t.Fatalf("the push was not requeued: %v", err)
	}
	must(t, os.Rename(filepath.Join(inc, "1.json"), filepath.Join(proc, "1.json")))
	eng.processSpoolBatch(context.Background(), proc, failed, []string{"1.json"})
	for _, d := range []string{proc, failed, inc} {
		if n := dirCount(d); n != 0 {
			t.Errorf("%s holds %d files after success", filepath.Base(d), n)
		}
	}
}

// A status push for known chargers reports an unreachable database to its caller.
func TestApplyStatuses_ReportsUnavailable(t *testing.T) {
	st := setup(t)
	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	conns := []model.Connector{{EVSEUID: "E1", ConnectorID: "1", Lat: 51, Lon: 4}}
	if _, err := eng.applyTable(gone, "mob-x", conns, nil); err == nil {
		t.Error("applyTable hid the failure")
	}
}

// The run log is public (status page), so a failed pass must not store the feed
// URL, which can hold a credential.
func TestRun_StoresNoFeedURL(t *testing.T) {
	st, eng, _, src := mockSource(t)
	src.CPO.OCPIBaseURL = "http://127.0.0.1:1/reader/s3cret/"
	old := fetchRetryDelays
	fetchRetryDelays = nil
	t.Cleanup(func() { fetchRetryDelays = old })
	if err := eng.RunAvailability(context.Background(), src); err == nil {
		t.Fatal("want an error")
	}
	var stored string
	must(t, st.Pool.QueryRow(context.Background(), `SELECT error FROM ingest_run ORDER BY id DESC LIMIT 1`).Scan(&stored))
	if stored == "" || strings.Contains(stored, "s3cret") {
		t.Errorf("stored error = %q", stored)
	}
}
