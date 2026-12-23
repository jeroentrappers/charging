import { lazy, Suspense, useEffect, useRef, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { FindPage } from './FindPage'
import { API_BASE, loadFXRates, track, type Charger } from './api'
import { buildPath, parseUrl, type NavState, type Trip } from './url'
import { useSettings } from './settings'
import { useTheme } from './theme'
import { ProfileBar, SettingsPanel, FilterBar, type Filters } from './ui'
import { geocode, reverseGeocode, shortPlace, type Place } from './geocode'
import { settle } from './saved'
import { setResumeState, takeResumeState } from './pwa'

const GITHUB_URL = 'https://github.com/jeroentrappers/charging'

// Insights pulls in the charting library; load it only when that tab is opened.
const InsightsPage = lazy(() => import('./InsightsPage').then((m) => ({ default: m.InsightsPage })))
const StatusPage = lazy(() => import('./StatusPage').then((m) => ({ default: m.StatusPage })))
const ChargersPage = lazy(() => import('./ChargersPage').then((m) => ({ default: m.ChargersPage })))
const AdminAnalyticsPage = lazy(() => import('./AdminAnalyticsPage').then((m) => ({ default: m.AdminAnalyticsPage })))

// Default to Ghent until geolocation resolves (or is denied).
const DEFAULT_CENTER: [number, number] = [51.0543, 3.725]

// A chosen starting point; label is set when it was searched by name.
interface Origin { lat: number; lon: number; label?: string }

// What an update carries over to the new version, besides the address.
interface Resume {
  filters: Filters
  origin: Origin | null
  tripTo: Place | null
  located: [number, number] | null
  followGeo: boolean
}
const resumed = takeResumeState<Resume>()

export default function App() {
  const { t } = useTranslation()

  // URL-driven navigation. `route` mirrors the address bar; `routeNonce` bumps
  // only on load + back/forward (popstate), so FindPage applies the URL then but
  // ignores our own pushes (which already updated app state).
  const [route, setRoute] = useState<NavState>(() => parseUrl(window.location.pathname))
  const [routeNonce, setRouteNonce] = useState(0)
  const tab = route.tab
  useEffect(() => {
    const onPop = () => {
      const next = parseUrl(window.location.pathname)
      setRoute(next)
      setRouteNonce((n) => n + 1)
      applyTrip.current(next)
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])

  // Exchange rates for the client-side pricing of non-euro tariffs (Poland's PLN
  // today). Fetched once per load, best-effort: without it those chargers rank as
  // unpriced rather than being compared as if zloty were euros.
  useEffect(() => {
    void loadFXRates()
  }, [])

  // First-party analytics: app open (once per load) + PWA install.
  useEffect(() => {
    track('app_open', { launch: window.matchMedia('(display-mode: standalone)').matches ? 'pwa' : 'browser' })
    const onInstalled = () => track('pwa_install')
    window.addEventListener('appinstalled', onInstalled)
    return () => window.removeEventListener('appinstalled', onInstalled)
  }, [])

  // navigate updates the address bar + route mirror for a user action (no
  // routeNonce bump). push=false coalesces rapid updates (map panning).
  function navigate(next: NavState, push: boolean) {
    const path = buildPath(next)
    if (path !== window.location.pathname) {
      if (push) window.history.pushState(null, '', path)
      else window.history.replaceState(null, '', path)
    }
    setRoute(next)
  }
  const setTab = (next: 'find' | 'insights' | 'status' | 'chargers') =>
    navigate({ tab: next, center: route.center, trip }, true) // keep the map centre; drop any open charger
  const onCenter = (center: { lat: number; lon: number; zoom: number }) => navigate({ tab: 'find', center, trip }, false)
  const onOpenCharger = (c: Charger) =>
    navigate({ tab: 'find', center: route.center, chargerId: c.id, chargerSlug: c.name || c.cpo_id }, true)
  const onCloseCharger = () => navigate({ tab: 'find', center: route.center, trip }, true)

  const [settings, patchSettings] = useSettings()
  // Debounced session-profile change event (the price slider): one event per
  // settled adjustment, and never on first render.
  const chargeInit = useRef(true)
  useEffect(() => {
    if (chargeInit.current) {
      chargeInit.current = false
      return
    }
    const id = window.setTimeout(
      () => track('session_change', { kwh: settings.charge.kWh, power: settings.charge.powerKW }),
      1000,
    )
    return () => window.clearTimeout(id)
  }, [settings.charge.kWh, settings.charge.powerKW])
  const [theme, setTheme] = useTheme()
  const [showSettings, setShowSettings] = useState(false)
  const [menuOpen, setMenuOpen] = useState(false) // mobile fly-out nav under the brand
  const [filters, setFilters] = useState<Filters>(resumed?.filters ?? { available: false, minPower: 0, plug: '', includePrivate: false, plugCompatible: false })
  const [filtersOpen, setFiltersOpen] = useState(false) // collapsed by default to give the list room (esp. mobile)
  const [located, setLocated] = useState<[number, number] | null>(resumed?.located ?? null)
  // Where the list is searched: follows `located`, but not its small corrections,
  // which would reshuffle the list for a few metres.
  const [searchAt, setSearchAt] = useState(located)
  const [accuracy, setAccuracy] = useState<number | null>(null) // GPS accuracy radius, metres
  const [geoNote, setGeoNote] = useState('')
  const [geoNonce, setGeoNonce] = useState(0) // bumps on each explicit locate -> recenter + re-follow geo
  // A link to an area or a charger must not be yanked to the visitor's location:
  // there the automatic first fix only updates the pin.
  const deepLinked = useRef(route.center != null || route.chargerId != null)
  const [followGeo, setFollowGeo] = useState(resumed?.followGeo ?? route.center == null)
  // A starting point the visitor chose (searched, or tapped on the map); it wins
  // over the live location until they ask to be located.
  const [origin, setOrigin] = useState<Origin | null>(route.trip?.from ?? resumed?.origin ?? null)
  const originRef = useRef(origin)
  originRef.current = origin
  const [originNonce, setOriginNonce] = useState(0) // bumps on a searched origin -> recenter
  const [originEdit, setOriginEdit] = useState(false)
  const [atOwnLocation, setAtOwnLocation] = useState(false) // the list is searched around `located`
  const [originLabel, setOriginLabel] = useState('') // readable address of the starting point
  const [tripTo, setTripTo] = useState<Place | null>(route.trip?.to ?? resumed?.tripTo ?? null) // corridor destination (shown in the header)
  setResumeState((): Resume => ({ filters, origin, tripTo, located, followGeo }))
  // The trip as it goes in the address bar. A trip from the live location leaves
  // the start out: a shared link must not tell where the visitor is.
  const trip: Trip | undefined = tripTo
    ? {
        from: origin ? { lat: origin.lat, lon: origin.lon, label: origin.label ?? '' } : undefined,
        to: { lat: tripTo.lat, lon: tripTo.lon, label: shortPlace(tripTo.label) },
      }
    : undefined
  const tripPath = trip ? buildPath({ tab: 'find', trip }) : ''
  // Setting, changing or clearing a trip is a step in the history. An open charger
  // keeps the address until it is closed.
  const lastTripPath = useRef(tripPath)
  useEffect(() => {
    if (tripPath === lastTripPath.current) return
    lastTripPath.current = tripPath
    if (route.tab === 'find' && route.chargerId == null) navigate({ tab: 'find', center: route.center, trip }, true)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tripPath])
  // Back/forward to a trip restores it; to a plain map view clears it. A charger
  // or another tab says nothing about the trip.
  const applyTrip = useRef<(s: NavState) => void>(() => {})
  applyTrip.current = (s) => {
    if (s.trip) {
      setTripTo(s.trip.to)
      setOrigin(s.trip.from ?? null)
      setOriginEdit(false)
      lastTripPath.current = buildPath({ tab: 'find', trip: s.trip })
    } else if (s.tab === 'find' && s.chargerId == null) {
      setTripTo(null)
      lastTripPath.current = ''
    }
  }
  const watchId = useRef<number | null>(null)
  const bestAccuracy = useRef<number>(Infinity) // smallest accuracy radius seen this locate cycle

  // Accept a GPS reading only if it's the first fix of this cycle or strictly
  // more accurate than the best so far. This refines the location as the fix
  // converges, then stops moving it on sub-metre jitter — so the list isn't
  // re-queried on every watchPosition tick. Re-tapping "locate" re-acquires.
  function acceptFix(p: GeolocationPosition, exact = false) {
    if (p.coords.accuracy >= bestAccuracy.current) return
    bestAccuracy.current = p.coords.accuracy
    const at: [number, number] = [p.coords.latitude, p.coords.longitude]
    setLocated(at)
    setSearchAt((prev) => (exact ? at : settle(prev, at)))
    setAccuracy(p.coords.accuracy)
  }

  // Live refinement: only nudges the location when accuracy improves.
  function startWatch() {
    if (watchId.current != null || !navigator.geolocation) return
    watchId.current = navigator.geolocation.watchPosition(
      (p) => acceptFix(p),
      () => {},
      { enableHighAccuracy: true, maximumAge: 10000 },
    )
  }

  // Get a fix now and start refining. An explicit locate (the header button) also
  // recenters the map; the automatic one on load does so unless a link was opened.
  function locate(explicit: boolean) {
    if (!navigator.geolocation) {
      setGeoNote('geo.notSupported')
      return
    }
    setGeoNote('geo.locating')
    bestAccuracy.current = Infinity // fresh cycle: re-acquire from scratch
    navigator.geolocation.getCurrentPosition(
      (p) => {
        acceptFix(p, explicit)
        setGeoNote('')
        if (explicit || (!deepLinked.current && !originRef.current)) {
          setOrigin(null)
          setFollowGeo(true)
          setGeoNonce((n) => n + 1)
        }
        startWatch()
      },
      (err) => {
        // Geolocation needs a secure context (HTTPS or localhost); a non-secure
        // origin or a denial both land here.
        setGeoNote(err.code === err.PERMISSION_DENIED ? 'geo.blocked' : 'geo.unavailable')
      },
      { enableHighAccuracy: true, timeout: 8000, maximumAge: 30000 },
    )
  }
  useEffect(() => {
    locate(false)
    return () => {
      if (watchId.current != null) navigator.geolocation.clearWatch(watchId.current)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  function pickOrigin(p: Place) {
    setOrigin({ lat: p.lat, lon: p.lon, label: shortPlace(p.label) })
    setOriginNonce((n) => n + 1)
    setOriginEdit(false)
    setGeoNote('')
  }

  // Name the starting point: the searched place, else the address of the tapped
  // point or live location (debounced; that changes only when the
  // visitor really is elsewhere, so this is low-volume).
  const own = atOwnLocation ? searchAt : null
  const [online, setOnline] = useState(0) // bumps when the connection is back
  useEffect(() => {
    const on = () => setOnline((n) => n + 1)
    window.addEventListener('online', on)
    return () => window.removeEventListener('online', on)
  }, [])
  const [nameLat, nameLon] = origin ? [origin.lat, origin.lon] : (own ?? [null, null])
  useEffect(() => {
    if (origin || nameLat == null) setOriginLabel(origin?.label ?? '') // a better fix keeps the old name meanwhile
    if (origin?.label || nameLat == null || nameLon == null) return
    const ctrl = new AbortController()
    const h = setTimeout(() => {
      reverseGeocode(nameLat, nameLon, ctrl.signal).then(setOriginLabel).catch(() => {})
    }, 400)
    return () => {
      clearTimeout(h)
      ctrl.abort()
    }
  }, [origin?.label, nameLat, nameLon, online])

  // Esc closes the fly-out nav.
  useEffect(() => {
    if (!menuOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setMenuOpen(false)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [menuOpen])

  return (
    <div className="app">
      <header className="topbar">
        <button
          className="brand brand-btn"
          aria-haspopup="menu"
          aria-expanded={menuOpen}
          onClick={() => setMenuOpen((o) => !o)}
        >
          <svg viewBox="0 0 512 512" aria-hidden><path d="M286 64 134 296h92l-40 152 192-248h-96z" fill="#15803d" /></svg>
          Charging
          <span className="brand-caret" aria-hidden>▾</span>
        </button>
        {menuOpen && (
          <>
            <div className="nav-backdrop" onClick={() => setMenuOpen(false)} />
            <div className="navmenu" role="menu">
              <button role="menuitem" className={tab === 'find' ? 'active' : ''} onClick={() => { setTab('find'); setMenuOpen(false) }}>{t('nav.find')}</button>
              <button role="menuitem" className={tab === 'chargers' ? 'active' : ''} onClick={() => { setTab('chargers'); setMenuOpen(false) }}>{t('nav.chargers')}</button>
              <button role="menuitem" className={tab === 'insights' ? 'active' : ''} onClick={() => { setTab('insights'); setMenuOpen(false) }}>{t('nav.insights')}</button>
              <button role="menuitem" className={tab === 'status' ? 'active' : ''} onClick={() => { setTab('status'); setMenuOpen(false) }}>{t('nav.status')}</button>
              <button role="menuitem" onClick={() => { setShowSettings(true); setMenuOpen(false) }}>{t('settings.title')}</button>
              <div className="navmenu-sep" />
              <a role="menuitem" href={`${API_BASE}/docs`} target="_blank" rel="noreferrer" onClick={() => setMenuOpen(false)}>{t('nav.apiDocs')}</a>
              <a role="menuitem" href={GITHUB_URL} target="_blank" rel="noreferrer" onClick={() => setMenuOpen(false)}>GitHub</a>
            </div>
          </>
        )}
        {/* The find controls share the top row with the brand/menu button. The
            navigation, settings and links all live in the fly-out menu now (on
            every screen size), so the bar stays a single compact row. */}
        {tab === 'find' && (
          <div className="topctrls">
            <button className="chip" onClick={() => { setOriginEdit(false); locate(true) }} title={t('geo.locate')} aria-label={t('geo.locate')}>📍</button>
            {originEdit || !(origin || own) ? (
              <PlaceSearch
                placeholder={t('trip.addOrigin')}
                autoFocus={originEdit}
                onEdit={() => setOriginEdit(true)}
                onCancel={() => setOriginEdit(false)}
                onSet={pickOrigin}
              />
            ) : (
              <button className="chip loc-chip" onClick={() => setOriginEdit(true)} title={t('trip.changeOrigin')}>
                {originLabel || t('trip.origin')}
              </button>
            )}
            {tripTo ? (
              <span className="chip dest-chip">
                <span className="dest-name">🏁 {shortPlace(tripTo.label) || `${tripTo.lat.toFixed(4)}, ${tripTo.lon.toFixed(4)}`}</span>
                <button className="dest-x" onClick={() => setTripTo(null)} aria-label={t('trip.clear')}>✕</button>
              </span>
            ) : (
              <PlaceSearch placeholder={t('trip.addDestination')} onSet={setTripTo} />
            )}
            {(() => {
              const n =
                (filters.available ? 1 : 0) +
                (filters.plugCompatible ? 1 : 0) +
                (filters.minPower ? 1 : 0) +
                (filters.plug ? 1 : 0) +
                (filters.includePrivate ? 1 : 0)
              return (
                <button
                  className={`chip filters-chip ${n ? 'on' : ''}`}
                  aria-expanded={filtersOpen}
                  onClick={() => setFiltersOpen((o) => !o)}
                >
                  {t('filters.title')}{n ? ` · ${n}` : ''} {filtersOpen ? '▾' : '▸'}
                </button>
              )
            })()}
          </div>
        )}
      </header>

      {/* Energy + Speed (ProfileBar) and the filter chips fold away by default
          to keep the header small; the Filters toggle in the top row reveals
          them. The geo note also drops below the bar. */}
      {tab === 'find' && (filtersOpen || geoNote) && (
        <div className="controls">
          {filtersOpen && (
            <div className="filter-panel">
              <ProfileBar car={settings.car} charge={settings.charge} onCharge={(charge) => patchSettings({ charge })} />
              <FilterBarInline filters={filters} setFilters={setFilters} carPlugs={settings.car.plugs} />
            </div>
          )}
          {geoNote && <div className="geo-note">{t(geoNote)}</div>}
        </div>
      )}

      {tab === 'find' ? (
        <FindPage
          fallbackCenter={located ?? DEFAULT_CENTER}
          located={located}
          searchAt={searchAt}
          accuracy={accuracy}
          geoNonce={geoNonce}
          followGeo={followGeo}
          manualOrigin={origin}
          originNonce={originNonce}
          onPickOrigin={(lat, lon) => { setOrigin({ lat, lon }); setOriginEdit(false); setGeoNote('') }}
          onOwnLocation={setAtOwnLocation}
          route={route}
          routeNonce={routeNonce}
          onCenter={onCenter}
          onOpenCharger={onOpenCharger}
          onCloseCharger={onCloseCharger}
          settings={settings}
          filters={filters}
          tripTo={tripTo}
          tripPath={tripPath}
          onSetTrip={setTripTo}
          onClearTrip={() => setTripTo(null)}
        />
      ) : tab === 'insights' ? (
        <Suspense fallback={<div className="insights"><div className="state"><div className="spinner" />{t('insights.loading')}</div></div>}>
          <InsightsPage />
        </Suspense>
      ) : tab === 'chargers' ? (
        <Suspense fallback={<div className="chargers-page"><div className="state"><div className="spinner" />{t('chargers.loading')}</div></div>}>
          <ChargersPage />
        </Suspense>
      ) : tab === 'admin' ? (
        <Suspense fallback={<div className="admin-page"><div className="state"><div className="spinner" />…</div></div>}>
          <AdminAnalyticsPage />
        </Suspense>
      ) : (
        <Suspense fallback={<div className="status-page"><div className="state"><div className="spinner" />{t('status.loading')}</div></div>}>
          <StatusPage />
        </Suspense>
      )}

      {showSettings && (
        <SettingsPanel
          settings={settings}
          onChange={patchSettings}
          theme={theme}
          onTheme={setTheme}
          onClose={() => setShowSettings(false)}
        />
      )}
    </div>
  )
}

// FilterBar renders its own .filters row; here we only want the chips, so reuse
// it directly (the extra wrapper above hosts the Locate button alongside).
function FilterBarInline({ filters, setFilters, carPlugs }: { filters: Filters; setFilters: (f: Filters) => void; carPlugs?: string[] }) {
  return <FilterBar f={filters} onChange={setFilters} carPlugs={carPlugs} />
}

// Place search in the header, for the starting point and the destination. Looks
// the place up on submit only: Nominatim's usage policy forbids
// search-as-you-type. onCancel: left without picking anything.
function PlaceSearch({ placeholder, autoFocus, onSet, onEdit, onCancel }: {
  placeholder: string
  autoFocus?: boolean
  onSet: (p: Place) => void
  onEdit?: () => void
  onCancel?: () => void
}) {
  const { t } = useTranslation()
  const [q, setQ] = useState('')
  const [results, setResults] = useState<Place[] | null>(null) // null = not searched yet
  const [failed, setFailed] = useState(false)
  const ctrl = useRef<AbortController | null>(null)
  useEffect(() => () => ctrl.current?.abort(), [])
  function edit(v: string) {
    if (v) onEdit?.()
    ctrl.current?.abort()
    setQ(v)
    setResults(null)
    setFailed(false)
  }
  function submit(e: FormEvent) {
    e.preventDefault()
    if (q.trim().length < 3) return
    ctrl.current?.abort()
    const c = new AbortController()
    ctrl.current = c
    setFailed(false)
    geocode(q, c.signal)
      .then((r) => {
        if (!c.signal.aborted) setResults(r)
      })
      .catch(() => {
        if (c.signal.aborted) return
        setResults(null)
        setFailed(true)
      })
  }
  return (
    <form
      className="dest-search"
      role="search"
      onSubmit={submit}
      onKeyDown={(e) => {
        if (e.key !== 'Escape') return
        edit('')
        onCancel?.()
      }}
      onBlur={(e) => {
        if (!q && !e.currentTarget.contains(e.relatedTarget)) onCancel?.()
      }}
    >
      <input
        className="dest-input"
        value={q}
        onChange={(e) => edit(e.target.value)}
        enterKeyHint="search"
        autoFocus={autoFocus}
        placeholder={placeholder}
        aria-label={placeholder}
      />
      <button type="submit" className="dest-go" disabled={q.trim().length < 3} aria-label={t('trip.search')}>🔍</button>
      {failed && <div className="trip-results trip-none" role="status">{t('trip.searchFailed')}</div>}
      {results?.length === 0 && <div className="trip-results trip-none" role="status">{t('trip.noResults')}</div>}
      {results && results.length > 0 && (
        <ul className="trip-results">
          {results.map((r) => (
            <li key={`${r.lat},${r.lon}`}>
              <button
                type="button"
                onClick={() => {
                  onSet(r)
                  edit('')
                }}
              >
                {r.label}
              </button>
            </li>
          ))}
        </ul>
      )}
    </form>
  )
}
