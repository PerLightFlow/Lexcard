import { test } from 'node:test'
import assert from 'node:assert/strict'
import { usdCents } from '../src/utils/usdReference.ts'

test('convert retail CNY cents to USD cents, rounding half up', () => {
  assert.equal(usdCents(11100, '670083592'), 1657)
  assert.equal(usdCents(543, '670083592'), 81)
  assert.equal(usdCents(3, '600000000'), 1)
  assert.equal(usdCents(0, '600000000'), 0)
})

test('hide unusable reference prices', () => {
  for (const rate of ['', '0', '6.70', '-700000000', '7000000']) assert.equal(usdCents(10, rate), null)
  for (const cents of [null, -1, NaN, 3.2]) assert.equal(usdCents(cents, '670083592'), null)
})
