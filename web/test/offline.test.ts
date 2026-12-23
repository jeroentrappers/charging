import assert from 'node:assert/strict'
import { beforeEach, test } from 'node:test'
import type { Charger } from '../src/api.ts'
import { asOffline } from '../src/cluster.ts'
import { findSaved, pickSaved, saveSearch, settle, type SavedSearch } from '../src/saved.ts'
import { CachedSource } from '../src/tileCache.ts'

// The parts of the Cache API that are used, with its oldest-first order.
class FakeCache {
  m = new Map<string, Response>()
  async put(k: string, r: Response) { this.m.delete(k); this.m.set(k, r) }
  async match(k: string) { return this.m.get(k)?.clone() }
  async keys() { return [...this.m.keys()] }
  async delete(k: string) { return this.m.delete(k) }
}
let stores: Map<string, FakeCache>
const g = globalThis as unknown as { caches: unknown; fetch: unknown }
beforeEach(() => {
  stores = new Map()
  g.caches = { open: async (n: string) => stores.get(n) ?? stores.set(n, new FakeCache()).get(n)! }
})
const tick = () => new Promise((r) => setTimeout(r, 5))

const HOUR = 3600_000
const ch = (id: number, lat: number, lon = 4) => ({ id, lat, lon, distance_m: 0 }) as Charger
const saved = (o: Partial<SavedSearch>): SavedSearch =>
  ({ lat: 51, lon: 4, to: '', filters: 'f', at: 100 * HOUR, results: [ch(1, 51), ch(2, 51.05)], route: null, ...o })
const want = { lat: 51, lon: 4, to: '', filters: 'f' }

test('a saved search must match filters, destination, place and age', () => {
  const now = 101 * HOUR
  assert.ok(pickSaved([saved({})], want, now))
  assert.equal(pickSaved([saved({ filters: 'g' })], want, now), null)
  assert.equal(pickSaved([saved({ to: '50,5' })], want, now), null)
  assert.equal(pickSaved([saved({ lat: 51.2 })], want, now), null) // 22 km
  assert.equal(pickSaved([saved({})], want, 173 * HOUR), null) // 73 hours
})
test('the nearest one is used, with distances from here', () => {
  const s = pickSaved([saved({ lat: 51.04 }), saved({ lat: 50.98, at: 1 })], { ...want, lat: 51.05 }, 101 * HOUR)
  assert.deepEqual(s?.results.map((c) => c.id), [2, 1])
  assert.equal(s?.results[0].distance_m, 0)
  assert.ok(Math.abs(s!.results[1].distance_m - 5560) < 20)
})
test('without a known position, the latest one is used as it was', () => {
  const s = pickSaved([saved({ lat: 40, at: 100 * HOUR }), saved({ lat: 45, at: 100.5 * HOUR })], want, 101 * HOUR, true)
  assert.equal(s?.lat, 45)
  assert.equal(s?.results[1].distance_m, 0)
})
test('ten searches are kept; a more precise fix replaces its own', async () => {
  for (let i = 0; i < 12; i++) await saveSearch(saved({ lat: 40 + i, at: Date.now() }))
  await saveSearch(saved({ lat: 51.0001, at: Date.now() }))
  assert.equal(stores.get('searches')!.m.size, 10)
  assert.equal((await findSaved({ ...want, lat: 47 }))?.lat, 47)
  assert.equal(await findSaved({ ...want, lat: 40 }), null)
})
test('without storage the last search still works', async () => {
  g.caches = undefined
  await saveSearch(saved({ lat: 60, at: Date.now() }))
  assert.equal((await findSaved({ ...want, lat: 60 }))?.lat, 60)
})

test('offline, availability is unknown', () => {
  const c = { ...ch(1, 51), available_count: 1, group_total: 2, group_available: 1, group_busy: 1,
    members: [{ id: 1, status: 'free' }, { id: 2, status: 'busy' }] } as Charger
  const o = asOffline(c)
  assert.equal(o.availability_stale, true)
  assert.deepEqual([o.available_count, o.group_available, o.group_busy], [0, 0, 0])
  assert.deepEqual(o.members!.map((m) => m.status), ['unknown', 'unknown'])
  assert.equal(c.members![0].status, 'free')
})

class Mismatch extends Error {}
function server(size: number, tilesFrom = 1000) {
  const s = { size, calls: 0, down: false }
  g.fetch = async (_: string, o: { headers: { range: string } }) => {
    s.calls++
    if (s.down) throw new TypeError('offline')
    const [a, b] = /(\d+)-(\d+)/.exec(o.headers.range)!.slice(1).map(Number)
    const data = new ArrayBuffer(b - a + 1)
    if (a === 0) new DataView(data).setBigUint64(56, BigInt(tilesFrom), true)
    return new Response(data, { status: 206, headers: { 'Content-Range': `bytes ${a}-${b}/${s.size}` } })
  }
  return s
}
test('viewed map pieces work without a connection', async () => {
  const s = server(5000)
  const src = new CachedSource('u', Mismatch)
  const h = await src.getBytes(0, 100)
  assert.equal(h.etag, '5000')
  await src.getBytes(200, 10, undefined, h.etag)
  await src.getBytes(2000, 10, undefined, h.etag)
  await tick()
  assert.equal(stores.get('map-index')!.m.size, 1)
  assert.equal(stores.get('map-tiles')!.m.size, 1)
  s.down = true
  const again = new CachedSource('u', Mismatch)
  const h2 = await again.getBytes(0, 100)
  assert.equal(h2.etag, '5000')
  assert.equal((await again.getBytes(2000, 10, undefined, h2.etag)).data.byteLength, 10)
  await assert.rejects(again.getBytes(3000, 10, undefined, h2.etag))
})
test('pieces of a replaced map are not mixed with the new one', async () => {
  const s = server(5000)
  const src = new CachedSource('u', Mismatch)
  await src.getBytes(0, 100)
  await src.getBytes(2000, 10, undefined, '5000')
  await tick()
  s.size = 6000
  await assert.rejects(src.getBytes(3000, 10, undefined, '5000'), Mismatch)
  assert.equal((await src.getBytes(0, 100)).etag, '6000')
  const before = s.calls
  await src.getBytes(2000, 10, undefined, '6000')
  assert.equal(s.calls, before + 1)
})

test('small corrections of the position do not move the search', () => {
  const at: [number, number] = [51.0543, 3.725]
  assert.deepEqual(settle(null, at), at)
  assert.equal(settle(at, [51.0546, 3.7256]), at) // about 50 m
  assert.deepEqual(settle(at, [51.0643, 3.725]), [51.0643, 3.725]) // about 1.1 km
})
