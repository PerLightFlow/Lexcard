<template>
  <section v-if="waiting" class="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-primary/25 bg-primary/5 p-4 text-sm">
    <div role="status" class="min-w-0 flex-1 basis-56">
      <p class="font-semibold">{{ t(delayed ? 'orderDetail.deliveryDelayed' : 'orderDetail.deliveryPending') }}</p>
      <p class="mt-1 text-muted-foreground">{{ t(failed ? 'orderDetail.refreshFailed' : delayed ? 'orderDetail.checkLater' : 'orderDetail.autoRefresh') }}</p>
    </div>
    <button type="button" class="rounded-lg border bg-background px-3 py-2 font-medium hover:bg-muted disabled:opacity-50"
      :disabled="busy" @click="refresh">
      {{ t('orders.filters.refresh') }}
    </button>
  </section>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { awaitingDelivery, deliveryDelay } from '../utils/orderDelivery'

const props = defineProps<{ status: string; paidAt?: string | null; reload: () => Promise<void> }>()
const { t } = useI18n()
const waiting = computed(() => awaitingDelivery(props.status))
const delayed = ref(false)
const busy = ref(false)
const failed = ref(false)
const mountedAt = Date.now()
let timer: number | undefined
let disposed = false

function schedule() {
  window.clearTimeout(timer)
  if (disposed || !waiting.value || busy.value) return
  const paid = Date.parse(props.paidAt || '')
  const delay = deliveryDelay(Date.now() - (Number.isFinite(paid) ? Math.min(paid, mountedAt) : mountedAt))
  delayed.value = delay === 0
  if (delay) timer = window.setTimeout(refresh, delay)
}

async function refresh() {
  if (busy.value || !waiting.value) return
  busy.value = true
  try {
    await props.reload()
    failed.value = false
  } catch {
    failed.value = true
  } finally {
    busy.value = false
    schedule()
  }
}

watch(waiting, schedule, { immediate: true })
onUnmounted(() => {
  disposed = true
  window.clearTimeout(timer)
})
</script>
