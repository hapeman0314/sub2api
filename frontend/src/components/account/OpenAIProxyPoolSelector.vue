<template>
  <div class="space-y-2" data-testid="openai-proxy-pool-selector">
    <div class="flex items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <span class="text-xs font-medium text-gray-600 dark:text-gray-300">
          {{ t('admin.accounts.proxyPool.title') }}
        </span>
        <span
          v-if="poolStatus?.adaptive_weighting"
          class="inline-flex items-center rounded-full bg-primary-100 px-2 py-0.5 text-[11px] font-medium text-primary-700 dark:bg-primary-900/30 dark:text-primary-300"
        >
          {{ t('admin.accounts.proxyPool.adaptiveBadge') }}
        </span>
      </div>
      <div class="flex items-center gap-2">
        <button
          v-if="accountId && poolIds.length > 0"
          type="button"
          class="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-xs text-gray-500 transition-colors hover:bg-gray-100 hover:text-gray-700 disabled:opacity-50 dark:text-gray-400 dark:hover:bg-dark-700 dark:hover:text-gray-200"
          :disabled="loadingStatus"
          :title="t('admin.accounts.proxyPool.refreshStatus')"
          @click="loadPoolStatus"
        >
          <Icon name="refresh" size="xs" :class="loadingStatus && 'animate-spin'" />
          <span>{{ t('admin.accounts.proxyPool.refreshStatus') }}</span>
        </button>
        <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
          {{ poolIds.length }} / {{ maxSize }}
        </span>
      </div>
    </div>

    <!-- Unified Proxy Pool List -->
    <div v-if="poolItems.length > 0" class="space-y-1.5" data-testid="openai-proxy-pool-list">
      <div
        v-for="(item, index) in poolItems"
        :key="item.id"
        data-testid="openai-proxy-pool-item"
        :class="[
          'flex items-center justify-between gap-2 rounded-xl border px-3 py-2 text-sm transition-colors',
          item.health?.is_active
            ? 'border-emerald-300 bg-emerald-50/50 dark:border-emerald-700/70 dark:bg-emerald-950/20'
            : 'border-gray-200 bg-gray-50/70 dark:border-dark-600 dark:bg-dark-800/70'
        ]"
      >
        <div class="flex min-w-0 flex-1 items-center gap-2.5">
          <span
            class="inline-flex h-5 w-6 flex-shrink-0 items-center justify-center rounded-md bg-primary-100 text-xs font-semibold tabular-nums text-primary-700 dark:bg-primary-900/40 dark:text-primary-300"
          >
            #{{ index + 1 }}
          </span>
          <div class="min-w-0 flex-1">
            <div class="flex flex-wrap items-center gap-1.5">
              <span class="truncate font-medium text-gray-900 dark:text-gray-100">
                {{ item.proxy ? item.proxy.name : `#${item.id}` }}
              </span>

              <!-- Active Sticky Badge -->
              <span
                v-if="item.health?.is_active"
                data-testid="openai-proxy-pool-active-badge"
                class="inline-flex flex-shrink-0 items-center gap-1 rounded-full bg-emerald-100 px-1.5 py-0.5 text-[11px] font-medium text-emerald-700 dark:bg-emerald-900/40 dark:text-emerald-300"
              >
                <span class="h-1.5 w-1.5 rounded-full bg-emerald-500"></span>
                {{ t('admin.accounts.proxyPool.activeNow') }}
              </span>

              <!-- Live Health Score Badge -->
              <span
                v-if="item.health"
                data-testid="openai-proxy-pool-score-badge"
                :class="[
                  'inline-flex flex-shrink-0 items-center rounded px-1.5 py-0.5 text-[11px] font-medium tabular-nums',
                  scoreBadgeClass(item.health)
                ]"
              >
                {{ t('admin.accounts.proxyPool.healthScore', { score: formatScore(item.health.health_score) }) }}
              </span>

              <!-- EWMA Latency Badge -->
              <span
                v-if="item.health && item.health.latency_ewma_ms > 0"
                class="inline-flex flex-shrink-0 items-center rounded bg-gray-100 px-1.5 py-0.5 text-[11px] tabular-nums text-gray-600 dark:bg-dark-700 dark:text-gray-300"
              >
                {{ Math.round(item.health.latency_ewma_ms) }}ms
              </span>

              <!-- Cooldown Badge -->
              <span
                v-if="item.health?.in_cooldown"
                class="inline-flex flex-shrink-0 items-center rounded bg-rose-100 px-1.5 py-0.5 text-[11px] font-medium tabular-nums text-rose-700 dark:bg-rose-900/30 dark:text-rose-300"
              >
                {{ t('admin.accounts.proxyPool.cooldown', { time: formatCooldown(item.health.cooldown_remaining_sec) }) }}
              </span>

              <!-- Static proxy status warning -->
              <span
                v-if="item.statusBadge"
                :class="[
                  'inline-flex flex-shrink-0 items-center rounded px-1.5 py-0.5 text-xs font-medium',
                  item.statusBadge === 'unavailable'
                    ? 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-400'
                    : 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-400'
                ]"
              >
                {{ statusBadgeLabel(item.statusBadge) }}
              </span>
            </div>

            <div
              v-if="item.proxy"
              class="truncate text-xs text-gray-500 dark:text-gray-400"
            >
              {{ item.proxy.protocol }}://{{ item.proxy.host }}:{{ item.proxy.port }}
            </div>
          </div>
        </div>

        <div class="flex flex-shrink-0 items-center gap-1">
          <button
            type="button"
            data-testid="openai-proxy-pool-move-up"
            :disabled="disabled || index === 0"
            :title="t('admin.accounts.proxyFailoverChain.moveUp')"
            class="rounded-lg p-1 text-gray-500 transition-colors hover:bg-gray-200/70 hover:text-gray-800 disabled:cursor-not-allowed disabled:opacity-35 dark:text-gray-400 dark:hover:bg-dark-700 dark:hover:text-gray-100"
            @click="moveItem(index, -1)"
          >
            <Icon name="chevronUp" size="xs" />
          </button>
          <button
            type="button"
            data-testid="openai-proxy-pool-move-down"
            :disabled="disabled || index === poolItems.length - 1"
            :title="t('admin.accounts.proxyFailoverChain.moveDown')"
            class="rounded-lg p-1 text-gray-500 transition-colors hover:bg-gray-200/70 hover:text-gray-800 disabled:cursor-not-allowed disabled:opacity-35 dark:text-gray-400 dark:hover:bg-dark-700 dark:hover:text-gray-100"
            @click="moveItem(index, 1)"
          >
            <Icon name="chevronDown" size="xs" />
          </button>
          <button
            type="button"
            data-testid="openai-proxy-pool-remove"
            :disabled="disabled"
            :title="t('admin.accounts.proxyFailoverChain.remove')"
            class="rounded-lg p-1 text-gray-400 transition-colors hover:bg-red-50 hover:text-red-600 disabled:cursor-not-allowed disabled:opacity-35 dark:hover:bg-red-900/20 dark:hover:text-red-400"
            @click="removeItem(index)"
          >
            <Icon name="x" size="xs" />
          </button>
        </div>
      </div>
    </div>

    <p
      v-else
      class="rounded-xl border border-dashed border-gray-200 px-3 py-2 text-xs text-gray-500 dark:border-dark-600 dark:text-dark-400"
    >
      {{ t('admin.accounts.proxyPool.emptyDirect') }}
    </p>

    <!-- Searchable add proxy dropdown -->
    <div v-if="canAddMore" ref="containerRef" class="relative">
      <button
        type="button"
        data-testid="openai-proxy-pool-add-trigger"
        :class="[
          'pool-select-trigger',
          isOpen && 'pool-select-trigger-open'
        ]"
        @click="toggle"
      >
        <span class="flex items-center gap-2 truncate text-gray-600 dark:text-gray-300">
          <Icon name="plus" size="sm" class="text-primary-500" />
          <span>{{ t('admin.accounts.proxyPool.addPlaceholder') }}</span>
        </span>
        <span class="flex-shrink-0 text-gray-400 dark:text-dark-400">
          <Icon
            name="chevronDown"
            size="sm"
            :class="['transition-transform duration-200', isOpen && 'rotate-180']"
          />
        </span>
      </button>

      <Transition name="pool-dropdown">
        <div v-if="isOpen" class="pool-select-dropdown" data-testid="openai-proxy-pool-dropdown">
          <div class="pool-select-header">
            <div class="relative">
              <Icon
                name="search"
                size="sm"
                class="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-gray-400 dark:text-dark-400"
              />
              <input
                ref="searchInputRef"
                v-model="searchQuery"
                type="text"
                :placeholder="t('admin.accounts.proxyFailoverChain.searchPlaceholder')"
                class="pool-select-search"
                @click.stop
              />
            </div>
          </div>

          <div class="pool-select-options">
            <button
              v-for="proxy in filteredAvailableProxies"
              :key="proxy.id"
              type="button"
              data-testid="openai-proxy-pool-option"
              class="pool-select-option"
              @click="addItem(proxy.id)"
            >
              <div class="min-w-0 flex-1 text-left">
                <div class="truncate font-medium text-gray-900 dark:text-gray-100">
                  {{ proxy.name }}
                </div>
                <div class="truncate text-xs text-gray-500 dark:text-gray-400">
                  {{ proxy.protocol }}://{{ proxy.host }}:{{ proxy.port }}
                </div>
              </div>
              <Icon name="plus" size="sm" class="flex-shrink-0 text-primary-500" />
            </button>

            <div
              v-if="filteredAvailableProxies.length === 0"
              class="px-3 py-4 text-center text-xs text-gray-500 dark:text-dark-400"
            >
              {{
                searchQuery.trim()
                  ? t('common.noOptionsFound')
                  : t('admin.accounts.proxyFailoverChain.noAvailableProxies')
              }}
            </div>
          </div>
        </div>
      </Transition>
    </div>

    <p class="input-hint">{{ t('admin.accounts.proxyPool.hint', { max: maxSize }) }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import { adminAPI } from '@/api/admin'
import type { OpenAIProxyHealthItem, OpenAIProxyPoolStatus } from '@/api/admin/accounts'
import type { Proxy } from '@/types'

const { t } = useI18n()

interface Props {
  primaryProxyId: number | null
  backupProxyIds: number[]
  proxies: Proxy[]
  accountId?: number | null
  disabled?: boolean
  maxSize?: number
}

const props = withDefaults(defineProps<Props>(), {
  accountId: null,
  disabled: false,
  maxSize: 5
})

const emit = defineEmits<{
  'update:primaryProxyId': [value: number | null]
  'update:backupProxyIds': [value: number[]]
}>()

const isOpen = ref(false)
const searchQuery = ref('')
const containerRef = ref<HTMLElement | null>(null)
const searchInputRef = ref<HTMLInputElement | null>(null)
const poolStatus = ref<OpenAIProxyPoolStatus | null>(null)
const loadingStatus = ref(false)

const poolIds = computed<number[]>(() => {
  const result: number[] = []
  const seen = new Set<number>()
  if (props.primaryProxyId !== null && props.primaryProxyId > 0) {
    result.push(props.primaryProxyId)
    seen.add(props.primaryProxyId)
  }
  for (const id of props.backupProxyIds || []) {
    if (id > 0 && !seen.has(id)) {
      seen.add(id)
      result.push(id)
    }
  }
  return result.slice(0, props.maxSize)
})

const emitPoolIds = (next: number[]) => {
  const deduped: number[] = []
  const seen = new Set<number>()
  for (const id of next) {
    if (id > 0 && !seen.has(id)) {
      seen.add(id)
      deduped.push(id)
    }
  }
  const trimmed = deduped.slice(0, props.maxSize)
  if (trimmed.length === 0) {
    emit('update:primaryProxyId', null)
    emit('update:backupProxyIds', [])
    return
  }
  emit('update:backupProxyIds', trimmed.slice(1))
  emit('update:primaryProxyId', trimmed[0])
}

const proxyMap = computed(() => {
  const map = new Map<number, Proxy>()
  for (const proxy of props.proxies) {
    map.set(proxy.id, proxy)
  }
  return map
})

const healthMap = computed(() => {
  const map = new Map<number, OpenAIProxyHealthItem>()
  for (const item of poolStatus.value?.proxies || []) {
    map.set(item.proxy_id, item)
  }
  return map
})

const isProxyExpired = (proxy: Proxy): boolean => {
  if (proxy.status === 'expired') return true
  if (!proxy.expires_at) return false
  const ts = Date.parse(proxy.expires_at)
  return Number.isFinite(ts) && ts <= Date.now()
}

const proxyStatusBadge = (proxy: Proxy): 'expired' | 'inactive' | null => {
  if (isProxyExpired(proxy)) return 'expired'
  if (proxy.status !== 'active') return 'inactive'
  return null
}

const statusBadgeLabel = (badge: 'unavailable' | 'expired' | 'inactive'): string => {
  if (badge === 'unavailable') return t('admin.accounts.proxyFailoverChain.unavailable')
  if (badge === 'expired') return t('admin.accounts.proxyFailoverChain.expired')
  return t('admin.accounts.proxyFailoverChain.inactive')
}

const scoreBadgeClass = (health: OpenAIProxyHealthItem): string => {
  if (health.in_cooldown || health.health_score < 50) {
    return 'bg-rose-100 text-rose-700 dark:bg-rose-900/30 dark:text-rose-300'
  }
  if (health.health_score < 80) {
    return 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
  }
  return 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
}

const formatScore = (score: number): string => {
  if (Number.isInteger(score)) return String(score)
  return score.toFixed(1)
}

const formatCooldown = (sec: number): string => {
  if (sec <= 0) return '0s'
  const m = Math.floor(sec / 60)
  const s = sec % 60
  if (m > 0) return s > 0 ? `${m}m${s}s` : `${m}m`
  return `${s}s`
}

const poolItems = computed(() =>
  poolIds.value.map((id) => {
    const proxy = proxyMap.value.get(id) ?? null
    const statusBadge: 'unavailable' | 'expired' | 'inactive' | null = proxy
      ? proxyStatusBadge(proxy)
      : 'unavailable'
    const health = healthMap.value.get(id) ?? null
    return { id, proxy, statusBadge, health }
  })
)

const canAddMore = computed(() => !props.disabled && poolIds.value.length < props.maxSize)

const availableProxies = computed(() => {
  const selectedSet = new Set<number>(poolIds.value)
  return props.proxies.filter(
    (proxy) => !selectedSet.has(proxy.id) && proxy.status === 'active' && !isProxyExpired(proxy)
  )
})

const filteredAvailableProxies = computed(() => {
  const q = searchQuery.value.trim().toLowerCase()
  if (!q) return availableProxies.value
  return availableProxies.value.filter((proxy) => {
    const target = `${proxy.name} ${proxy.protocol}://${proxy.host}:${proxy.port}`.toLowerCase()
    return target.includes(q)
  })
})

const loadPoolStatus = async () => {
  if (!props.accountId || poolIds.value.length === 0 || !adminAPI.accounts?.getProxyPoolStatus) {
    poolStatus.value = null
    return
  }
  loadingStatus.value = true
  try {
    poolStatus.value = await adminAPI.accounts.getProxyPoolStatus(props.accountId)
  } catch {
    // Non-fatal: keep UI usable even if live status lookup fails.
  } finally {
    loadingStatus.value = false
  }
}

watch(
  () => props.accountId,
  () => {
    void loadPoolStatus()
  },
  { immediate: true }
)

const toggle = async () => {
  if (!canAddMore.value) return
  isOpen.value = !isOpen.value
  if (isOpen.value) {
    searchQuery.value = ''
    await nextTick()
    searchInputRef.value?.focus()
  }
}

const addItem = (id: number) => {
  emitPoolIds([...poolIds.value, id])
  isOpen.value = false
  searchQuery.value = ''
}

const removeItem = (index: number) => {
  const next = [...poolIds.value]
  next.splice(index, 1)
  emitPoolIds(next)
}

const moveItem = (index: number, delta: number) => {
  const target = index + delta
  if (target < 0 || target >= poolIds.value.length) return
  const next = [...poolIds.value]
  const tmp = next[index]
  next[index] = next[target]
  next[target] = tmp
  emitPoolIds(next)
}

const handleOutsideClick = (event: MouseEvent) => {
  if (isOpen.value && containerRef.value && !containerRef.value.contains(event.target as Node)) {
    isOpen.value = false
  }
}

onMounted(() => {
  document.addEventListener('click', handleOutsideClick)
})

onUnmounted(() => {
  document.removeEventListener('click', handleOutsideClick)
})
</script>

<style scoped>
.pool-select-trigger {
  @apply flex w-full items-center justify-between gap-2 rounded-xl border border-dashed border-gray-300 bg-white px-3 py-2 text-sm transition-all hover:border-primary-400 focus:border-primary-500 focus:outline-none dark:border-dark-600 dark:bg-dark-800 dark:hover:border-primary-500;
}
.pool-select-trigger-open {
  @apply border-solid border-primary-500 ring-2 ring-primary-500/20;
}
.pool-select-dropdown {
  @apply absolute left-0 right-0 z-50 mt-1.5 overflow-hidden rounded-xl border border-gray-200 bg-white shadow-lg dark:border-dark-600 dark:bg-dark-800;
}
.pool-select-header {
  @apply border-b border-gray-100 p-2 dark:border-dark-700;
}
.pool-select-search {
  @apply w-full rounded-lg border border-gray-200 bg-gray-50 py-1.5 pl-8 pr-3 text-xs text-gray-900 placeholder-gray-400 focus:border-primary-500 focus:bg-white focus:outline-none dark:border-dark-600 dark:bg-dark-900 dark:text-gray-100;
}
.pool-select-options {
  @apply max-h-52 overflow-y-auto p-1;
}
.pool-select-option {
  @apply flex w-full items-center justify-between gap-2 rounded-lg px-2.5 py-2 text-sm transition-colors hover:bg-gray-100 dark:hover:bg-dark-700;
}
.pool-dropdown-enter-active,
.pool-dropdown-leave-active {
  @apply transition duration-150 ease-out;
}
.pool-dropdown-enter-from,
.pool-dropdown-leave-to {
  @apply -translate-y-1 opacity-0;
}
</style>
