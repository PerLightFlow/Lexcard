import { test } from 'node:test'
import assert from 'node:assert/strict'
import { awaitingDelivery, deliveryDelay } from '../src/utils/orderDelivery.ts'

test('delivery refresh slows down and stops after 15 minutes', () => {
  assert.deepEqual([0, 30000, 120000, 300000, 900000].map(deliveryDelay), [3000, 5000, 10000, 30000, 0])
})

test('only orders still awaiting delivery poll', () => {
  for (const status of ['paid', 'fulfilling', 'partially_delivered']) assert.ok(awaitingDelivery(status))
  for (const status of ['pending_payment', 'delivered', 'completed', 'refunded', 'canceled', 'expired']) {
    assert.equal(awaitingDelivery(status), false)
  }
})
