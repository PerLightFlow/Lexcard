<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import { useAdminAuthStore } from '@/stores/auth'
import { confirmAction } from '@/utils/confirm'

interface Control { ConnectionID:number; TopupPaused:boolean; WithdrawalPaused:boolean; Revision:number }
interface Entry {
  id:number; local_order_no:string; topup_provider_id?:string; topup_started_at:string
  topup_cost_minor:number; topup_balance_minor?:number; topup_planned_minor:number
  topup_quote_amount?:string; funding_status?:string; funding_reason?:string
  funding_completed_at?:string; funding_tx_id?:string; funding_id?:string; funding_fee?:string; funding_gross?:string
  status:string; topup_credited_at?:string
}
interface Dashboard {
  control:Control; configured:boolean; funding:boolean; total:number; rows:Entry[]
  stats:{USD:string; Credits:number; Fees:string; Gross:string; Exceptions:number}[]
}
const { t } = useI18n()
const auth = useAdminAuthStore()
const data = ref<Dashboard>()
const overview = ref<{ usd?:string; exchange?:{spot_free:string;fee:string;minimum:string;checks:string;shortfall:string;checked_at:string} }>({})
const rate = ref('')
const busy = ref(false)
const saving = ref(false)
const error = ref(false)
const loading = ref(false)
const search = ref('')
const query = ref('')
const page = ref(1)
const toggles = [['TopupPaused','auto'],['WithdrawalPaused','withdraw']] as const
const periods = ['today','month','all']
const usd = (v=0) => (v/100).toFixed(2)
const time = (v:string) => new Date(v).toLocaleString(undefined,{timeZone:'Asia/Shanghai'})
function state(row:Entry) {
  if (row.topup_credited_at) return 'credited'
  if (row.funding_status==='blocked' || row.funding_status==='unknown') return row.funding_status
  if (['failed','rejected','canceled'].includes(row.status)) return 'failed'
  return row.funding_status || (row.status === 'waiting_topup' ? 'waiting' : 'unknown')
}
async function history(n:number, q=query.value) {
  if (loading.value) return
  loading.value=true
  error.value=false
  try {
    data.value=(await adminAPI.topupHistory(n,q)).data.data as Dashboard
    page.value=n
    query.value=q
  } catch { error.value=true }
  finally { loading.value=false }
}
async function refresh() {
  busy.value=true
  overview.value={}
  rate.value=''
  try {
    await Promise.allSettled([
      history(page.value),
      adminAPI.topupOverview().then(r=>{overview.value=r.data.data as typeof overview.value}),
      fetch('/uploads/lexcard-usd-cny.json',{cache:'no-store',signal:AbortSignal.timeout(8000)}).then(r=>r.json()).then(r=>{
        if (r.base==='USD' && r.currency==='CNY' && Date.parse(r.expiresAt)>Date.now() && Number(r.factorE8)>0)
          rate.value=String(Number(r.factorE8)/1e8)
      })
    ])
  } finally { busy.value=false }
}
async function toggle(key:'TopupPaused'|'WithdrawalPaused', name:string) {
  if (!data.value || saving.value) return
  const {ConnectionID,Revision,TopupPaused,WithdrawalPaused}=data.value.control
  const next={ConnectionID,Revision,TopupPaused,WithdrawalPaused}
  next[key]=!next[key]
  saving.value=true
  try {
    if (!await confirmAction({description:t('fund.confirm',{name:t('fund.'+name),state:t(next[key]?'fund.off':'fund.on')}),confirmText:t('fund.save')})) return
    await adminAPI.saveTopupControl(next)
    await history(page.value)
  } catch { error.value=true }
  finally { saving.value=false }
}
onMounted(refresh)
</script>

<template>
  <main class="space-y-5 tabular-nums">
    <header class="flex flex-wrap items-center justify-between gap-3">
      <h1 class="text-2xl font-semibold">{{ t('fund.title') }} <small v-if="data" class="text-sm text-muted-foreground">{{ t('fund.connection') }} #{{ data.control.ConnectionID }}</small></h1>
      <button :disabled="busy||loading||saving" @click="refresh">{{ t('fund.refresh') }} {{ busy?'…':'' }}</button>
    </header>
    <p v-if="error" role="alert" class="text-destructive">{{ t('fund.error') }}</p>
    <section class="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
      <article v-for="[label,value,unit] in [['supplier',overview.usd,'USD'],['spot',overview.exchange?.spot_free,'USDT'],['fee',overview.exchange?.fee,'USDT'],['rate',rate,'CNY']]" :key="label">
        <small>{{ t('fund.'+label) }}</small>
        <div class="mt-2 text-xl font-semibold">{{ value || (busy?'…':t('fund.unavailable')) }} <small v-if="value">{{ unit }}</small></div>
      </article>
    </section>
    <p v-if="overview.exchange" class="text-sm text-muted-foreground">
      {{ t('fund.minimum') }} {{ overview.exchange.minimum }} USDT · {{ t('fund.check') }}
      <strong :class="overview.exchange.checks?'text-amber-600':'text-emerald-600'">{{ overview.exchange.checks ? t('fund.blocked') + ' · ' + overview.exchange.checks : t('fund.retry') }}</strong>
      · {{ t('fund.gap') }} {{ overview.exchange.shortfall }} USDT · {{ time(overview.exchange.checked_at) }}
    </p>
    <template v-if="data">
      <section class="grid gap-3 md:grid-cols-2">
        <article v-for="[key,label] in toggles" :key="key" class="flex items-center justify-between">
          <b>{{ t('fund.'+label) }}</b>
          <span v-if="!data.configured || (key==='WithdrawalPaused'&&!data.funding)">{{ t('fund.disabled') }}</span>
          <button v-else role="switch" :aria-label="t('fund.'+label)" :aria-checked="!data.control[key]"
            :disabled="saving||loading||error||!auth.hasPermission('PUT:/admin/auto-topups/control')" @click="toggle(key,label)">
            {{ t(data.control[key]?'fund.off':'fund.on') }}
          </button>
        </article>
      </section>
      <p class="text-sm text-muted-foreground">{{ t('fund.hint') }}</p>
      <article>
        <h2>{{ t('fund.stats') }}</h2>
        <div class="overflow-x-auto">
          <table>
            <thead><tr><th></th><th v-for="k in ['credits','gross','fees','exceptions']" :key="k">{{ t('fund.'+k) }}</th></tr></thead>
            <tbody><tr v-for="(s,i) in data.stats" :key="i">
              <th>{{ t('fund.'+periods[i]) }}</th><td>{{ s.USD }} / {{ s.Credits }}</td><td>{{ s.Gross }}</td><td>{{ s.Fees }}</td><td>{{ s.Exceptions }}</td>
            </tr></tbody>
          </table>
        </div>
        <small>{{ t('fund.info') }}</small>
      </article>
      <article>
        <form class="flex flex-wrap items-center gap-2" @submit.prevent="history(1,search.trim())">
          <h2 class="mr-auto">{{ t('fund.history') }} · {{ data.total }}</h2>
          <input v-model="search" class="w-64 max-w-full rounded-md border bg-transparent px-3 py-2 text-sm" :placeholder="t('fund.search')" :aria-label="t('fund.search')">
          <button :disabled="loading||saving">{{ t('fund.find') }}</button>
        </form>
        <p v-if="!data.total" class="py-10 text-center text-sm text-muted-foreground">{{ t('fund.empty') }}</p>
        <div v-else class="overflow-x-auto">
          <table>
            <thead><tr><th v-for="k in ['time','order','cost','balance','gap','planned','net','gross','fees','status']" :key="k">{{ t('fund.'+k) }}</th><th>{{ t('fund.ids') }}</th></tr></thead>
            <tbody><tr v-for="r in data.rows" :key="r.id">
              <td>{{ time(r.topup_started_at) }}</td><td>{{ r.local_order_no }}<br>{{ r.topup_provider_id }}</td>
              <td>{{ usd(r.topup_cost_minor) }} USD</td><td>{{ usd(r.topup_balance_minor) }} USD</td>
              <td>{{ usd(r.topup_cost_minor-(r.topup_balance_minor||0)) }} USD</td><td>{{ usd(r.topup_planned_minor) }} USD</td>
              <td>{{ r.topup_quote_amount || '—' }} USDT</td><td>{{ r.funding_completed_at ? r.funding_gross : '—' }}</td><td>{{ r.funding_completed_at ? r.funding_fee : '—' }}</td>
              <td>{{ t('fund.'+state(r)) }}<br><small>{{ r.funding_reason }}</small></td>
              <td class="max-w-64 break-all" style="white-space:normal">{{ r.funding_id }}<br>{{ r.funding_tx_id }}</td>
            </tr></tbody>
          </table>
        </div>
        <footer v-if="data.total>15" class="mt-3 flex items-center justify-end gap-3">
          <button :disabled="page<=1||loading||saving" @click="history(page-1)">{{ t('fund.prev') }}</button>{{ page }}
          <button :disabled="page*15>=data.total||loading||saving" @click="history(page+1)">{{ t('fund.next') }}</button>
        </footer>
      </article>
    </template>
  </main>
</template>

<style scoped>
@reference "../../style.css";
article { @apply min-w-0 rounded-xl border bg-card p-4 shadow-sm; }
h2 { @apply text-base font-semibold; }
small { @apply text-xs font-normal text-muted-foreground; }
button { @apply rounded-lg border px-4 py-2 text-sm font-medium hover:bg-muted disabled:opacity-60; }
button[aria-checked=true] { @apply border-emerald-600 bg-emerald-600 text-white; }
table { @apply my-3 w-full text-left text-sm; }
td, th { @apply whitespace-nowrap border-b px-2 py-3; }
thead { @apply bg-muted text-muted-foreground; }
</style>
