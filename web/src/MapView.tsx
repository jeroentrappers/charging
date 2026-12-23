import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { MutableRefObject } from 'react'
import { MapContainer, TileLayer, CircleMarker, Circle, Marker, Polyline, useMap, useMapEvents } from 'react-leaflet'
import L from 'leaflet'
import { track, type Charger } from './api'
import { priceColor, priceOf } from './ui'
import { hasVectorTiles, styleUrl } from './tiles'
import { CachedSource } from './tileCache'

// MapLibre (heavy, ~300 kB) is loaded on demand the first time a vector basemap
// is shown: register the pmtiles protocol (the style's openmaptiles source is
// pmtiles://…) and expose maplibregl to the maplibre-gl-leaflet binding, once.
let glReady: Promise<void> | null = null
function loadGL(): Promise<void> {
  if (!glReady) {
    glReady = (async () => {
      const [maplibre, pm] = await Promise.all([import('maplibre-gl'), import('pmtiles')])
      await import('maplibre-gl/dist/maplibre-gl.css')
      await import('@maplibre/maplibre-gl-leaflet')
      const maplibregl = maplibre.default
      const protocol = new pm.Protocol()
      maplibregl.addProtocol('pmtiles', (params, ctrl) => {
        // The style names the map file here first: read it through our cache.
        const url = params.url.slice('pmtiles://'.length)
        if (params.type === 'json' && !protocol.get(url)) {
          protocol.add(new pm.PMTiles(new CachedSource(url, pm.EtagMismatch)))
        }
        return protocol.tile(params, ctrl)
      })
      ;(window as unknown as { maplibregl?: unknown }).maplibregl = maplibregl
    })()
    // A failed load must not stick: let the next map try again.
    glReady.catch(() => {
      glReady = null
    })
  }
  return glReady
}

// Basemap: the self-hosted vector tiles (tiles.appmire.be, theme-matched) when a
// key is configured, rendered as a MapLibre GL layer *under* the Leaflet markers
// so the price pins / route / origin overlays are untouched. Falls back to raster
// OpenStreetMap otherwise (dev, no key, or when the vector map can't start: chunk
// or style unreachable, no WebGL).
// Track the effective theme (reflected on <html data-theme>) so the vector
// basemap can swap between the light/dark styles when the user toggles it.
function useDarkTheme(): boolean {
  const [dark, setDark] = useState(() =>
    typeof document !== 'undefined' && document.documentElement.dataset.theme === 'dark',
  )
  useEffect(() => {
    const el = document.documentElement
    const obs = new MutationObserver(() => setDark(el.dataset.theme === 'dark'))
    obs.observe(el, { attributes: true, attributeFilter: ['data-theme'] })
    return () => obs.disconnect()
  }, [])
  return dark
}

type GLLayer = L.Layer & { getMaplibreMap: () => { on: (event: string, fn: () => void) => void } }

function Basemap({ dark }: { dark: boolean }) {
  const map = useMap()
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    const retry = () => setFailed(false)
    window.addEventListener('online', retry)
    return () => window.removeEventListener('online', retry)
  }, [])
  useEffect(() => {
    if (!hasVectorTiles || failed) return
    let layer: GLLayer | null = null
    let cancelled = false
    loadGL().then(() => {
      if (cancelled) return
      layer = (L as unknown as { maplibreGL: (o: { style: string }) => GLLayer }).maplibreGL({
        style: styleUrl(dark),
      })
      layer.addTo(map)
      // Errors before the style is there mean no map at all; later ones are
      // single tiles.
      const gl = layer.getMaplibreMap()
      let styled = false
      gl.on('style.load', () => {
        styled = true
      })
      gl.on('error', () => {
        if (!styled && !cancelled) setFailed(true)
      })
    }).catch(() => {
      if (!cancelled) setFailed(true)
    })
    return () => {
      cancelled = true
      if (layer) map.removeLayer(layer)
    }
  }, [map, dark, failed])
  if (hasVectorTiles && !failed) return null
  return <TileLayer attribution="&copy; OpenStreetMap" url="https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png" />
}

// A color-coded price pill anchored on the charger's coordinate. Showing the
// price right on the map (not just a dot) makes the cheapest options pop before
// the user even reads the list.
// Memoised on plain values: a new icon makes Leaflet rebuild the pin's DOM, and
// the page re-renders on every pan.
const ChargerMarker = memo(function ChargerMarker(props: {
  id: number
  lat: number
  lon: number
  label: string
  color: string
  cls: string
  sel: boolean
  onClick: (id: number) => void
}) {
  const { id, lat, lon, label, color, cls, onClick } = props
  const position = useMemo<[number, number]>(() => [lat, lon], [lat, lon])
  const icon = useMemo(
    () =>
      L.divIcon({
        className: 'price-pin-icon',
        html: `<span class="${cls}" style="background:${color}">${label}</span>`,
        iconSize: [0, 0],
      }),
    [cls, color, label],
  )
  const handlers = useMemo(() => ({ click: () => onClick(id) }), [id, onClick])
  return <Marker position={position} icon={icon} zIndexOffset={props.sel ? 1000 : 0} eventHandlers={handlers} />
})

// Keeps Leaflet's internal size in sync when the map container resizes (the
// mobile split, orientation changes) — otherwise tiles grey out.
function AutoResize() {
  const map = useMap()
  useEffect(() => {
    const el = map.getContainer()
    const ro = new ResizeObserver(() => map.invalidateSize())
    ro.observe(el)
    return () => ro.disconnect()
  }, [map])
  return null
}

// Recenters when `nonce` changes (an explicit "Locate me"), so live geolocation
// updates move the pin without yanking the map while the user is panning.
function RecenterOnNonce({ to, nonce }: { to: [number, number] | null; nonce: number }) {
  const map = useMap()
  const last = useRef(nonce) // only a change recenters, not the first fix itself
  useEffect(() => {
    if (!to || nonce === last.current) return
    last.current = nonce
    map.setView(to, Math.max(map.getZoom(), 14))
  }, [to, nonce, map])
  return null
}

// Pans to the selected charger so it's centred and visible. Keeps the current
// zoom on purpose: zooming in would shrink the search radius, which re-runs the
// query narrower and can drop the very charger that was selected.
function FocusOn({ to, nonce }: { to: [number, number] | null; nonce: number }) {
  const map = useMap()
  const last = useRef(-1)
  useEffect(() => {
    if (!to || nonce === last.current) return
    last.current = nonce
    map.panTo(to, { duration: 0.4 })
  }, [to, nonce, map])
  return null
}

// Reports viewport center + radius (m) + zoom after the map settles, plus once
// on load.
function Viewport({ onChange }: { onChange: (lat: number, lon: number, radiusM: number, zoom: number) => void }) {
  const trackTimer = useRef<number | undefined>(undefined)
  const latest = useRef(onChange)
  latest.current = onChange
  const map = useMap()
  // Subscribed once, not per render: useMapEvents detaches changed handlers before
  // the effects of a render run, and lost the move that RecenterOnNonce makes in
  // one of them. The URL then kept naming the area the page opened on.
  useEffect(() => {
    const emit = () => {
      const c = map.getCenter()
      const r = c.distanceTo(map.getBounds().getNorthEast())
      latest.current(c.lat, c.lng, Math.min(Math.round(r), 50000), map.getZoom())
    }
    const onMoveEnd = () => {
      emit()
      // Debounce so a pan/zoom gesture records one map_move, not a burst.
      window.clearTimeout(trackTimer.current)
      trackTimer.current = window.setTimeout(() => track('map_move', { zoom: map.getZoom() }), 1200)
    }
    map.on('moveend', onMoveEnd)
    emit()
    return () => {
      map.off('moveend', onMoveEnd)
    }
  }, [map])
  return null
}

// Sets the view (center + zoom) when `nonce` changes — used to apply a URL/route
// (deep link, back/forward) to the map.
function SetViewOnNonce({ to, zoom, nonce }: { to: [number, number] | null; zoom?: number; nonce: number }) {
  const map = useMap()
  const last = useRef(-1)
  useEffect(() => {
    if (!to || nonce === last.current) return
    last.current = nonce
    map.setView(to, zoom ?? map.getZoom())
  }, [to, zoom, nonce, map])
  return null
}

// Fits the map to the whole trip route when it (re)loads.
function FitRoute({ route, nonce }: { route: [number, number][] | null; nonce: number }) {
  const map = useMap()
  const last = useRef(-1)
  useEffect(() => {
    if (!route || route.length < 2 || nonce === last.current) return
    last.current = nonce
    map.fitBounds(route as L.LatLngBoundsLiteral, { padding: [40, 40] })
  }, [route, nonce, map])
  return null
}

// A click on the map background (not on a charger) drops the origin pin.
function MapClicker({ onPick, markerClick }: { onPick: (lat: number, lon: number) => void; markerClick: MutableRefObject<number> }) {
  useMapEvents({
    click(e) {
      // Ignore the map click that fires right after a charger marker click.
      if (Date.now() - markerClick.current < 150) return
      onPick(e.latlng.lat, e.latlng.lng)
    },
  })
  return null
}

export function MapView(props: {
  initial: [number, number]
  initialZoom?: number
  recenterTo: [number, number] | null
  recenterNonce: number
  focus: [number, number] | null
  focusNonce: number
  viewTo: [number, number] | null
  viewZoom?: number
  viewNonce: number
  origin: [number, number] | null
  showOrigin: boolean
  accuracyM: number | null
  chargers: Charger[]
  selectedId: number | null
  onSelect: (id: number) => void
  onViewport: (lat: number, lon: number, radiusM: number, zoom: number) => void
  onPick: (lat: number, lon: number) => void
  route?: [number, number][] | null // trip route polyline (lat,lon)
  dest?: [number, number] | null // trip destination
  routeNonce?: number // bumps when a new route loads, to fit bounds
}) {
  const markerClick = useRef(0)
  const onSelect = useRef(props.onSelect)
  onSelect.current = props.onSelect
  const onMarker = useCallback((id: number) => {
    markerClick.current = Date.now()
    onSelect.current(id)
  }, [])
  const dark = useDarkTheme()
  const [min, max] = useMemo(() => {
    const ps = props.chargers.map(priceOf).filter((p): p is number => p != null && p > 0) // zero is not a price to compare with
    return ps.length ? [Math.min(...ps), Math.max(...ps)] : [0, 0]
  }, [props.chargers])

  return (
    <div className="map">
      <MapContainer center={props.initial} zoom={props.initialZoom ?? 13} zoomControl={false} style={{ height: '100%' }}>
        <Basemap dark={dark} />
        <AutoResize />
        <RecenterOnNonce to={props.recenterTo} nonce={props.recenterNonce} />
        <SetViewOnNonce to={props.viewTo} zoom={props.viewZoom} nonce={props.viewNonce} />
        <FocusOn to={props.focus} nonce={props.focusNonce} />
        <Viewport onChange={props.onViewport} />
        <MapClicker onPick={props.onPick} markerClick={markerClick} />
        <FitRoute route={props.route ?? null} nonce={props.routeNonce ?? 0} />

        {/* Trip route + destination */}
        {props.route && props.route.length > 1 && (
          <Polyline positions={props.route} pathOptions={{ color: '#2563eb', weight: 5, opacity: 0.65 }} />
        )}
        {props.dest && (
          <Marker
            position={props.dest}
            icon={L.divIcon({ className: 'price-pin-icon', html: '<span class="dest-pin">🏁</span>', iconSize: [0, 0] })}
            zIndexOffset={500}
          />
        )}

        {/* Origin ("you are here" / chosen point) — anchored to coordinates, so
            it pans with the map. Distances are measured from here. */}
        {props.showOrigin && props.origin && (
          <>
            {props.accuracyM != null && props.accuracyM > 0 ? (
              // Real-world GPS accuracy radius (metres) — scales with zoom.
              <Circle center={props.origin} radius={props.accuracyM} pathOptions={{ color: '#2563eb', weight: 1, opacity: 0.4, fillColor: '#2563eb', fillOpacity: 0.12 }} />
            ) : (
              <CircleMarker center={props.origin} radius={18} pathOptions={{ stroke: false, fillColor: '#2563eb', fillOpacity: 0.15 }} />
            )}
            <CircleMarker center={props.origin} radius={8} pathOptions={{ color: '#fff', weight: 3, fillColor: '#2563eb', fillOpacity: 1 }} />
          </>
        )}

        {props.chargers.map((c) => {
          const sel = c.id === props.selectedId
          const p = priceOf(c)
          return (
            <ChargerMarker
              key={c.id}
              id={c.id}
              lat={c.lat}
              lon={c.lon}
              label={p == null ? '–' : `€${Math.round(p)}`}
              color={priceColor(p || null, min, max)}
              cls={['price-pin', sel && 'sel', c.avoid && 'avoid', c.availability_stale && 'stale'].filter(Boolean).join(' ')}
              sel={sel}
              onClick={onMarker}
            />
          )
        })}
      </MapContainer>
    </div>
  )
}
