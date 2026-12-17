<template>
  <span v-if="display" class="block whitespace-nowrap text-xs font-medium leading-5 text-muted-foreground tabular-nums">≈ {{ display }} USD</span>
</template>

<script lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { amountToCents, centsToAmount } from '@/utils/money'
import { usdCents } from '@/utils/usdReference'

const factor = ref('')
let users = 0
let refresh: number | undefined
let expiry: number | undefined

async function updateRate() {
  try {
    const response = await fetch('/uploads/lexcard-usd-cny.json', {
      cache: 'no-store', credentials: 'omit', redirect: 'error', signal: AbortSignal.timeout(8000),
    })
    if (!response.ok) return
    const data = await response.json()
    const ttl = Date.parse(data.expiresAt) - Date.now()
    if (data.base !== 'USD' || data.currency !== 'CNY' || typeof data.factorE8 !== 'string' ||
        usdCents(100, data.factorE8) === null || !(ttl > 0 && ttl <= 172800000)) return
    factor.value = data.factorE8
    window.clearTimeout(expiry)
    expiry = window.setTimeout(() => { factor.value = '' }, ttl)
  } catch {
    // A missing or expired reference must never affect checkout.
  }
}
</script>

<script setup lang="ts">
const props = defineProps<{ amount: unknown; currency?: string }>()
const display = computed(() => {
  const cents = props.currency === 'CNY' ? usdCents(amountToCents(props.amount), factor.value) : null
  return cents === null ? '' : centsToAmount(cents)
})
onMounted(() => {
  if (++users === 1) {
    void updateRate()
    refresh = window.setInterval(updateRate, 300000)
  }
})
onUnmounted(() => {
  if (--users === 0) window.clearInterval(refresh)
})
</script>
