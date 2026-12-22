// Command api serves the public-facing endpoints: find the cheapest available
// charger nearby, read a charger's ad-hoc price history, and a small admin
// control plane. The HTTP surface is described by an OpenAPI 3.1 document
// generated from the typed handlers (huma) so the spec can never drift; an
// interactive reference (Scalar) is served at /docs.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	livehub "github.com/appmire/charging/internal/live"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/appmire/charging/internal/analytics"
	"github.com/appmire/charging/internal/config"
	"github.com/appmire/charging/internal/datex"
	"github.com/appmire/charging/internal/export"
	"github.com/appmire/charging/internal/fx"
	"github.com/appmire/charging/internal/ingest"
	"github.com/appmire/charging/internal/metrics"
	"github.com/appmire/charging/internal/monta"
	"github.com/appmire/charging/internal/ocpi"
	"github.com/appmire/charging/internal/pricing"
	"github.com/appmire/charging/internal/routing"
	"github.com/appmire/charging/internal/safehttp"
	"github.com/appmire/charging/internal/store"
)

const apiVersion = "1.0.0"

type server struct {
	st                *store.Store
	log               *slog.Logger
	stats             *statsCache // memoizes the /stats/* analytics queries
	totals            *statsCache // explorer totals per filter
	vehicle           pricing.Vehicle
	staleAfter        time.Duration
	priceStaleAfter   time.Duration
	adminToken        string
	exportDir         string
	apiBasePath       string
	engine            *ingest.Engine
	spoolEngine       *ingest.Engine // drains the Mobilithek push spool; own pool without synchronous commit
	liveHub           *livehub.Hub   // websocket availability updates (/live)
	live              *liveService
	exportSnap        *export.Snapshotter // nil unless the bulk export is enabled
	reportLimiter     *ipLimiter
	datexLimiter      *ipLimiter          // per-IP throttle on DATEX subscription registration
	datexVerifyClient *http.Client        // used for the callback challenge-echo handshake
	analytics         *analytics.Recorder // non-blocking first-party event recorder; nil disables
	analyticsLimiter  *ipLimiter          // per-IP throttle on POST /events
	analyticsSalt     string              // secret salt for daily-rotated visitor hashing
	fx                *fx.Cache           // ECB reference rates for /fx (client-side currency normalisation)
	nginxReportFile   string              // path to the GoAccess HTML report (served admin-gated)
	publicURL         string
	ocpiParty         ocpi.Party
	router            routing.Router // optional; nil disables route/corridor search

	mobilithekToken      string // shared token for the inbound Mobilithek webhook
	mobilithekCaptureDir string // where to save pushed payloads (optional)
	mobilithekSpoolDir   string // durable push queue; empty = inline goroutine
	mobilithekWorkers    int    // spool drainers
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the local /healthz endpoint and exit (for container healthchecks)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Load()

	if *healthcheck {
		os.Exit(runHealthcheck(cfg.APIAddr))
	}

	st, err := store.NewWithCredentials(context.Background(), cfg.DatabaseURL, cfg.DBCredentialsFile)
	if err != nil {
		log.Error("connect db", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	s := &server{
		st:     st,
		log:    log,
		stats:  newStatsCache(),
		totals: newStatsCache(),
		vehicle: pricing.Vehicle{
			UsableKWh:         cfg.VehicleUsableKWh,
			ConsumptionKWh100: cfg.VehicleConsumption,
		},
		staleAfter:           cfg.AvailabilityStaleAfter,
		priceStaleAfter:      cfg.PriceStaleAfter,
		adminToken:           cfg.AdminToken,
		exportDir:            cfg.ExportDir,
		apiBasePath:          cfg.APIBasePath,
		publicURL:            cfg.PublicURL,
		ocpiParty:            ocpi.Party{CountryCode: cfg.OCPICountry, PartyID: cfg.OCPIPartyID, Name: cfg.OCPIPartyName},
		mobilithekToken:      cfg.MobilithekPushToken,
		mobilithekCaptureDir: cfg.MobilithekCaptureDir,
		mobilithekSpoolDir:   cfg.MobilithekSpoolDir,
		mobilithekWorkers:    cfg.MobilithekWorkers,
		nginxReportFile:      cfg.NginxReportFile,
	}
	if cfg.OSRMURL != "" {
		s.router = routing.New(cfg.OSRMURL)
		log.Info("route/corridor search enabled", "osrm", cfg.OSRMURL)
	}
	// ECB reference rates: served to the client on /fx so it can normalise
	// foreign-currency tariffs, and used by the admin-triggered ingest passes for
	// the stored comparable price. One cache serves both.
	if cfg.FXRatesURL != "" {
		s.fx = &fx.Cache{URL: cfg.FXRatesURL}
	}
	s.engine = ingest.NewEngine(st, log)
	s.engine.FX = s.fx
	s.engine.Vehicle = s.vehicle

	// Durable Mobilithek push queue: the webhook enqueues to mobilithekSpoolDir;
	// these workers drain it into the DB, decoupled from the broker.
	if s.mobilithekSpoolDir != "" {
		// The drain writes a status row (and a price confirmation) per charge
		// point, each its own commit, and pushes from one operator are applied
		// one at a time, so it spent most of its time waiting for WAL flushes.
		// Like the ingest process it gets a pool without that wait: every push
		// is superseded by the next one within minutes, so losing the last
		// fraction of a second of commits in a database crash costs nothing.
		// The rest of the API keeps synchronous commits for user reports.
		spoolSt, err := store.NewWithCredentials(context.Background(), cfg.DatabaseURL, cfg.DBCredentialsFile,
			store.WithRuntimeParam("synchronous_commit", "off"))
		if err != nil {
			log.Error("connect db (spool)", "err", err)
			os.Exit(1)
		}
		defer spoolSt.Close()
		s.spoolEngine = ingest.NewEngine(spoolSt, log)
		s.spoolEngine.FX = s.fx
		s.spoolEngine.Vehicle = s.vehicle
		s.spoolEngine.OnSpoolStats = metrics.SpoolStats // /metrics gauges
		if s.mobilithekCaptureDir != "" {
			s.spoolEngine.TableArchiveDir = s.mobilithekCaptureDir + "/tables" // debug: latest table per source
		}
		s.spoolEngine.RunSpoolWorkers(context.Background(), s.mobilithekSpoolDir, 1, s.mobilithekWorkers)
	}

	// On-demand live status: build a Monta client if creds are available (DB
	// token for the "monta" source, else MONTA_CREDS). Without them the
	// /chargers/{id}/live endpoint just serves the last stored status.
	var montaClient *monta.Client
	if creds := montaCreds(context.Background(), st); creds != "" {
		if id, secret, ok := strings.Cut(creds, ":"); ok {
			montaClient = monta.New(id, secret)
			log.Info("live status: Monta client configured")
		}
	}
	s.live = newLiveService(montaClient, s.vehicle, log, s.engine)

	// Live availability over a websocket: open pages watch the chargers they
	// show and get changes pushed within liveTick, instead of only on reload.
	s.liveHub = livehub.NewHub(func(ctx context.Context, ids []int64) ([]store.LiveState, error) {
		return st.LiveStates(ctx, ids, s.staleAfter)
	}, liveTick, log)
	go s.liveHub.Run(context.Background())
	// Public report submissions: per-IP token bucket (burst then ~1 / 3s).
	s.reportLimiter = newIPLimiter(3*time.Second, 8)
	// DATEX subscription registration is heavier (it makes an outbound
	// verification call), so throttle it harder: burst 3 then ~1 / 10s.
	s.datexLimiter = newIPLimiter(10*time.Second, 3)
	s.datexVerifyClient = safehttp.Client(15 * time.Second)

	// First-party analytics: non-blocking recorder + per-IP throttle on client
	// events. The salt (daily-rotated with the date) makes visitor hashes
	// unguessable; ANALYTICS_SALT keeps them stable across restarts, else a
	// per-process random secret is used.
	s.analyticsSalt = os.Getenv("ANALYTICS_SALT")
	if s.analyticsSalt == "" {
		s.analyticsSalt = randHex(16)
	}
	s.analyticsLimiter = newIPLimiter(time.Second, 20)
	s.analytics = analytics.New(st, log, 8192)
	go s.analytics.Run(context.Background())
	// Daily rollup archive + prune of raw events past the retention window.
	go (&analytics.Retention{Store: st, Log: log, RetentionDays: cfg.AnalyticsRetentionDays}).Run(context.Background())

	// Bulk dataset export: regenerate the open static dumps on a schedule and
	// serve them from exportDir (see routes()).
	if cfg.ExportDir != "" {
		pusher, err := export.NewDatexPusher(
			parseDatexTargets(cfg.DatexPushTargets, cfg.DatexPushToken),
			st, log, cfg.DatexPushTimeout,
			cfg.DatexPushCertFile, cfg.DatexPushKeyFile, cfg.DatexPushCaFile,
		)
		if err != nil {
			log.Error("datex push disabled: bad config", "err", err)
		}
		snap := &export.Snapshotter{
			Store: st, Dir: cfg.ExportDir, Log: log,
			FullEvery: cfg.ExportFullEvery, AvailEvery: cfg.ExportAvailEvery,
			Creator: datex.Creator{Country: cfg.DatexCreatorCountry, NationalIdentifier: cfg.DatexCreatorID},
			Push:    pusher,
		}
		s.exportSnap = snap
		go snap.Run(context.Background())
	}

	// Warm the insights caches so the first visitor after a restart doesn't
	// pay for the cold queries.
	go s.warmStats(context.Background())
	// Keep the monthly price-trend rollup current (backfills on first run).
	go s.runPriceRollup(context.Background(), time.Hour)

	srv := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           s.routes(cfg.CORSOrigins),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Info("api listening", "addr", cfg.APIAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}

// routes builds the HTTP handler: infra endpoints (health/ready/metrics) on
// plain chi, the documented API + admin control plane registered with huma so
// they appear in the generated OpenAPI 3.1 spec, and a Scalar docs page.
func (s *server) routes(corsOrigins string) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.Recoverer)
	r.Use(corsMiddleware(corsOrigins))
	r.Use(s.recordAPI) // first-party product analytics (records after routing; never blocks)
	r.Use(queryDeadline(chargerQueryTimeout))

	// When the API is reverse-proxied under a path prefix (e.g. nginx maps
	// /api/ -> this server with the prefix stripped), the served paths stay at
	// root but the *advertised* spec server URL and the docs' spec link must
	// carry the public prefix. API_BASE_PATH sets it ("" for root mounting).
	basePath := strings.TrimRight(s.apiBasePath, "/")

	// Operational endpoints — deliberately outside the API contract.
	r.Get("/healthz", s.health)
	// Websocket for live availability; outside /chargers so the query deadline
	// (queryDeadline) never cuts a long-lived connection.
	if s.liveHub != nil {
		r.Get("/live", s.liveHub.Handler(liveOriginPatterns(corsOrigins)))
	}
	r.Get("/readyz", s.ready)
	r.Get("/status", s.statusJSON)                   // per-source health/staleness/availability (JSON; rendered by the web /status page)
	r.Get("/fx", s.serveFX)                          // ECB reference rates, so the client can price non-euro tariffs
	r.Get("/admin/nginx-report", s.serveNginxReport) // GoAccess HTML, admin-bearer gated (raw HTML → not a huma route)
	r.Handle("/metrics", metrics.Handler())

	cfg := huma.DefaultConfig("Charging API", apiVersion)
	cfg.Info.Description = "Compare ad-hoc public EV charging prices across Belgian " +
		"operators: find the cheapest available charger nearby (with time-of-day and " +
		"user-defined sessions), read a charger's versioned price history, and browse " +
		"market statistics. Built on open AFIR/transportdata.be data.\n\n" +
		"The full dataset is also published as open, periodically-rotated static " +
		"dumps (NDJSON, GeoJSON, OCPI Locations+Tariffs, and DATEX II v3 AFIR " +
		"table+status in XML and JSON), split by region — " +
		"[**browse the files**](" + basePath + "/export/) (human-readable) or see " +
		"[index.json](" + basePath + "/export/index.json) for the manifest, sizes, checksums and licence."
	cfg.DocsPath = "" // served below with Scalar instead of the bundled renderer
	if basePath != "" {
		cfg.OpenAPI.Servers = []*huma.Server{{URL: basePath, Description: "Public base path"}}
	}
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"adminToken": {
			Type:        "http",
			Scheme:      "bearer",
			Description: "Static ADMIN_TOKEN bearer for the control plane.",
		},
	}
	api := humachi.New(r, cfg)
	s.registerPublic(api)
	s.registerReports(api)
	s.registerReportsAdmin(api, s.adminGuard(api))
	s.registerDatex(api)
	s.registerAnalytics(api)
	s.registerAdmin(api)

	r.Get("/docs", scalarDocs(basePath))

	// OCPI eMSP: credentials-handshake + push-receiver endpoints (own token auth).
	r.Mount("/ocpi", s.ocpiHandler())

	// Mobilithek consumer-push (webhook): the broker POSTs AFIR DATEX II JSON
	// here. Auth is the shared token in the URL (?token=…) — only Mobilithek,
	// which we hand the tokenized URL to, can post. GET is an open reachability
	// ping for the "test" tooling.
	// All three methods are logged (see logMobilithekRequest) so every inbound
	// request — pushes, HEAD probes, bad-token attempts — is recorded.
	r.With(s.logMobilithekRequest).Post("/mobilithek/push", s.mobilithekPush)
	r.With(s.logMobilithekRequest).Get("/mobilithek/push", s.mobilithekPing)
	// Mobilithek's broker HEAD-probes the callback for reachability; without a
	// HEAD route it gets 405, which gates pushing for that subscription (this is
	// why newer subscriptions like Audi never delivered).
	r.With(s.logMobilithekRequest).Head("/mobilithek/push", s.mobilithekPing)

	// Open bulk dataset dumps (static files regenerated on a schedule). Served
	// with gzip + short caching so a CDN can absorb "give me everything" load.
	if s.exportDir != "" {
		fs := http.StripPrefix("/export", http.FileServer(http.Dir(s.exportDir)))
		r.Route("/export", func(er chi.Router) {
			er.Use(s.recordFeed) // consumer/integrator analytics for feed pulls
			// Compress explicitly lists the content types we serve: chi's default
			// set covers application/json but NOT application/xml,
			// application/x-ndjson or application/geo+json, so without this the
			// large DATEX/NDJSON/GeoJSON dumps ship uncompressed.
			er.Use(middleware.Compress(5, "text/html", "application/json",
				"application/xml", "application/x-ndjson", "application/geo+json"))
			er.Use(exportCacheControl(s.exportSnap))
			er.Handle("/*", fs)
			er.Handle("/", fs)
		})
	}
	return r
}

// exportCacheControl marks the static dumps publicly cacheable for a short
// window (the availability delta rotates ~every minute), sets accurate content
// types for the .ndjson/.geojson/.xml extensions the file server doesn't know
// (http.ServeContent only fills Content-Type when it's unset), and attaches a
// weak ETag from the manifest's content hash — answering If-None-Match with a
// 304 so a CDN/client can revalidate without re-transferring the (large) body.
// snap may be nil (export disabled), in which case ETags are simply skipped.
func exportCacheControl(snap *export.Snapshotter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=30")
			switch {
			case strings.HasSuffix(r.URL.Path, ".ndjson"):
				w.Header().Set("Content-Type", "application/x-ndjson")
			case strings.HasSuffix(r.URL.Path, ".geojson"):
				w.Header().Set("Content-Type", "application/geo+json")
			case strings.HasSuffix(r.URL.Path, ".xml"):
				w.Header().Set("Content-Type", "application/xml")
			}
			if snap != nil {
				// This middleware runs before StripPrefix("/export"), so the path
				// still carries the /export/ prefix; the manifest keys don't.
				name := strings.TrimPrefix(r.URL.Path, "/export/")
				if etag, ok := snap.FileETag(name); ok {
					w.Header().Set("ETag", etag)
					if ifNoneMatch(r.Header.Get("If-None-Match"), etag) {
						w.WriteHeader(http.StatusNotModified)
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ifNoneMatch reports whether the If-None-Match header matches etag, using the
// weak comparison RFC 9110 mandates for If-None-Match ("*" matches anything;
// the W/ prefix is ignored in the comparison).
func ifNoneMatch(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, tok := range strings.Split(header, ",") {
		if strings.TrimPrefix(strings.TrimSpace(tok), "W/") == want {
			return true
		}
	}
	return false
}

// parseDatexTargets parses DATEX_PUSH_TARGETS into push targets. Entries are
// separated by newlines or commas; each is "url[|token][|xml|json]". A target
// without its own token inherits defaultToken; encoding defaults to "xml".
func parseDatexTargets(raw, defaultToken string) []export.PushTarget {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == ',' })
	var out []export.PushTarget
	for _, f := range fields {
		parts := strings.Split(strings.TrimSpace(f), "|")
		url := strings.TrimSpace(parts[0])
		if url == "" {
			continue
		}
		t := export.PushTarget{URL: url, Token: defaultToken, Encoding: "xml"}
		for _, p := range parts[1:] {
			p = strings.TrimSpace(p)
			switch p {
			case "xml", "json":
				t.Encoding = p
			case "":
			default:
				t.Token = p // a token overrides the default
			}
		}
		out = append(out, t)
	}
	return out
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.st.Pool.Ping(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// GET /readyz — ready only if the DB is reachable and every enabled source has
// produced a recent successful availability and price ingest. Returns 503 with
// per-source detail otherwise. (No enabled sources => ready, with a note.)
func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.st.Pool.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "reason": "database unavailable"})
		return
	}
	cpos, err := s.st.ListEnabledCPOs(ctx)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "reason": "cannot list sources"})
		return
	}

	sources := []map[string]any{}
	ready := true
	for _, c := range cpos {
		// A source's data is only "stale" relative to its OWN cadence: a weekly
		// registry (bnetza/irve) legitimately has week-old data between runs. Use a
		// window a bit over one poll interval, floored at the global thresholds so
		// fast sources still get a tight check.
		a := s.freshness(ctx, c.ID, ingest.KindAvailability, readyWindow(c.StatusCron, 2*s.staleAfter))
		p := s.freshness(ctx, c.ID, ingest.KindPrice, readyWindow(c.PollCron, s.priceStaleAfter))
		if !a.OK || !p.OK {
			ready = false
		}
		sources = append(sources, map[string]any{"cpo": c.ID, "availability": a, "price": p})
	}

	code := http.StatusOK
	if !ready {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"ready":          ready,
		"enabled_source": len(cpos),
		"sources":        sources,
	})
}

// readyWindow is how stale a source's last successful run may be before it
// counts as unhealthy: about one-and-a-half of its own poll interval (so a
// source is allowed to be as old as its cadence, plus slack for a run to land
// or a single miss), but never tighter than the global floor. Falls back to the
// floor when the cron can't be parsed.
func readyWindow(cronExpr string, floor time.Duration) time.Duration {
	iv := ingest.CronInterval(cronExpr)
	if iv <= 0 {
		return floor
	}
	w := iv + iv/2
	if w < floor {
		return floor
	}
	return w
}

type freshness struct {
	OK     bool       `json:"ok"`
	LastAt *time.Time `json:"last_success_at"`
}

// freshness reports whether the last successful run of kind is within window.
// A zero window disables the check (always ok).
func (s *server) freshness(ctx context.Context, cpoID, kind string, window time.Duration) freshness {
	t, found, err := s.st.LastSuccess(ctx, cpoID, kind)
	if err != nil || !found {
		return freshness{OK: window <= 0}
	}
	ok := window <= 0 || time.Since(t) <= window
	return freshness{OK: ok, LastAt: &t}
}

// runHealthcheck probes the local /healthz endpoint; used by the container
// healthcheck since the distroless image has no shell or curl.
func runHealthcheck(addr string) int {
	host := addr
	if strings.HasPrefix(host, ":") {
		host = "127.0.0.1" + host
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + host + "/healthz")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// corsMiddleware allows browser clients on other origins to call the read API.
// origins is comma-separated; "*" allows any. Echoes a matching Origin so that
// credentialed requests still work if locked down later.
func corsMiddleware(origins string) func(http.Handler) http.Handler {
	allowAny := strings.TrimSpace(origins) == "*" || origins == ""
	allowed := map[string]bool{}
	for _, o := range strings.Split(origins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			switch {
			case allowAny:
				w.Header().Set("Access-Control-Allow-Origin", "*")
			case origin != "" && allowed[origin]:
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Access-Control-Max-Age", "300")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// scalarDocs serves the interactive API reference (Scalar), pointed at the
// huma-generated OpenAPI document. basePath is the public prefix the API is
// reverse-proxied under ("" when mounted at root).
func scalarDocs(basePath string) http.HandlerFunc {
	html := `<!doctype html>
<html>
  <head>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <title>Charging API reference</title>
  </head>
  <body>
    <script id="api-reference" data-url="` + basePath + `/openapi.yaml"></script>
    <script src="https://cdn.jsdelivr.net/npm/@scalar/api-reference"></script>
  </body>
</html>`
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	}
}

// chargerQueryTimeout bounds a charger lookup. Its database queries run on the
// request context, so when the deadline passes they are cancelled instead of
// holding a database core for minutes after the client has given up.
const chargerQueryTimeout = 30 * time.Second

// liveTick is how often the live hub re-reads the watched chargers.
const liveTick = 5 * time.Second

// liveOriginPatterns turns CORS_ORIGINS into the websocket's allowed Origin
// hosts (same-origin is always allowed). The data is public and read-only, so
// "*" allows any origin, as CORS does.
func liveOriginPatterns(corsOrigins string) []string {
	var out []string
	for _, o := range strings.Split(corsOrigins, ",") {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if o == "*" {
			return []string{"*"}
		}
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			out = append(out, u.Host)
		}
	}
	return out
}

// queryDeadline puts a deadline on GET /chargers... requests. Other routes are
// left alone: admin and export work legitimately runs longer.
func queryDeadline(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && (r.URL.Path == "/chargers" || strings.HasPrefix(r.URL.Path, "/chargers/")) {
				ctx, cancel := context.WithTimeout(r.Context(), d)
				defer cancel()
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	}
}
