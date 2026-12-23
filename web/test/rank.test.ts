import assert from 'node:assert/strict'
import { test } from 'node:test'
import { rank } from '../src/rank.ts'

const c = (id: number, price: number | null, distance_m: number, avoid = false) => ({
  id, distance_m, avoid, session_price_eur: price, _weighted: price == null ? null : price + distance_m / 1000,
})
const ids = (l: { id: number }[]) => l.map((x) => x.id)

test('a zero price never wins, and is not lost behind the limit', () => {
  const list = [c(1, 0, 100), c(2, 9, 100), c(3, null, 1), c(4, 12, 100), c(5, 0, 50), c(6, 1, 1, true)]
  assert.deepEqual(ids(rank(list, 50, 10)), [2, 4, 3, 6, 5, 1])
  assert.deepEqual(ids(rank(list, 2, 1)), [2, 4, 5])
})
test('a very low price is still a price', () => assert.deepEqual(ids(rank([c(1, 9, 1), c(2, 0.01, 1), c(3, 0, 1)], 50, 10)), [2, 1, 3]))
