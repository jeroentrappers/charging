import assert from 'node:assert/strict'
import { test } from 'node:test'
import { buildPath, parseUrl, type Trip } from '../src/url.ts'

const leuven = { label: 'Leuven Station, Oostertunnel', lat: 50.88214, lon: 4.71464 }
const namur = { label: 'Namur, Wallonië', lat: 50.46653, lon: 4.86619 }
// What the browser makes of a path before we read it back.
const pathname = (trip: Trip) => new URL(buildPath({ tab: 'find', trip }), 'https://x.be').pathname

test('a trip survives the address bar', () => {
  for (const trip of [
    { from: leuven, to: namur },
    { to: namur },
    { from: { ...leuven, label: '' }, to: { ...namur, label: 'A+B 100% @home?#é' } },
  ] as Trip[]) {
    assert.deepEqual(parseUrl(pathname(trip)), { tab: 'find', trip })
    assert.equal(buildPath(parseUrl(pathname(trip))), pathname(trip)) // so no extra history step
  }
  assert.equal(buildPath({ tab: 'find', trip: { from: leuven, to: namur } }),
    '/trip/Leuven+Station,+Oostertunnel@50.88214,4.71464/Namur,+Walloni%C3%AB@50.46653,4.86619')
})
test('a slash in a name does not split the link', () =>
  assert.equal(parseUrl(pathname({ to: { ...namur, label: 'Brussel/Bruxelles' } })).trip?.to.label, 'Brussel Bruxelles'))
test('an escaped link still works', () =>
  assert.deepEqual(parseUrl('/trip/Namur%40' + '50.46653%2C4.86619').trip?.to, { ...namur, label: 'Namur' }))
test('not a trip', () => {
  for (const p of ['/trip/', '/trip/Namur', '/trip/a@95,4', '/trip/a@1,2/b', '/trip/a@1,2/b@1,2/c@1,2'])
    assert.deepEqual(parseUrl(p), { tab: 'find' })
  assert.equal(parseUrl('/trip/%E0%A4%A@50.5,4.8').trip?.to.label, '')
})
test('an open charger comes before the trip, the trip before the map', () => {
  const center = { lat: 1, lon: 2, zoom: 3 }
  assert.equal(buildPath({ tab: 'find', chargerId: 5, center, trip: { to: namur } }), '/charger/5')
  assert.match(buildPath({ tab: 'find', center, trip: { to: namur } }), /^\/trip\//)
  assert.equal(buildPath({ tab: 'status', trip: { to: namur } }), '/status')
})
