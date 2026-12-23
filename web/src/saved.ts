// The last searches, kept on the device so the list survives a lost connection.
// Prices hardly change in a few days; availability does, so what comes from here
// is shown with its time and without availability (see asOffline in cluster.ts).
// No runtime imports, so the tests can run it in Node.
import type { Charger, RouteGeometry } from './api'

export interface SearchKey {
  lat: number
  lon: number
  to: string // destination of a trip, '' for a search around a point
  filters: string // everything the server filtered on
}
export interface SavedSearch extends SearchKey {
  at: number // when the server answered
  results: Charger[]
  route: RouteGeometry | null
}

const CACHE = 'searches'
const KEEP = 10
const MAX_AGE_MS = 3 * 86400_000
const NEAR_M = 10_000

export function distanceM(a: [number, number], b: [number, number]): number {
  const rad = Math.PI / 180
  const dLat = (b[0] - a[0]) * rad
  const dLon = (b[1] - a[1]) * rad
  const h = Math.sin(dLat / 2) ** 2 + Math.cos(a[0] * rad) * Math.cos(b[0] * rad) * Math.sin(dLon / 2) ** 2
  return 12742000 * Math.asin(Math.sqrt(h))
}

/**
 * The saved search that answers `want` best: same destination and filters, and
 * starting close by. `anywhere` (the visitor's position is unknown) takes the
 * latest one instead.
 */
export function pickSaved(all: SavedSearch[], want: SearchKey, now: number, anywhere = false): SavedSearch | null {
  const away = (s: SavedSearch) => distanceM([s.lat, s.lon], [want.lat, want.lon])
  const ok = all.filter(
    (s) => s.to === want.to && s.filters === want.filters && now - s.at < MAX_AGE_MS && (anywhere || away(s) < NEAR_M),
  )
  if (ok.length === 0) return null
  if (anywhere) return ok.reduce((a, b) => (b.at > a.at ? b : a))
  const best = ok.reduce((a, b) => (away(b) < away(a) || (away(b) === away(a) && b.at > a.at) ? b : a))
  if (want.to || away(best) === 0) return best // along a route, distances are from the route
  const results = best.results
    .map((c) => ({ ...c, distance_m: distanceM([want.lat, want.lon], [c.lat, c.lon]) }))
    .sort((a, b) => a.distance_m - b.distance_m)
  return { ...best, results }
}

let recent: SavedSearch | null = null // also when the browser offers no storage

// Starting points within about 100 m share a place, so a GPS fix that gets more
// precise doesn't push out the other searches.
const keyOf = (s: SearchKey) =>
  `/saved-search/${encodeURIComponent(`${s.lat.toFixed(3)},${s.lon.toFixed(3)}|${s.to}|${s.filters}`)}`

export async function saveSearch(s: SavedSearch): Promise<void> {
  recent = s
  try {
    const cache = await caches.open(CACHE)
    await cache.put(keyOf(s), new Response(JSON.stringify(s)))
    const keys = await cache.keys() // oldest first
    await Promise.all(keys.slice(0, -KEEP).map((k) => cache.delete(k)))
  } catch {
    /* no storage, or full: the one in memory remains */
  }
}

export async function findSaved(want: SearchKey, anywhere = false): Promise<SavedSearch | null> {
  const all: SavedSearch[] = recent ? [recent] : []
  try {
    const cache = await caches.open(CACHE)
    for (const k of await cache.keys()) {
      const r = await cache.match(k)
      if (r) all.push(await r.json())
    }
  } catch {
    /* as above */
  }
  return pickSaved(all, want, Date.now(), anywhere)
}

const SETTLE_M = 150

/** The place to search after a new fix: the old one, unless we really are elsewhere. */
export function settle(prev: [number, number] | null, next: [number, number]): [number, number] {
  return prev && distanceM(prev, next) < SETTLE_M ? prev : next
}
