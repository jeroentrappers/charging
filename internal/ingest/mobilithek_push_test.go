package ingest

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/appmire/charging/internal/datex"
	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/store"
)

func TestMobilithekCPOID(t *testing.T) {
	cases := []struct{ nid, country, want string }{
		{"DE-NAP-GPJOULECONNECT", "DE", "mob-gpjouleconnect"},
		{"DE-NAP-AUDI", "DE", "mob-audi"},
		{"NAP-FOO", "DE", "mob-foo"},
		{"", "DE", "mobilithek"},
	}
	for _, c := range cases {
		if got := mobilithekCPOID(datex.AFIRCreator{Country: c.country, NationalIdentifier: c.nid}); got != c.want {
			t.Errorf("mobilithekCPOID(%q)=%q want %q", c.nid, got, c.want)
		}
	}
}

// A compact but structurally-real GP JOULE table push (one AC Type 2 @11 kW,
// ad-hoc €0.55/kWh) and a matching status push (blocked).
const mobTablePush = `{"payload":{"profileNameG":"AFIR Energy Infrastructure",
"aegiEnergyInfrastructureTablePublication":{"publicationCreator":{"country":"DE","nationalIdentifier":"DE-NAP-GPJOULECONNECT"},
"energyInfrastructureTable":[{"idG":"t1","tableName":"GP JOULE CONNECT","energyInfrastructureSite":[
{"idG":"site-1","locationReference":{"locAreaLocation":{"coordinatesForDisplay":{"latitude":54.586,"longitude":8.99},
"locLocationExtensionG":{"FacilityLocation":{"address":{"postcode":"25821","city":{"values":[{"lang":"en","value":"Struckum"}]},
"addressLine":[{"type":{"value":"street"},"text":{"values":[{"value":"Kennedy Weg 4"}]}}]}}}}},
"operator":{"afacAnOrganisation":{"name":{"values":[{"value":"GP JOULE CONNECT"}]}}},
"energyInfrastructureStation":[{"idG":"st-1","totalMaximumPower":11000,"refillPoint":[{"aegiElectricChargingPoint":{"idG":"cp-1",
"currentType":{"value":"ac"},"connector":[{"connectorType":{"value":"iec62196T2"},"maxPowerAtSocket":11000}],
"electricEnergy":[{"energyRate":[{"idG":"rate-1","ratePolicy":{"value":"adHoc"},"applicableCurrency":["EUR"],
"energyPrice":[{"priceType":{"value":"pricePerKWh"},"value":0.55}]}]}]}}]}]}]}]}}}`

const mobStatusPush = `{"payload":{"aegiEnergyInfrastructureStatusPublication":{"publicationCreator":{"country":"DE","nationalIdentifier":"DE-NAP-GPJOULECONNECT"},
"energyInfrastructureSiteStatus":[{"reference":{"idG":"site-1"},"energyInfrastructureStationStatus":[{"reference":{"idG":"st-1"},
"refillPointStatus":[{"aegiElectricChargingPointStatus":{"reference":{"idG":"cp-1"},"status":{"value":"blocked"}}}]}]}]}}}`

const mobStatusPushAvailable = `{"payload":{"aegiEnergyInfrastructureStatusPublication":{"publicationCreator":{"country":"DE","nationalIdentifier":"DE-NAP-GPJOULECONNECT"},
"energyInfrastructureSiteStatus":[{"reference":{"idG":"site-1"},"energyInfrastructureStationStatus":[{"reference":{"idG":"st-1"},
"refillPointStatus":[{"aegiElectricChargingPointStatus":{"reference":{"idG":"cp-1"},"status":{"value":"available"}}}]}]}]}}}`

// A delta status feed only pushes the chargers that changed. A charger whose own
// status hasn't changed within the stale window must still read as fresh while
// its source pushed recently (the per-source heartbeat), and go stale once the
// source itself falls quiet.
func TestMobilithekPush_SourceHeartbeatKeepsDeltaFedChargerFresh(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatalf("table ingest: %v", err)
	}
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobStatusPushAvailable)); err != nil {
		t.Fatalf("status ingest: %v", err)
	}

	// Age this charger's own reading past a 15-min window, but the source pushed
	// just now (the available status push bumped last_push_at).
	if _, err := st.Pool.Exec(ctx, `UPDATE charger_status SET updated_at = now() - interval '20 min'`); err != nil {
		t.Fatalf("age status: %v", err)
	}

	q := store.NearbyQuery{Lat: 54.586, Lon: 8.99, RadiusM: 2000, Limit: 5, IncludePrivate: true, StaleAfter: 15 * time.Minute}
	res, err := st.CheapestNearby(ctx, q)
	if err != nil || len(res) != 1 {
		t.Fatalf("nearby = %d (%v); want 1", len(res), err)
	}
	if res[0].Stale {
		t.Errorf("charger marked stale despite a recent source push (heartbeat should keep it fresh)")
	}
	// OnlyAvail must still return it (available + fresh-via-heartbeat).
	q.OnlyAvail = true
	if res, err = st.CheapestNearby(ctx, q); err != nil || len(res) != 1 {
		t.Fatalf("available-only nearby = %d (%v); want 1 (heartbeat keeps it visible)", len(res), err)
	}

	// Now the source itself falls quiet → genuinely stale.
	if _, err := st.Pool.Exec(ctx, `UPDATE cpo SET last_push_at = now() - interval '20 min' WHERE id='mob-gpjouleconnect'`); err != nil {
		t.Fatalf("age push heartbeat: %v", err)
	}
	q.OnlyAvail = false
	res, err = st.CheapestNearby(ctx, q)
	if err != nil || len(res) != 1 {
		t.Fatalf("nearby = %d (%v); want 1", len(res), err)
	}
	if !res[0].Stale {
		t.Errorf("charger not stale after both its reading and its source went quiet")
	}
}

func TestIngestMobilithekPush_TableThenStatus(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	// --- table push: locations + ad-hoc price ---
	kind, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush))
	if err != nil || kind != "table" {
		t.Fatalf("table ingest: kind=%q err=%v", kind, err)
	}
	// CPO row auto-created with the right country (so attribution/export works).
	cpo, found, err := st.GetCPO(ctx, "mob-gpjouleconnect")
	if err != nil || !found {
		t.Fatalf("cpo not seeded: found=%v err=%v", found, err)
	}
	if cpo.Country != "DE" || cpo.SourceType != "mobilithek" {
		t.Errorf("cpo = %+v; want country DE, source_type mobilithek", cpo)
	}
	// The connector exists and is priced.
	conns, err := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "cp-1")
	if err != nil || len(conns) != 1 {
		t.Fatalf("ChargersForEVSE = %d (%v); want 1", len(conns), err)
	}
	res, err := st.CheapestNearby(ctx, store.NearbyQuery{Lat: 54.586, Lon: 8.99, RadiusM: 2000, Limit: 5, IncludePrivate: true})
	if err != nil || len(res) == 0 {
		t.Fatalf("nearby = %d (%v); want >=1", len(res), err)
	}
	c := res[0]
	if c.PriceEUR == nil {
		t.Errorf("charger not priced (PriceEUR nil)")
	}
	if c.PlugType != "IEC_62196_T2" || c.PowerKW != 11 || c.CurrentType != "AC" {
		t.Errorf("charger = plug %q power %.1f current %q; want IEC_62196_T2/11/AC", c.PlugType, c.PowerKW, c.CurrentType)
	}

	// --- status push: blocked -> OUTOFORDER on the same refill point ---
	kind, n, err := e.IngestMobilithekPush(ctx, []byte(mobStatusPush))
	if err != nil || kind != "status" || n != 1 {
		t.Fatalf("status ingest: kind=%q n=%d err=%v", kind, n, err)
	}
	var got string
	if err := st.Pool.QueryRow(ctx, `SELECT status FROM charger_status WHERE charger_id=$1`, conns[0].ID).Scan(&got); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if got != "OUTOFORDER" {
		t.Errorf("status = %q; want OUTOFORDER (blocked)", got)
	}

	// A synthetic test packet ingests nothing.
	if k, _, _ := e.IngestMobilithekPush(ctx, []byte(`{"payload":[{"commonGenericPublication":{}}]}`)); k != "" {
		t.Errorf("synthetic test packet kind=%q; want empty", k)
	}
}

// TestMobilithekBatchCoalesces verifies the storm fix: a batch of many status
// pushes for the same refill point collapses to the LATEST state (folded in
// arrival order), applied in one coalesced pass.
func TestMobilithekBatchCoalesces(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatalf("seed table: %v", err)
	}
	conns, err := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "cp-1")
	if err != nil || len(conns) != 1 {
		t.Fatalf("ChargersForEVSE = %d (%v)", len(conns), err)
	}
	id := conns[0].ID
	readStatus := func() string {
		var s string
		if err := st.Pool.QueryRow(ctx, `SELECT status FROM charger_status WHERE charger_id=$1`, id).Scan(&s); err != nil {
			t.Fatalf("read status: %v", err)
		}
		return s
	}

	// A storm ending on 'available' → final AVAILABLE (last push wins).
	up := func() {
		_, _ = e.IngestMobilithekBatch(ctx, [][]byte{[]byte(mobStatusPush), []byte(mobStatusPushAvailable)})
	}
	up()
	if got := readStatus(); got != "AVAILABLE" {
		t.Errorf("after [blocked, available] status=%q, want AVAILABLE", got)
	}

	// Reverse order → final OUTOFORDER: proves it folds in arrival order, not
	// arbitrary map order.
	_, _ = e.IngestMobilithekBatch(ctx, [][]byte{[]byte(mobStatusPushAvailable), []byte(mobStatusPush)})
	if got := readStatus(); got != "OUTOFORDER" {
		t.Errorf("after [available, blocked] status=%q, want OUTOFORDER", got)
	}
}

// TestStaticPullRetiresAbsent: a pulled static table is the publisher's whole
// listing, so a charger missing from it is retired; a pushed table may be a
// delta and retires nothing.
func TestStaticPullRetiresAbsent(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertCharger(ctx, model.Connector{CPOID: "mob-gpjouleconnect", EVSEUID: "gone-1", ConnectorID: "1", Lat: 54.58, Lon: 8.99}); err != nil {
		t.Fatal(err)
	}
	// A pushed table leaves the absent charger alone.
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "gone-1"); len(got) != 1 {
		t.Fatalf("pushed table retired gone-1 (%d rows left)", len(got))
	}
	// Recently pushed, it survives the pulled table (pushes can run ahead).
	if _, _, err := e.ingestStaticTable(ctx, "mob-gpjouleconnect", []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "gone-1"); len(got) != 1 {
		t.Fatalf("recently pushed gone-1 retired by pull")
	}
	// Unseen for longer, the pulled table retires it and keeps the listed one.
	if _, err := st.Pool.Exec(ctx, `UPDATE charger SET last_seen_at = now() - interval '4 days' WHERE evse_uid = 'gone-1'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.ingestStaticTable(ctx, "mob-gpjouleconnect", []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "gone-1"); len(got) != 0 {
		t.Errorf("gone-1 still active after pull")
	}
	if got, _ := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "cp-1"); len(got) != 1 {
		t.Errorf("cp-1 retired by pull")
	}
	// A retired charger named in a pushed table is revived and priced again.
	for _, q := range []string{
		`UPDATE charger SET retired = true, retired_at = now() WHERE evse_uid = 'cp-1'`,
		`UPDATE tariff_version SET observed_to = now() WHERE observed_to IS NULL AND charger_id IN (SELECT id FROM charger WHERE evse_uid = 'cp-1')`,
	} {
		if _, err := st.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	got, _ := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "cp-1")
	if len(got) != 1 {
		t.Fatalf("cp-1 not revived by a pushed table")
	}
	if _, found, err := st.CurrentTariffHash(ctx, got[0].ID); err != nil || !found {
		t.Errorf("revived cp-1 has no open price (found=%v err=%v)", found, err)
	}
	// A table pulled under another source's id retires nothing there.
	if err := st.SeedCPO(ctx, store.CPO{ID: "mob-other", Name: "Other", OCPIBaseURL: "https://example.invalid", SourceType: "mobilithek"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertCharger(ctx, model.Connector{CPOID: "mob-other", EVSEUID: "x-1", ConnectorID: "1", Lat: 54.58, Lon: 8.99}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.ingestStaticTable(ctx, "mob-other", []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ChargersForEVSE(ctx, "mob-other", "x-1"); len(got) != 1 {
		t.Errorf("mismatched pull retired mob-other's charger")
	}
}

// TestApplyStatuses_Bulk drives the set-wise status path: statuses land, an
// unchanged price is confirmed without a new version, a changed price versions,
// a withdrawn price closes the open version, and unknown refill points are
// skipped without failing the batch.
func TestApplyStatuses_Bulk(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	const cpo = "mob-gpjouleconnect"
	conns, err := st.ChargersForEVSE(ctx, cpo, "cp-1")
	if err != nil || len(conns) != 1 {
		t.Fatalf("ChargersForEVSE = %d (%v)", len(conns), err)
	}
	id := conns[0].ID
	var comps string
	if err := st.Pool.QueryRow(ctx,
		`SELECT price_components::text FROM tariff_version WHERE charger_id=$1 AND observed_to IS NULL`, id).Scan(&comps); err != nil {
		t.Fatal(err)
	}
	var same model.Tariff
	if err := json.Unmarshal([]byte(comps), &same); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		var s string
		if err := st.Pool.QueryRow(ctx, `SELECT status FROM charger_status WHERE charger_id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Unchanged price: confirmed, not versioned.
	if _, err := st.Pool.Exec(ctx,
		`UPDATE tariff_version SET last_confirmed_at = now() - interval '1 day' WHERE charger_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	before, _ := versionCounts(t, ctx, e, id)
	n, _ := e.applyStatuses(ctx, cpo, []datex.AFIRStatusUpdate{
		{EVSEUID: "cp-1", Status: "CHARGING", Tariff: &same},
		{EVSEUID: "no-such-point", Status: "AVAILABLE"},
	})
	if n != 1 || status() != "CHARGING" {
		t.Fatalf("n=%d status=%q; want 1 / CHARGING", n, status())
	}
	if total, _ := versionCounts(t, ctx, e, id); total != before {
		t.Fatalf("unchanged price opened %d version(s)", total-before)
	}
	var fresh bool
	if err := st.Pool.QueryRow(ctx,
		`SELECT last_confirmed_at > now() - interval '1 minute' FROM tariff_version WHERE charger_id=$1 AND observed_to IS NULL`, id).Scan(&fresh); err != nil || !fresh {
		t.Fatalf("unchanged price not confirmed (fresh=%v err=%v)", fresh, err)
	}

	// A confirmation minutes old is not rewritten on every push.
	if _, err := st.Pool.Exec(ctx,
		`UPDATE tariff_version SET last_confirmed_at = now() - interval '2 minutes' WHERE charger_id=$1 AND observed_to IS NULL`, id); err != nil {
		t.Fatal(err)
	}
	e.applyStatuses(ctx, cpo, []datex.AFIRStatusUpdate{{EVSEUID: "cp-1", Status: "CHARGING", Tariff: &same}})
	var untouched bool
	if err := st.Pool.QueryRow(ctx,
		`SELECT last_confirmed_at < now() - interval '1 minute' FROM tariff_version WHERE charger_id=$1 AND observed_to IS NULL`, id).Scan(&untouched); err != nil || !untouched {
		t.Fatalf("recent confirmation rewritten (untouched=%v err=%v)", untouched, err)
	}

	// Changed price: a new version.
	dearer := same
	dearer.Elements = []model.TariffElement{{PriceComponents: []model.PriceComponent{{Type: "ENERGY", Price: 0.99}}}}
	e.applyStatuses(ctx, cpo, []datex.AFIRStatusUpdate{{EVSEUID: "cp-1", Status: "AVAILABLE", Tariff: &dearer}})
	if total, open := versionCounts(t, ctx, e, id); total != before+1 || open != 1 {
		t.Fatalf("after price change total=%d open=%d; want %d / 1", total, open, before+1)
	}
	if status() != "AVAILABLE" {
		t.Fatalf("status=%q; want AVAILABLE", status())
	}

	// Withdrawn price: the open version is closed.
	e.applyStatuses(ctx, cpo, []datex.AFIRStatusUpdate{{EVSEUID: "cp-1", Status: "AVAILABLE", PriceWithdrawn: true}})
	if _, open := versionCounts(t, ctx, e, id); open != 0 {
		t.Fatalf("withdrawn price left %d open version(s)", open)
	}
}

// A polled source writes only changed statuses, so its successful poll is the
// heartbeat (status_fresh_until): an unchanged charger stays current until it
// lapses. A status that carries no availability (UNKNOWN) is never current.
func TestStatusPollHeartbeatAndUnknown(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobStatusPushAvailable)); err != nil {
		t.Fatal(err)
	}
	const cpo = "mob-gpjouleconnect"
	// Old reading, no recent push: stale unless the poll heartbeat vouches.
	if _, err := st.Pool.Exec(ctx, `UPDATE charger_status SET updated_at = now() - interval '40 min';
		UPDATE cpo SET last_push_at = now() - interval '40 min'`); err != nil {
		t.Fatal(err)
	}
	stale := func() bool {
		t.Helper()
		res, err := st.CheapestNearby(ctx, store.NearbyQuery{Lat: 54.586, Lon: 8.99, RadiusM: 2000, Limit: 5, IncludePrivate: true, StaleAfter: 15 * time.Minute})
		if err != nil || len(res) != 1 {
			t.Fatalf("nearby = %d (%v)", len(res), err)
		}
		return res[0].Stale
	}
	if !stale() {
		t.Fatal("old reading without any heartbeat should be stale")
	}
	if err := st.MarkStatusFresh(ctx, cpo, time.Now().Add(20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if stale() {
		t.Error("a current poll heartbeat should keep the unchanged status fresh")
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE charger_status SET status='UNKNOWN', updated_at=now()`); err != nil {
		t.Fatal(err)
	}
	if !stale() {
		t.Error("an UNKNOWN status carries no availability and must read as stale")
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE charger_status SET status='AVAILABLE';
		UPDATE cpo SET status_fresh_until = now() - interval '1 min'`); err != nil {
		t.Fatal(err)
	}
	if stale() {
		t.Error("a reading written just now is fresh on its own")
	}
}

func TestStatusFreshUntil(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		cron string
		want time.Duration // 0 = no heartbeat
	}{
		{"* * * * *", 15 * time.Minute},    // floor
		{"*/10 * * * *", 20 * time.Minute}, // 2x interval
		{"*/15 * * * *", 30 * time.Minute},
		{"*/30 * * * *", 60 * time.Minute},
		{"0 * * * *", 0},  // hourly dump: not a live feed
		{"30 3 * * *", 0}, // daily register
		{"not a cron", 0},
	} {
		until, ok := statusFreshUntil(c.cron, now)
		if c.want == 0 {
			if ok {
				t.Errorf("%q: got heartbeat until %v; want none", c.cron, until)
			}
			continue
		}
		if !ok || until.Sub(now) != c.want {
			t.Errorf("%q: got %v (ok=%v); want %v", c.cron, until.Sub(now), ok, c.want)
		}
	}
}

// LiveStates (the websocket hub's read) reports the same availability and
// freshness as the charger endpoints, and skips unknown ids.
func TestLiveStates(t *testing.T) {
	ctx := context.Background()
	st := setup(t)
	e := NewEngine(st, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobTablePush)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.IngestMobilithekPush(ctx, []byte(mobStatusPushAvailable)); err != nil {
		t.Fatal(err)
	}
	conns, err := st.ChargersForEVSE(ctx, "mob-gpjouleconnect", "cp-1")
	if err != nil || len(conns) != 1 {
		t.Fatalf("ChargersForEVSE = %d (%v)", len(conns), err)
	}
	got, err := st.LiveStates(ctx, []int64{conns[0].ID, 987654321}, 15*time.Minute)
	if err != nil || len(got) != 1 {
		t.Fatalf("LiveStates = %v (%v); want one state", got, err)
	}
	if l := got[0]; l.ID != conns[0].ID || l.AvailableCount != 1 || l.Stale || l.UpdatedAt == nil {
		t.Fatalf("state = %+v; want available, fresh, with a timestamp", l)
	}
}
