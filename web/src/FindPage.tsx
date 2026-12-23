import { lazy, Suspense, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { api, loadFXRates, type Charger, type ClusterMember, type RouteGeometry } from './api'
import { MapView } from './MapView'
import { applyLive, asOffline, findCharger, isCluster, memberView, watchIds } from './cluster'
import { liveFeed, MAX_WATCH } from './live'
import { rankChargers } from './pricing'
import { type Place } from './geocode'
import type { NavState } from './url'
import type { Settings } from './settings'
import { isFree } from './rank'
import { distanceM, findSaved, saveSearch, type SavedSearch } from './saved'
import { AvailBadge, availOf, eur, km, plugLabel, priceOf, type Filters } from './ui'

const ChargerDetail = lazy(() => import('./ChargerDetail').then((m) => ({ default: m.ChargerDetail })))

// The list is the cheapest chargers in a generous region around the origin —
// deliberately NOT tied to the visible map area, so zooming/panning the map
// doesn't shrink or grow it.
const SEARCH_RADIUS_M = 50000
const CANDIDATE_POOL = 200 // nearest candidates fetched; the client ranks + trims
const RESULT_LIMIT = 50

// A shared /@lat,lon link shows that area. Your own position is only the search
// origin there if you are about this close to it (or ask to be located).
const NEAR_AREA_M = 10000
const QUIET_MOVE_M = 2000 // moved less than this: refresh the list without announcing it
const LOST_MS = 8000 // offline this long: say so
const SLOW_MS = 6000 // no answer yet: show a saved search meanwhile
const GIVE_UP_MS = 45000
const RETRY_MS = 20000

interface Viewport { lat: number; lon: number; radiusM: number }

export function FindPage(props: {
  fallbackCenter: [number, number] // used until geolocation / a URL center is known
  located: [number, number] | null // live geolocation, or null if unavailable
  searchAt: [number, number] | null // the same, without its small corrections: where to search
  accuracy: number | null // GPS accuracy radius (m), for the geolocated pin
  geoNonce: number // bumps on each explicit "Locate me"
  manualOrigin: { lat: number; lon: number } | null // starting point chosen by the visitor
  originNonce: number // bumps when it was searched by name, to show it on the map
  onPickOrigin: (lat: number, lon: number) => void
  onOwnLocation: (v: boolean) => void // whether the search is around the live location
  followGeo: boolean // search around the live location, wherever the map is
  route: NavState // current URL (center + open charger)
  routeNonce: number // bumps on load + back/forward, to (re)apply the URL
  onCenter: (c: { lat: number; lon: number; zoom: number }) => void
  onOpenCharger: (c: Charger) => void
  onCloseCharger: () => void
  settings: Settings // car + charging profile + detour weighting
  filters: Filters
  tripTo: Place | null // corridor destination (lifted to App so it shows in the header)
  tripPath: string // address of the trip, to share it
  onSetTrip: (p: Place) => void
  onClearTrip: () => void
}) {
  const { t } = useTranslation()
  const [vp, setVp] = useState<Viewport | null>(null)
  const [raw, setRaw] = useState<Charger[]>([]) // geo candidates from the server
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState(false)
  const [selectedId, setSelectedId] = useState<number | null>(null)
  // The open detail is a *snapshot* of the selected charger, not a lookup into
  // the live results — so it survives a query refresh that no longer includes it.
  const [detailCharger, setDetailCharger] = useState<Charger | null>(null)
  const [focusNonce, setFocusNonce] = useState(0)
  // Programmatic map recenter (applying a URL on load / back-forward).
  const [view, setView] = useState<{ to: [number, number]; zoom?: number } | null>(null)
  const [viewNonce, setViewNonce] = useState(0)
  const [expanded, setExpanded] = useState(false)
  const [openClusters, setOpenClusters] = useState<Record<number, boolean>>({})
  // Trip / corridor mode: a destination (props.tripTo, owned by App) turns the
  // list into "chargers along the way", ranked by price + deviation from route.
  const tripTo = props.tripTo
  const [route, setRoute] = useState<RouteGeometry | null>(null)
  const [routeNonce, setRouteNonce] = useState(0)

  // Set synchronously when a detail is (logically) open, so the map-move handler
  // never writes a /@center URL over a /charger/{id} URL during a recenter.
  const detailOpenRef = useRef(props.route.chargerId != null)
  // Identifies the latest open/close of a detail, so a slow charger fetch can't
  // reopen one that was closed (or replaced) meanwhile.
  const detailSeq = useRef(0)

  // Show a starting point that was searched by name.
  const lastOrigin = useRef(props.originNonce)
  useEffect(() => {
    if (props.originNonce === lastOrigin.current || !props.manualOrigin) return
    lastOrigin.current = props.originNonce
    setView({ to: [props.manualOrigin.lat, props.manualOrigin.lon], zoom: 14 })
    setViewNonce((n) => n + 1)
  }, [props.originNonce, props.manualOrigin])

  // The search origin: a searched place or manually-dropped pin wins, else live geolocation, else
  // the area the page opened on. It stays put while the map is panned; "Search
  // this area" moves it.
  const routeCenter = props.route.center
  const fallback: [number, number] = routeCenter ? [routeCenter.lat, routeCenter.lon] : props.fallbackCenter
  const [area] = useState<[number, number]>(fallback)
  const located = props.searchAt && (props.followGeo || distanceM(props.searchAt, area) < NEAR_AREA_M) ? props.searchAt : null
  const manualOrigin: [number, number] | null = props.manualOrigin ? [props.manualOrigin.lat, props.manualOrigin.lon] : null
  const origin: [number, number] = manualOrigin ?? located ?? area
  const hasFix = manualOrigin != null || located != null
  // A destination without a known start is not a route yet.
  const corridor = tripTo != null && hasFix
  const accuracyM = manualOrigin == null && located != null ? props.accuracy : null
  const ownLocation = manualOrigin == null && located != null
  const pin = ownLocation ? props.located : origin // the dot does follow every correction
  const { onOwnLocation } = props
  useEffect(() => onOwnLocation(ownLocation), [ownLocation, onOwnLocation])
  const oLat = origin[0]
  const oLon = origin[1]
  const radius = SEARCH_RADIUS_M

  // Latest values for the (nonce-keyed) URL-apply effect, without making them deps.
  const candidatesRef = useRef(raw)
  candidatesRef.current = raw
  const originRef = useRef(origin)
  originRef.current = origin

  // Without a connection the list shows what we have: `stale` from the moment the
  // connection is lost (or a saved search is shown) until the server answers.
  const [stale, setStale] = useState(false)
  const [dataAt, setDataAt] = useState(0) // when the server gave us the results shown
  const [retry, setRetry] = useState(0) // bumps to repeat the search in the background
  const lastRetry = useRef(0)
  const busy = useRef(false)
  const hasRoute = useRef(false)
  const shown = useRef<{ query: string; at: [number, number] } | null>(null) // the search on screen

  // Fetch the geo candidate pool from the server — only when the origin, radius
  // or filters change. Pricing/detour/ranking happens client-side below, so
  // tweaking the car / charging profile / detour never refetches.
  const [linked] = useState(routeCenter != null) // opened on an area
  const knownPlace = hasFix || linked
  useEffect(() => {
    const ctrl = new AbortController()
    let cancelled = false
    let answered = false
    const timers: number[] = []
    const f = props.filters
    const to = tripTo && corridor ? tripTo : null
    const query = {
      available: f.available,
      include_private: f.includePrivate,
      min_power: f.minPower || undefined,
      plug: f.plug || undefined,
    }
    const key = { lat: oLat, lon: oLon, to: to ? `${to.lat},${to.lon}` : '', filters: JSON.stringify(query) }

    // In the background: a repeat, or the same search from a little further on.
    const queryKey = key.to + key.filters
    const prev = shown.current
    const moved = ownLocation && prev?.query === queryKey && distanceM(prev.at, [oLat, oLon]) < QUIET_MOVE_M
    const quiet = retry !== lastRetry.current || moved
    lastRetry.current = retry

    const show = (s: SavedSearch, fromSaved: boolean) => {
      setRaw(s.results)
      shown.current = { query: queryKey, at: [oLat, oLon] }
      setRoute(s.route)
      if (s.route && !(quiet && hasRoute.current)) setRouteNonce((n) => n + 1)
      hasRoute.current = s.route != null
      setDataAt(s.at)
      setStale(fromSaved)
      setError(false)
      setLoading(false)
    }
    const showSaved = async () => {
      const s = await findSaved(key, !knownPlace)
      if (cancelled || answered) return true
      if (!s) return false
      show(s, true)
      if (!knownPlace && !quiet) {
        setView({ to: [s.lat, s.lon] })
        setViewNonce((n) => n + 1)
      }
      return true
    }

    const search = async () => {
      if (!quiet) {
        hasRoute.current = false
        shown.current = null
        setLoading(true)
        setError(false)
      }
      busy.current = true
      timers.push(window.setTimeout(() => void showSaved(), SLOW_MS), window.setTimeout(() => ctrl.abort(), GIVE_UP_MS))
      try {
        const r = to
          ? await api.alongRoute({ from_lat: oLat, from_lon: oLon, to_lat: to.lat, to_lon: to.lon, buffer: 4000, limit: 80, ...query }, ctrl.signal)
          : { route: null, ...(await api.nearby({ lat: oLat, lon: oLon, radius, limit: CANDIDATE_POOL, ...query }, ctrl.signal)) }
        if (cancelled) return
        answered = true
        const s = { ...key, at: Date.now(), results: r.results, route: r.route }
        show(s, false)
        if (knownPlace) void saveSearch(s)
      } catch {
        if (cancelled || (await showSaved())) return
        setRaw([]) // nothing that answers this search
        shown.current = null
        setRoute(null)
        hasRoute.current = false
        setError(true)
        setLoading(false)
      } finally {
        if (!cancelled) busy.current = false // else the next search owns it
        timers.forEach(clearTimeout)
      }
    }
    timers.push(window.setTimeout(() => void search(), 300))
    return () => {
      cancelled = true
      busy.current = false
      timers.forEach(clearTimeout)
      ctrl.abort()
    }
  }, [oLat, oLon, radius, props.filters, tripTo, corridor, knownPlace, ownLocation, retry])

  // Losing the connection for a few seconds is not worth mentioning. Once it is
  // back, or while we are stuck without, search again.
  useEffect(() => {
    let timer: number | undefined
    const lost = () => {
      clearTimeout(timer)
      timer = window.setTimeout(() => setStale(true), LOST_MS)
    }
    const back = () => {
      clearTimeout(timer)
      setRetry((n) => n + 1)
    }
    if (!navigator.onLine) lost()
    window.addEventListener('offline', lost)
    window.addEventListener('online', back)
    return () => {
      clearTimeout(timer)
      window.removeEventListener('offline', lost)
      window.removeEventListener('online', back)
    }
  }, [])
  const stuck = stale || error
  useEffect(() => {
    if (!stuck) return
    const id = window.setInterval(() => {
      if (!document.hidden && !busy.current) setRetry((n) => n + 1)
    }, RETRY_MS)
    return () => clearInterval(id)
  }, [stuck])

  // Exchange rates arrive after the first results; re-price when they do.
  const [fxReady, setFxReady] = useState(false)
  useEffect(() => {
    let alive = true
    void loadFXRates().then((r) => alive && setFxReady(r != null))
    return () => {
      alive = false
    }
  }, [retry])

  // Price + detour + rank entirely on the client; re-ranks instantly when the
  // car / charging profile / detour settings change (no network round-trip).
  // "Fits my car" narrows the pool to plugs the selected car accepts.
  const ranked = useMemo(() => {
    const plugs = props.settings.car.plugs
    const pool =
      props.filters.plugCompatible && plugs && plugs.length > 0
        ? raw.filter((c) => plugs.includes(c.plug_type))
        : raw
    return rankChargers(pool, props.settings, new Date(), RESULT_LIMIT)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [raw, props.settings, props.filters.plugCompatible, fxReady])
  const chargers = useMemo(() => (stale ? ranked.map(asOffline) : ranked), [ranked, stale])

  const listed = useMemo(() => chargers.filter((c) => !isFree(c)), [chargers])
  const free = useMemo(() => chargers.filter(isFree), [chargers])
  const [freeOpen, setFreeOpen] = useState(false)
  const showFree = freeOpen || listed.length === 0

  // Live availability: watch the rows on show, including every charger inside a
  // cluster, plus an open detail, and patch statuses in place as the server
  // pushes changes. Re-sends the watch list only when the set of ids changes.
  const detailId = detailCharger?.id
  const watchKey = useMemo(() => {
    const ids = watchIds(chargers, MAX_WATCH - 1)
    if (detailId != null && !ids.includes(detailId)) ids.push(detailId)
    return ids.join(',')
  }, [chargers, detailId])
  useEffect(() => {
    liveFeed.watch(watchKey ? watchKey.split(',').map(Number) : [])
  }, [watchKey])
  useEffect(() => () => liveFeed.watch([]), [])
  useEffect(
    () =>
      liveFeed.subscribe((updates) => {
        setRaw((prev) => applyLive(prev, updates))
        setDetailCharger((prev) => (prev ? applyLive([prev], updates)[0] : prev))
      }),
    [],
  )

  // Refresh the open detail's data from new results, but keep the snapshot if
  // the charger isn't in the latest set. A detail opened on a whole cluster stays
  // the cluster; one opened on a member stays that member.
  useEffect(() => {
    setDetailCharger((prev) => {
      if (!prev) return null
      const next = isCluster(prev) ? chargers.find((c) => c.id === prev.id) : findCharger(chargers, prev.id)
      return next ?? prev
    })
  }, [chargers])

  // What the detail shows: always priced for the user's own session, also when it
  // was opened from a link and never went through the list's ranking.
  const detail = useMemo(
    () => (detailCharger ? rankChargers([stale ? asOffline(detailCharger) : detailCharger], props.settings, new Date(), 1)[0] : null),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [detailCharger, stale, props.settings, fxReady],
  )

  // Apply the URL to the map + open charger on load and on back/forward.
  useEffect(() => {
    const seq = ++detailSeq.current
    if (props.route.center) {
      setView({ to: [props.route.center.lat, props.route.center.lon], zoom: props.route.center.zoom })
      setViewNonce((n) => n + 1)
    }
    const id = props.route.chargerId
    if (id == null) {
      detailOpenRef.current = false
      setDetailCharger(null)
      setSelectedId(null)
      return
    }
    detailOpenRef.current = true
    setSelectedId(id)
    const inList = findCharger(candidatesRef.current, id)
    if (inList) {
      setDetailCharger(inList)
      setFocusNonce((n) => n + 1)
    } else {
      api
        .charger(id, originRef.current[0], originRef.current[1], props.settings.car.usableKWh, props.settings.car.consumptionKWh100)
        .then((c) => {
          if (seq !== detailSeq.current) return
          setDetailCharger(c)
          setView({ to: [c.lat, c.lon] })
          setViewNonce((n) => n + 1)
        })
        .catch(() => {})
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [props.routeNonce])

  function select(id: number, charger?: Charger) {
    const c = charger ?? chargers.find((x) => x.id === id) ?? null
    detailSeq.current++
    detailOpenRef.current = true
    setSelectedId(id)
    setDetailCharger(c)
    setFocusNonce((n) => n + 1)
    if (c) props.onOpenCharger(c)
  }
  // Open one charger inside a cluster; no round-trip needed.
  function selectMember(rep: Charger, m: ClusterMember) {
    select(m.id, memberView(rep, m))
  }
  function closeDetail() {
    detailSeq.current++
    detailOpenRef.current = false
    setDetailCharger(null)
    setSelectedId(null)
    props.onCloseCharger()
  }

  function onViewport(lat: number, lon: number, radiusM: number, zoom: number) {
    setVp({ lat, lon, radiusM })
    // Reflect the map position in the URL — but not while a charger detail owns
    // the URL (/charger/{id}).
    if (!detailOpenRef.current) props.onCenter({ lat, lon, zoom })
  }

  // Focus the map on the open charger (from the snapshot, so it's always known).
  const focus: [number, number] | null = detailCharger ? [detailCharger.lat, detailCharger.lon] : null
  // Keep the selected charger's marker on the map even if it left the results.
  // The pins show prices, so they stay as they are when the connection is lost.
  const mapChargers =
    detail && !ranked.some((c) => c.id === detail.id) ? [...ranked, detail] : ranked

  const routeLine = useMemo(() => (route ? route.points.map((p) => [p.lat, p.lon] as [number, number]) : null), [route])
  // Offered once the map has moved well away from where the list was searched.
  const canSearchArea = !tripTo && vp != null && distanceM([vp.lat, vp.lon], origin) > Math.max(1000, vp.radiusM / 2)

  const renderRow = (c: Charger) => {
    const cluster = isCluster(c)
    const open = cluster && openClusters[c.id]
    return (
      <div key={c.id} className="row-group">
        <button
          className={`row ${c.id === selectedId ? 'sel' : ''}`}
          aria-expanded={cluster ? !!open : undefined}
          onClick={() => (cluster ? setOpenClusters((m) => ({ ...m, [c.id]: !m[c.id] })) : select(c.id))}
        >
          <span className="price">
            {eur(priceOf(c))}
            {c.price_via && <span className="price-via">{c.price_estimated ? '≈' : ''} {c.price_via}</span>}
          </span>
          <span>
            <div className="name">{c.name || c.cpo_id}</div>
            <div className="sub">
              {c.power_kw} kW {c.current_type} · {plugLabel(c.plug_type)} · {km(c.distance_m)}
              {c.detour_eur != null && c.detour_eur > 0 && <span className="detour"> · +{eur(c.detour_eur)} {t('find.detour')}</span>}
              {c.avoid && <span className="flag-badge"> · ⚠ {t('report.flagged')}</span>}
            </div>
          </span>
          <span className="right">
            {cluster ? (
              <span className="cluster-count">
                {stale ? <AvailBadge a="unknown" /> : <><span className="free">{c.group_available ?? 0}</span>/{c.group_total} {t('find.free')}</>}
                <span className="chev">{open ? '▾' : '▸'}</span>
              </span>
            ) : (
              <AvailBadge a={availOf(c)} />
            )}
          </span>
        </button>
        {open && (
          <div className="members">
            {(c.members ?? []).map((m: ClusterMember) => (
              <button key={m.id} className="member-row" onClick={() => selectMember(c, m)}>
                <span className="member-id">{m.evse_uid || `#${m.id}`}</span>
                <span className={`badge ${m.status === 'unknown' ? 'unknown' : m.status === 'free' ? 'free' : 'busy'}`}>
                  {t(`avail.${m.status === 'free' ? 'free' : m.status === 'busy' ? 'busy' : 'unknown'}`)}
                </span>
              </button>
            ))}
          </div>
        )}
      </div>
    )
  }

  return (
    <div className="find">
      <MapView
        initial={fallback}
        initialZoom={routeCenter?.zoom}
        recenterTo={props.located}
        recenterNonce={props.geoNonce}
        viewTo={view?.to ?? null}
        viewZoom={view?.zoom}
        viewNonce={viewNonce}
        focus={focus}
        focusNonce={focusNonce}
        origin={pin}
        showOrigin={hasFix}
        accuracyM={accuracyM}
        chargers={mapChargers}
        selectedId={selectedId}
        onSelect={select}
        onViewport={onViewport}
        onPick={props.onPickOrigin}
        route={routeLine}
        dest={tripTo ? [tripTo.lat, tripTo.lon] : null}
        routeNonce={routeNonce}
      />

      {canSearchArea ? (
        <button className="map-hint map-search" onClick={() => props.onPickOrigin(vp.lat, vp.lon)}>{t('find.searchArea')}</button>
      ) : (
        !hasFix && <div className="map-hint">{t('find.tapHint')}</div>
      )}

      <div className={`sheet ${expanded ? 'expanded' : ''}`}>
        <div className="handle"><button aria-label="toggle list" onClick={() => setExpanded((e) => !e)} /></div>
        {/* Over the map, not in the list: coming and going must not move the rows. */}
        {stale && chargers.length > 0 && <div className="offline-note" role="status">{t('find.offline', { time: clock(dataAt) })}</div>}
        <div className="sheet-head">
          <h2>{loading ? t('find.searching') : t('find.chargers', { count: listed.length })}</h2>
          {tripTo ? (
            <TripSummary route={route} settings={props.settings} needOrigin={!corridor} path={props.tripPath} />
          ) : (
            <span className="muted">{t('find.cheapestFirst')}</span>
          )}
        </div>
        <div className="list">
          {error && <div className="state">{t('find.loadError')}</div>}
          {!error && !loading && chargers.length === 0 && (
            <div className="state">{props.filters.available ? t('find.emptyAvailable') : t('find.empty')}</div>
          )}
          {free.length > 0 && (
            <div className="free-group">
              <button type="button" className="free-head" aria-expanded={showFree} onClick={() => setFreeOpen((o) => !o)}>
                {t('find.freeClaimed', { count: free.length })}
                <span className="chev">{showFree ? '▾' : '▸'}</span>
              </button>
              {showFree && (
                <>
                  <p className="caveat">{t('find.freeNote')}</p>
                  {free.map(renderRow)}
                </>
              )}
            </div>
          )}
          {listed.map(renderRow)}
          {chargers.length > 0 && <p className="caveat">{t('find.caveat')}</p>}
        </div>
      </div>

      {detail && (
        <Suspense fallback={null}>
          <ChargerDetail charger={detail} onClose={closeDetail} />
        </Suspense>
      )}
    </div>
  )
}

// The time of day, with the date when that isn't today.
function clock(at: number): string {
  const d = new Date(at)
  const time: Intl.DateTimeFormatOptions = { hour: '2-digit', minute: '2-digit' }
  return d.toDateString() === new Date().toDateString()
    ? d.toLocaleTimeString([], time)
    : d.toLocaleString([], { day: 'numeric', month: 'short', ...time })
}

// Trip summary in the list heading: when a destination is set (chosen from the
// header search), shows trip distance/time and whether it fits the car's range.
// The destination input + chip now live in the header (App), not here.
function TripSummary({ route, settings, needOrigin, path }: { route: RouteGeometry | null; settings: Settings; needOrigin: boolean; path: string }) {
  const { t } = useTranslation()
  const [copied, setCopied] = useState(false)
  // An installed app has no address bar to copy from.
  async function share() {
    const url = window.location.origin + path
    try {
      if (navigator.share) await navigator.share({ url })
      else {
        await navigator.clipboard.writeText(url)
        setCopied(true)
        window.setTimeout(() => setCopied(false), 2000)
      }
    } catch {
      /* closed the share sheet, or no clipboard access */
    }
  }
  const tripKm = route ? Math.round(route.distance_m / 1000) : null
  const tripMin = route ? Math.round(route.duration_s / 60) : null
  const { usableKWh, consumptionKWh100 } = settings.car
  const rangeKm = Math.round((usableKWh / consumptionKWh100) * 100)
  const within = tripKm != null ? tripKm <= rangeKm : true
  return (
    <span className="muted">
      {t(needOrigin ? 'trip.needOrigin' : 'find.alongRoute')}
      {tripKm != null && (
        <>
          {' · '}
          {t('trip.distance', { km: tripKm, min: tripMin })}
          {' · '}
          <span className={within ? 'ok' : 'warn'}>{t('trip.range', { km: rangeKm })} {within ? '✓' : '⚠'}</span>
        </>
      )}
      {' · '}
      <button type="button" className="link" onClick={() => void share()}>{t(copied ? 'trip.copied' : 'trip.share')}</button>
    </span>
  )
}
