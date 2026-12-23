// Keeps the map pieces that were viewed, for use without a connection. The map is
// one big PMTiles file read in byte ranges, which neither the service worker's
// caches nor (reliably) the HTTP cache can hold, so they are kept here.
//
// Every piece is stored under the version of the file it came from. The tile
// server doesn't let us read its ETag, so the file's total size stands in: a
// rebuilt map has another one.
import type { RangeResponse, Source } from 'pmtiles'

const HEADER = 'map-header'
const INDEX = 'map-index' // directories: small, and needed to find any tile
const TILES = 'map-tiles'
const LIMITS: Record<string, number> = { [INDEX]: 300, [TILES]: 600 } // about 30 MB
const TRIM_EVERY = 50
const HEADER_WAIT_MS = 4000

type Mismatch = new (message: string) => Error

export class CachedSource implements Source {
  private url: string
  private Mismatch: Mismatch // pmtiles' EtagMismatch: makes it reload the header
  private tilesFrom = Infinity // offset of the first tile in the file
  private puts = 0

  constructor(url: string, mismatch: Mismatch) {
    this.url = url
    this.Mismatch = mismatch
  }

  getKey(): string {
    return this.url
  }

  async getBytes(offset: number, length: number, signal?: AbortSignal, version?: string): Promise<RangeResponse> {
    if (!version) return this.header(offset, length, signal)
    const name = offset < this.tilesFrom ? INDEX : TILES
    const key = `/map-cache/${version}/${offset}-${length}`
    const cached = await read(name, key)
    if (cached) return { data: cached, etag: version }
    const r = await this.fetch(offset, length, signal)
    if (r.version !== version) throw new this.Mismatch('the map file was replaced')
    void this.store(name, key, r.data)
    return { data: r.data, etag: version }
  }

  // The header decides which version is used, so it comes from the server when it
  // answers in time.
  private async header(offset: number, length: number, signal?: AbortSignal): Promise<RangeResponse> {
    const key = `/map-cache/header/${offset}-${length}`
    const live = this.fetch(offset, length, signal).then((r) => {
      void write(HEADER, key, r.data, r.version)
      return r
    })
    let timer: ReturnType<typeof setTimeout> | undefined
    const late = new Promise<null>((done) => {
      timer = setTimeout(() => done(null), HEADER_WAIT_MS)
    })
    let r = await Promise.race([live.catch(() => null), late])
    clearTimeout(timer)
    if (!r) {
      const saved = await readVersioned(HEADER, key)
      r = saved ?? (await live)
    }
    if (offset === 0 && r.data.byteLength >= 64) this.tilesFrom = Number(new DataView(r.data).getBigUint64(56, true))
    return { data: r.data, etag: r.version }
  }

  private async fetch(offset: number, length: number, signal?: AbortSignal) {
    const res = await fetch(this.url, {
      signal,
      cache: 'no-store', // kept here instead
      headers: { range: `bytes=${offset}-${offset + length - 1}` },
    })
    if (res.status !== 206) throw new Error(`map file: HTTP ${res.status}`)
    const version = /\/(\d+)$/.exec(res.headers.get('Content-Range') ?? '')?.[1]
    if (!version) throw new Error('map file: no size in the answer')
    return { data: await res.arrayBuffer(), version }
  }

  private async store(name: string, key: string, data: ArrayBuffer) {
    await write(name, key, data)
    if (this.puts++ % TRIM_EVERY !== 0) return
    try {
      for (const [n, limit] of Object.entries(LIMITS)) {
        const cache = await caches.open(n)
        const keys = await cache.keys() // oldest first
        await Promise.all(keys.slice(0, -limit).map((k) => cache.delete(k)))
      }
    } catch {
      /* no storage: nothing to trim */
    }
  }
}

async function readVersioned(name: string, key: string): Promise<{ data: ArrayBuffer; version: string } | null> {
  try {
    const r = await (await caches.open(name)).match(key)
    return r ? { data: await r.arrayBuffer(), version: r.headers.get('x-version') ?? '' } : null
  } catch {
    return null
  }
}

async function read(name: string, key: string): Promise<ArrayBuffer | null> {
  return (await readVersioned(name, key))?.data ?? null
}

async function write(name: string, key: string, data: ArrayBuffer, version = '') {
  try {
    await (await caches.open(name)).put(key, new Response(data.slice(0), { headers: { 'x-version': version } }))
  } catch {
    /* no storage, or full */
  }
}
