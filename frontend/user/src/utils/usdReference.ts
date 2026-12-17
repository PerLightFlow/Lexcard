export function usdCents(cents: number | null, factorE8: string): number | null {
  if (cents === null || !Number.isSafeInteger(cents) || cents < 0 || !/^[1-9]\d{8}$/.test(factorE8)) return null
  const rate = BigInt(factorE8)
  return Number((BigInt(cents) * 100000000n + rate / 2n) / rate)
}
