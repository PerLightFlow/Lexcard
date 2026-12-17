export function deliveryDelay(elapsed: number): number {
  if (elapsed < 30_000) return 3000
  if (elapsed < 120_000) return 5000
  if (elapsed < 300_000) return 10000
  if (elapsed < 900_000) return 30000
  return 0
}

export function awaitingDelivery(status: string) {
  return ['paid', 'fulfilling', 'partially_delivered'].includes(status)
}
