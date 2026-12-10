package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/appmire/charging/internal/model"
)

// RehashVersion is one tariff_version row as the rehash sees it.
type RehashVersion struct {
	ID              int64
	ChargerID       int64
	Hash            string // stored tariff_hash
	NewHash         string // recomputed with the current model.Tariff.Hash
	ObservedFrom    time.Time
	ObservedTo      *time.Time
	LastConfirmedAt time.Time
}

// RehashPlan is what to write for one batch of chargers.
type RehashPlan struct {
	Rehash map[int64]string // version id -> new tariff_hash (only where it changed)
	Extend map[int64]struct {
		To        *time.Time
		Confirmed time.Time
	} // kept version id -> new observed_to / last_confirmed_at after absorbing its duplicates
	Delete []int64 // versions absorbed into the version before them
}

// PlanRehash merges consecutive versions of the same charger that the current
// hash considers identical. versions must be ordered by (charger_id,
// observed_from, id). Two versions are only merged when the second opened at
// the exact instant the first closed (ReplaceTariff closes and opens in one
// transaction, so they share now()); a gap means the price was withdrawn for a
// while, and that history is kept.
func PlanRehash(versions []RehashVersion) RehashPlan {
	p := RehashPlan{Rehash: map[int64]string{}, Extend: map[int64]struct {
		To        *time.Time
		Confirmed time.Time
	}{}}
	var keep *RehashVersion // the version a run of duplicates collapses into
	for i := range versions {
		v := versions[i]
		if keep != nil && keep.ChargerID == v.ChargerID && keep.NewHash == v.NewHash &&
			keep.ObservedTo != nil && keep.ObservedTo.Equal(v.ObservedFrom) {
			p.Delete = append(p.Delete, v.ID)
			keep.ObservedTo = v.ObservedTo
			if v.LastConfirmedAt.After(keep.LastConfirmedAt) {
				keep.LastConfirmedAt = v.LastConfirmedAt
			}
			p.Extend[keep.ID] = struct {
				To        *time.Time
				Confirmed time.Time
			}{keep.ObservedTo, keep.LastConfirmedAt}
			continue
		}
		if v.NewHash != v.Hash {
			p.Rehash[v.ID] = v.NewHash
		}
		cp := v
		keep = &cp
	}
	return p
}

// RehashStats summarizes a RehashTariffs run.
type RehashStats struct {
	Chargers, Versions, Rehashed, Merged int
	// LegacyMismatch counts rows whose stored hash matches neither the current
	// nor the PREVIOUS hash algorithm applied to the stored components. It should be ~0: if it is
	// not, the stored components do not round-trip and rehashing them would
	// churn every charger, so the run stops before writing.
	LegacyMismatch int
}

// RehashTariffs recomputes every tariff_version hash with the current
// model.Tariff.Hash and merges the consecutive duplicates that the old hash
// split apart. It works in batches of chargers, one transaction per batch, so
// it can run next to the API. Ingest must be stopped: a pass that compares
// against a half-migrated history would open versions of its own.
func (s *Store) RehashTariffs(ctx context.Context, batch int, dryRun bool, log func(RehashStats)) (RehashStats, error) {
	var st RehashStats
	var maxID int64
	if err := s.Pool.QueryRow(ctx, `SELECT coalesce(max(charger_id),0) FROM tariff_version`).Scan(&maxID); err != nil {
		return st, err
	}
	for lo := int64(0); lo <= maxID; lo += int64(batch) {
		hi := lo + int64(batch)
		vs, mismatch, err := s.loadRehashBatch(ctx, lo, hi)
		if err != nil {
			return st, err
		}
		st.LegacyMismatch += mismatch
		st.Versions += len(vs)
		for i, v := range vs {
			if i == 0 || vs[i-1].ChargerID != v.ChargerID {
				st.Chargers++
			}
		}
		if st.Versions > 10000 && st.LegacyMismatch*100 > st.Versions {
			return st, fmt.Errorf("stored components do not round-trip: %d of %d hashes differ from the legacy algorithm; aborting before any write",
				st.LegacyMismatch, st.Versions)
		}
		plan := PlanRehash(vs)
		st.Rehashed += len(plan.Rehash)
		st.Merged += len(plan.Delete)
		if !dryRun && (len(plan.Rehash) > 0 || len(plan.Delete) > 0) {
			if err := s.applyRehash(ctx, plan); err != nil {
				return st, fmt.Errorf("chargers %d-%d: %w", lo, hi, err)
			}
		}
		if log != nil && (lo/int64(batch))%50 == 0 {
			log(st)
		}
	}
	if !dryRun && st.Merged > 0 {
		// The monthly price rollup averaged the duplicates in; let it rebuild.
		if _, err := s.Pool.Exec(ctx, `DELETE FROM tariff_price_month`); err != nil {
			return st, fmt.Errorf("reset price rollup: %w", err)
		}
	}
	return st, nil
}

func (s *Store) loadRehashBatch(ctx context.Context, lo, hi int64) ([]RehashVersion, int, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id, charger_id, tariff_hash, price_components, observed_from, observed_to, last_confirmed_at
		FROM tariff_version WHERE charger_id > $1 AND charger_id <= $2
		ORDER BY charger_id, observed_from, id`, lo, hi)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []RehashVersion
	mismatch := 0
	for rows.Next() {
		var v RehashVersion
		var raw []byte
		if err := rows.Scan(&v.ID, &v.ChargerID, &v.Hash, &raw, &v.ObservedFrom, &v.ObservedTo, &v.LastConfirmedAt); err != nil {
			return nil, 0, err
		}
		var t model.Tariff
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, 0, fmt.Errorf("version %d: decode components: %w", v.ID, err)
		}
		v.NewHash = t.Hash()
		// A row already rehashed carries the new hash; one never rehashed, the
		// legacy one. Anything else we cannot account for.
		if v.Hash != v.NewHash && legacyTariffHash(t) != v.Hash {
			mismatch++
			v.NewHash = v.Hash // never touch a row we cannot account for
		}
		out = append(out, v)
	}
	return out, mismatch, rows.Err()
}

func (s *Store) applyRehash(ctx context.Context, p RehashPlan) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// Delete before extending: an absorbed open version must be gone before
		// the version that absorbs it becomes the open one (tariff_current_ux).
		if len(p.Delete) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM tariff_version WHERE id = ANY($1)`, p.Delete); err != nil {
				return err
			}
		}
		b := &pgx.Batch{}
		for id, e := range p.Extend {
			b.Queue(`UPDATE tariff_version SET observed_to=$2, last_confirmed_at=$3 WHERE id=$1`, id, e.To, e.Confirmed)
		}
		for id, h := range p.Rehash {
			b.Queue(`UPDATE tariff_version SET tariff_hash=$2 WHERE id=$1`, id, h)
		}
		return tx.SendBatch(ctx, b).Close()
	})
}

// legacyTariffHash is model.Tariff.Hash as it was before it ignored the order
// of price components and weekdays. Used only to check that stored components
// reproduce their stored hash before RehashTariffs rewrites anything.
func legacyTariffHash(t model.Tariff) string {
	h := sha256.New()
	h.Write([]byte(t.Currency))
	h.Write([]byte{0})
	prints := make([]string, 0, len(t.Elements))
	for _, el := range t.Elements {
		b, _ := json.Marshal(el)
		prints = append(prints, string(b))
	}
	slices.Sort(prints)
	for _, p := range prints {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
