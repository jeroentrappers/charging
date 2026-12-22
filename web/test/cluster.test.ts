import assert from 'node:assert/strict'
import { test } from 'node:test'
import type { Charger } from '../src/api.ts'
import { applyLive, findCharger, watchIds } from '../src/cluster.ts'

const T = '2026-12-22T12:00:00Z'
const row = (o: Partial<Charger>) => ({ id: 1, available_count: 0, availability_stale: false, status_updated_at: T, ...o }) as Charger
const site = () =>
  row({
    id: 10, available_count: 2, group_total: 3, group_available: 2, group_busy: 1,
    members: [{ id: 10, status: 'free' }, { id: 11, status: 'free' }, { id: 12, status: 'busy' }],
  })
const upd = (id: number, available_count: number, availability_stale = false) =>
  ({ id, available_count, availability_stale, status_updated_at: T })

test('a member going busy changes the group counts', () => {
  const [c] = applyLive([site()], [upd(11, 0)])
  assert.deepEqual([c.group_available, c.group_busy, c.available_count], [1, 2, 1])
})
test("the representative's own count does not replace the group's", () => {
  const list = [site()]
  assert.equal(applyLive(list, [upd(10, 1)]), list)
})
test('a stale member is neither free nor busy', () => {
  const [c] = applyLive([site()], [upd(12, 0, true)])
  assert.deepEqual([c.group_available, c.group_busy, c.members![2].status], [2, 0, 'unknown'])
})
test('a single charger is patched directly', () => {
  assert.equal(applyLive([row({})], [upd(1, 2)])[0].available_count, 2)
})
test('watch list: rows before members, unique, capped', () => {
  assert.deepEqual(watchIds([site(), row({})], 1000), [1, 10, 11, 12])
  assert.deepEqual(watchIds([site(), row({})], 2), [1, 10])
})
test('findCharger returns the member, not the group', () => {
  const c = findCharger([site()], 12)
  assert.deepEqual([c?.id, c?.available_count, c?.group_total], [12, 0, undefined])
})
