// Command ingest polls the registered CPO OCPI feeds and maintains the price
// history. Run with -once for a single pass (cron/CI), or without flags to run
// the in-process scheduler.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/appmire/charging/internal/config"
	"github.com/appmire/charging/internal/fx"
	"github.com/appmire/charging/internal/ingest"
	"github.com/appmire/charging/internal/metrics"
	"github.com/appmire/charging/internal/pricing"
	"github.com/appmire/charging/internal/source"
	"github.com/appmire/charging/internal/store"
)

func main() {
	once := flag.Bool("once", false, "run a single ingestion pass and exit")
	rehash := flag.Bool("rehash-tariffs", false, "recompute every tariff_version hash, merge the duplicates the old hash split apart, and exit (stop the scheduler first)")
	dryRun := flag.Bool("dry-run", false, "with -rehash-tariffs: report what would change without writing")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log) // background helpers (AFIR table refresh) log through slog directly
	cfg := config.Load()
	ctx := context.Background()

	// Ingest writes one row per changed connector, each its own commit, so a big
	// pass spent most of its time waiting for the WAL flush of every commit.
	// Everything it writes is re-derived from the next poll, so losing the last
	// fraction of a second of commits in a database crash costs nothing; the API
	// keeps synchronous commits for the user reports it stores.
	st, err := store.NewWithCredentials(ctx, cfg.DatabaseURL, cfg.DBCredentialsFile,
		store.WithRuntimeParam("synchronous_commit", "off"))
	if err != nil {
		log.Error("connect db", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	if *rehash {
		stats, err := st.RehashTariffs(ctx, 2000, *dryRun, func(s store.RehashStats) {
			log.Info("rehash progress", "chargers", s.Chargers, "versions", s.Versions, "rehashed", s.Rehashed, "merged", s.Merged, "legacy_mismatch", s.LegacyMismatch)
		})
		log.Info("rehash done", "dry_run", *dryRun, "chargers", stats.Chargers, "versions", stats.Versions,
			"rehashed", stats.Rehashed, "merged", stats.Merged, "legacy_mismatch", stats.LegacyMismatch, "err", err)
		if err != nil {
			os.Exit(1)
		}
		return
	}

	// Register the known sources without clobbering operator changes.
	for _, c := range source.Seeds() {
		if err := st.SeedCPO(ctx, c); err != nil {
			log.Error("seed cpo", "cpo", c.ID, "err", err)
			os.Exit(1)
		}
	}

	eng := ingest.NewEngine(st, log)
	// Non-euro tariffs (Poland's PLN today) are converted into the euro
	// comparable price at the ECB daily reference rate. Without this they would
	// be stored unranked; with it they compete on equal terms. Set FX_RATES_URL
	// empty to switch conversion off.
	if cfg.FXRatesURL != "" {
		eng.FX = &fx.Cache{
			URL: cfg.FXRatesURL,
			OnUpdate: func(r *fx.Rates, err error) {
				if err != nil {
					log.Error("fx rates refresh", "err", err)
					return
				}
				log.Info("fx rates loaded", "date", r.Date.Format("2006-01-02"), "currencies", len(r.Rate))
			},
		}
	}
	eng.Vehicle = pricing.Vehicle{
		UsableKWh:         cfg.VehicleUsableKWh,
		ConsumptionKWh100: cfg.VehicleConsumption,
	}
	eng.OnRun = func(cpo, kind string, rows, changes int, dur time.Duration, err error) {
		metrics.Observe(time.Now(), cpo, kind, rows, changes, dur, err)
	}
	log.Info("reference vehicle", "usable_kwh", cfg.VehicleUsableKWh, "consumption_kwh100", cfg.VehicleConsumption)

	// Expose Prometheus metrics (best-effort; ingestion continues regardless).
	go func() {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metrics.Handler())
		log.Info("metrics listening", "addr", cfg.MetricsAddr)
		srv := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("metrics server", "err", err)
		}
	}()

	if *once {
		runOnce(ctx, st, eng, log)
		return
	}

	runScheduler(ctx, st, eng, log)
}

func runOnce(ctx context.Context, st *store.Store, eng *ingest.Engine, log *slog.Logger) {
	srcs := resolveEnabled(ctx, st, log)
	if len(srcs) == 0 {
		log.Warn("no enabled sources with tokens; nothing to ingest",
			"hint", "request a key (myevplatform@energyvision.be), set ENERGYVISION_TOKEN, enable the source")
		return
	}
	if err := eng.RunAll(ctx, srcs); err != nil {
		log.Error("ingestion finished with errors", "err", err)
	}
}

// runScheduler runs availability + price passes on each source's cadence,
// reloading the registry periodically, until a termination signal arrives.
func runScheduler(ctx context.Context, st *store.Store, eng *ingest.Engine, log *slog.Logger) {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sched := ingest.NewScheduler(eng, func(ctx context.Context) []source.Source {
		return resolveEnabled(ctx, st, log)
	}, 5*time.Minute)
	sched.Run(ctx)
	log.Info("shutdown complete")
}

func resolveEnabled(ctx context.Context, st *store.Store, log *slog.Logger) []source.Source {
	cpos, err := st.ListEnabledCPOs(ctx)
	if err != nil {
		log.Error("list cpos", "err", err)
		return nil
	}
	return source.Resolve(cpos)
}
