import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { evaluate, type TariffStruct } from '../src/tariff.ts'

// Shared with the Go evaluator, so the two cannot drift apart unnoticed.
const file = new URL('../../internal/pricing/testdata/vectors.json', import.meta.url)
const { vectors } = JSON.parse(readFileSync(file, 'utf8')) as {
  vectors: {
    name: string
    tariff: TariffStruct
    session: { kwh: number; power: number; avg_power: number; at: string }
    expected: number | null
  }[]
}

for (const v of vectors) {
  test(v.name, () => {
    const s = v.session
    const got = evaluate(v.tariff, { kWh: s.kwh, power: s.power, avgPower: s.avg_power, at: new Date(s.at) })
    if (v.expected == null) assert.equal(got, null)
    else assert.ok(got != null && Math.abs(got - v.expected) < 1e-4, `got ${got}, want ${v.expected}`)
  })
}
test('vectors were loaded', () => assert.ok(vectors.length > 0))
