// Beautiful, shareable URLs that mirror in-app navigation. No router dependency
// — just the History API. Schemes:
//   /                          find, default view
//   /@51.05432,3.72500,13z     find, map centred here at zoom 13
//   /charger/3019/markt-gent   find, charger 3019 detail open (slug is decorative)
//   /trip/Leuven@50.88214,4.71464/Namur@50.46653,4.86619
//                              find, chargers along the way; without the first
//                              part the trip starts at the visitor's own location
//   /insights                  insights tab
//   /chargers                  explorer table of all chargers
//   /status                    source-health status page

export interface TripPoint { label: string; lat: number; lon: number }
export interface Trip { from?: TripPoint; to: TripPoint } // no from: the visitor's own location

export interface NavState {
  tab: 'find' | 'insights' | 'status' | 'chargers' | 'admin'
  center?: { lat: number; lon: number; zoom: number }
  chargerId?: number
  chargerSlug?: string
  trip?: Trip
}

// slugify makes a short, readable, URL-safe label from a charger name.
export function slugify(s: string): string {
  return s
    .toLowerCase()
    .normalize('NFKD')
    .replace(/[̀-ͯ]/g, '') // strip accents
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 40)
    .replace(/-+$/g, '')
}

const atRe = /^\/@(-?\d+(?:\.\d+)?),(-?\d+(?:\.\d+)?),(\d+(?:\.\d+)?)z?$/
const chargerRe = /^\/charger\/(\d+)(?:\/([^/]*))?$/

// Names keep their accents and read well: spaces become +, as in a search.
function tripPart(p: TripPoint): string {
  const name = p.label.replace(/[/\\\s]+/g, ' ').trim().slice(0, 80)
  let enc = ''
  try {
    enc = encodeURIComponent(name).replace(/%20/g, '+').replace(/%2C/g, ',')
  } catch {
    /* half a surrogate pair: leave the name out */
  }
  return `${enc}@${p.lat.toFixed(5)},${p.lon.toFixed(5)}`
}

function parseTripPart(s: string): TripPoint | null {
  const m = /^(.*)@(-?\d+(?:\.\d+)?),(-?\d+(?:\.\d+)?)$/.exec(s)
  if (!m) return null
  const lat = Number(m[2])
  const lon = Number(m[3])
  if (Math.abs(lat) > 90 || Math.abs(lon) > 180) return null
  let label = ''
  try {
    label = decodeURIComponent(m[1].replace(/\+/g, ' ')).slice(0, 80)
  } catch {
    /* badly encoded: the position is what counts */
  }
  return { label, lat, lon }
}

function parseTrip(pathname: string): Trip | null {
  if (!pathname.startsWith('/trip/')) return null
  // Some apps escape the @ and commas of a link they pass on.
  const parts = pathname.slice(6).replace(/\/$/, '').split('/').map((s) => parseTripPart(s.replace(/%40(?=[^@]*$)/i, '@').replace(/%2C/gi, ',')))
  if (parts.length === 1 && parts[0]) return { to: parts[0] }
  if (parts.length === 2 && parts[0] && parts[1]) return { from: parts[0], to: parts[1] }
  return null
}

export function parseUrl(pathname: string): NavState {
  const trip = parseTrip(pathname)
  if (trip) return { tab: 'find', trip }
  let p = pathname
  try {
    p = decodeURIComponent(pathname)
  } catch {
    /* keep raw */
  }
  if (p === '/insights') return { tab: 'insights' }
  if (p === '/status') return { tab: 'status' }
  if (p === '/chargers') return { tab: 'chargers' }
  if (p === '/admin') return { tab: 'admin' }

  const cm = chargerRe.exec(p)
  if (cm) return { tab: 'find', chargerId: Number(cm[1]), chargerSlug: cm[2] || undefined }

  const am = atRe.exec(p)
  if (am) {
    return { tab: 'find', center: { lat: Number(am[1]), lon: Number(am[2]), zoom: Number(am[3]) } }
  }
  return { tab: 'find' }
}

export function buildPath(s: NavState): string {
  if (s.tab === 'insights') return '/insights'
  if (s.tab === 'status') return '/status'
  if (s.tab === 'chargers') return '/chargers'
  if (s.tab === 'admin') return '/admin'
  if (s.chargerId != null) {
    const slug = s.chargerSlug ? slugify(s.chargerSlug) : ''
    return slug ? `/charger/${s.chargerId}/${slug}` : `/charger/${s.chargerId}`
  }
  if (s.trip) return '/trip/' + (s.trip.from ? tripPart(s.trip.from) + '/' : '') + tripPart(s.trip.to)
  if (s.center) {
    return `/@${s.center.lat.toFixed(5)},${s.center.lon.toFixed(5)},${Math.round(s.center.zoom)}z`
  }
  return '/'
}
