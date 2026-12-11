<template>
  <div class="mt-3 space-y-2" data-testid="proxy-failover-chain-selector">
    <div class="flex items-center justify-between gap-2">
      <label class="input-label mb-0">{{ t('admin.accounts.proxyFailoverChain.label') }}</label>
      <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
        {{ modelValue.length }} / {{ maxHops }}
      </span>
    </div>

    <!-- Selected backup proxies in failover order -->
    <div v-if="selectedItems.length > 0" class="space-y-1.5" data-testid="proxy-failover-chain-list">
      <div
        v-for="(item, index) in selectedItems"
        :key="item.id"
        data-testid="proxy-failover-chain-item"
        class="flex items-center justify-between gap-2 rounded-xl border border-gray-200 bg-gray-50/70 px-3 py-2 text-sm dark:border-dark-600 dark:bg-dark-800/70"
      >
        <div class="flex min-w-0 flex-1 items-center gap-2.5">
          <span
            class="inline-flex h-5 w-6 flex-shrink-0 items-center justify-center rounded-md bg-primary-100 text-xs font-semibold tabular-nums text-primary-700 dark:bg-primary-900/40 dark:text-primary-300"
          >
            #{{ index + 1 }}
          </span>
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2">
              <span class="truncate font-medium text-gray-900 dark:text-gray-100">
                {{ item.proxy ? item.proxy.name : `#${item.id}` }}
              </span>
              <span
                v-if="item.statusBadge"
                data-testid="proxy-failover-chain-badge"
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
            data-testid="proxy-failover-move-up"
            :disabled="disabled || index === 0"
            :title="t('admin.accounts.proxyFailoverChain.moveUp')"
            class="rounded-lg p-1 text-gray-500 transition-colors hover:bg-gray-200/70 hover:text-gray-800 disabled:cursor-not-allowed disabled:opacity-35 dark:text-gray-400 dark:hover:bg-dark-700 dark:hover:text-gray-100"
            @click="moveHop(index, -1)"
          >
            <Icon name="chevronUp" size="xs" />
          </button>
          <button
            type="button"
            data-testid="proxy-failover-move-down"
            :disabled="disabled || index === selectedItems.length - 1"
            :title="t('admin.accounts.proxyFailoverChain.moveDown')"
            class="rounded-lg p-1 text-gray-500 transition-colors hover:bg-gray-200/70 hover:text-gray-800 disabled:cursor-not-allowed disabled:opacity-35 dark:text-gray-400 dark:hover:bg-dark-700 dark:hover:text-gray-100"
            @click="moveHop(index, 1)"
          >
            <Icon name="chevronDown" size="xs" />
          </button>
          <button
            type="button"
            data-testid="proxy-failover-remove"
            :disabled="disabled"
            :title="t('admin.accounts.proxyFailoverChain.remove')"
            class="rounded-lg p-1 text-gray-400 transition-colors hover:bg-red-50 hover:text-red-600 disabled:cursor-not-allowed disabled:opacity-35 dark:hover:bg-red-900/20 dark:hover:text-red-400"
            @click="removeHop(index)"
          >
            <Icon name="x" size="xs" />
          </button>
        </div>
      </div>
    </div>

    <p
      v-else
      data-testid="proxy-failover-chain-empty"
      class="rounded-xl border border-dashed border-gray-200 px-3 py-2 text-xs text-gray-500 dark:border-dark-600 dark:text-dark-400"
    >
      {{ t('admin.accounts.proxyFailoverChain.empty') }}
    </p>

    <!-- Searchable add backup proxy dropdown -->
    <div v-if="canAddMore" ref="containerRef" class="relative">
      <button
        type="button"
        data-testid="proxy-failover-add-trigger"
        :class="[
          'chain-select-trigger',
          isOpen && 'chain-select-trigger-open'
        ]"
        @click="toggle"
      >
        <span class="flex items-center gap-2 truncate text-gray-600 dark:text-gray-300">
          <Icon name="plus" size="sm" class="text-primary-500" />
          <span>{{ t('admin.accounts.proxyFailoverChain.addPlaceholder') }}</span>
        </span>
        <span class="flex-shrink-0 text-gray-400 dark:text-dark-400">
          <Icon
            name="chevronDown"
            size="sm"
            :class="['transition-transform duration-200', isOpen && 'rotate-180']"
          />
        </span>
      </button>

      <Transition name="chain-dropdown">
        <div v-if="isOpen" class="chain-select-dropdown" data-testid="proxy-failover-dropdown">
          <div class="chain-select-header">
            <Icon name="search" size="sm" class="flex-shrink-0 text-gray-400" />
            <input
              ref="searchInputRef"
              v-model="searchQuery"
              type="text"
              data-testid="proxy-failover-search"
              :placeholder="t('admin.accounts.proxyFailoverChain.searchPlaceholder')"
              class="chain-select-search-input"
              @click.stop
            />
          </div>

          <div class="chain-select-options">
            <button
              v-for="proxy in filteredAvailableProxies"
              :key="proxy.id"
              type="button"
              data-testid="proxy-failover-option"
              class="chain-select-option"
              @click="addHop(proxy.id)"
            >
              <div class="min-w-0 flex-1 text-left">
                <div class="flex items-center gap-2">
                  <span class="truncate font-medium text-gray-900 dark:text-gray-100">
                    {{ proxy.name }}
                  </span>
                  <span
                    v-if="proxyStatusBadge(proxy)"
                    class="inline-flex flex-shrink-0 items-center rounded bg-amber-100 px-1.5 py-0.5 text-xs font-medium text-amber-700 dark:bg-amber-900/30 dark:text-amber-400"
                  >
                    {{ statusBadgeLabel(proxyStatusBadge(proxy)!) }}
                  </span>
                </div>
                <div class="truncate text-xs text-gray-500 dark:text-gray-400">
                  {{ proxy.protocol }}://{{ proxy.host }}:{{ proxy.port }}
                </div>
              </div>
              <Icon name="plus" size="xs" class="flex-shrink-0 text-gray-400" />
            </button>

            <div
              v-if="filteredAvailableProxies.length === 0"
              data-testid="proxy-failover-no-options"
              class="px-4 py-6 text-center text-xs text-gray-500 dark:text-dark-400"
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

    <p
      v-else-if="modelValue.length >= maxHops"
      data-testid="proxy-failover-max-reached"
      class="text-xs text-amber-600 dark:text-amber-400"
    >
      {{ t('admin.accounts.proxyFailoverChain.maxReached', { max: maxHops }) }}
    </p>

    <p class="input-hint">{{ t('admin.accounts.proxyFailoverChain.hint') }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import type { Proxy } from '@/types'

const { t } = useI18n()

interface Props {
  modelValue: number[]
  proxies: Proxy[]
  primaryProxyId: number | null
  disabled?: boolean
  maxHops?: number
}

const props = withDefaults(defineProps<Props>(), {
  disabled: false,
  maxHops: 4
})

const emit = defineEmits<{
  'update:modelValue': [value: number[]]
}>()

const isOpen = ref(false)
const searchQuery = ref('')
const containerRef = ref<HTMLElement | null>(null)
const searchInputRef = ref<HTMLInputElement | null>(null)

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

const proxyMap = computed(() => {
  const map = new Map<number, Proxy>()
  for (const proxy of props.proxies) {
    map.set(proxy.id, proxy)
  }
  return map
})

const selectedItems = computed(() =>
  props.modelValue.map((id) => {
    const proxy = proxyMap.value.get(id) ?? null
    const statusBadge: 'unavailable' | 'expired' | 'inactive' | null = proxy
      ? proxyStatusBadge(proxy)
      : 'unavailable'
    return { id, proxy, statusBadge }
  })
)

const canAddMore = computed(() => !props.disabled && props.modelValue.length < props.maxHops)

const availableProxies = computed(() => {
  const selectedSet = new Set<number>(props.modelValue)
  return props.proxies.filter(
    (proxy) => proxy.id !== props.primaryProxyId && !selectedSet.has(proxy.id)
  )
})

const filteredAvailableProxies = computed(() => {
  const query = searchQuery.value.trim().toLowerCase()
  if (!query) {
    return availableProxies.value
  }
  return availableProxies.value.filter((proxy) => {
    const endpoint = `${proxy.protocol}://${proxy.host}:${proxy.port}`.toLowerCase()
    return (
      proxy.name.toLowerCase().includes(query) ||
      proxy.host.toLowerCase().includes(query) ||
      endpoint.includes(query)
    )
  })
})

const toggle = () => {
  if (!canAddMore.value) return
  isOpen.value = !isOpen.value
  if (isOpen.value) {
    nextTick(() => {
      searchInputRef.value?.focus()
    })
  }
}

const addHop = (proxyId: number) => {
  if (!canAddMore.value) return
  if (proxyId === props.primaryProxyId || props.modelValue.includes(proxyId)) return
  emit('update:modelValue', [...props.modelValue, proxyId])
  isOpen.value = false
  searchQuery.value = ''
}

const removeHop = (index: number) => {
  if (props.disabled) return
  const next = props.modelValue.filter((_, i) => i !== index)
  emit('update:modelValue', next)
}

const moveHop = (index: number, delta: -1 | 1) => {
  if (props.disabled) return
  const target = index + delta
  if (target < 0 || target >= props.modelValue.length) return
  const next = [...props.modelValue]
  const current = next[index]
  next[index] = next[target]
  next[target] = current
  emit('update:modelValue', next)
}

watch(canAddMore, (allowed) => {
  if (!allowed) {
    isOpen.value = false
    searchQuery.value = ''
  }
})

const handleClickOutside = (event: MouseEvent) => {
  if (containerRef.value && !containerRef.value.contains(event.target as Node)) {
    isOpen.value = false
    searchQuery.value = ''
  }
}

const handleEscape = (event: KeyboardEvent) => {
  if (event.key === 'Escape' && isOpen.value) {
    isOpen.value = false
    searchQuery.value = ''
  }
}

onMounted(() => {
  document.addEventListener('click', handleClickOutside)
  document.addEventListener('keydown', handleEscape)
})

onUnmounted(() => {
  document.removeEventListener('click', handleClickOutside)
  document.removeEventListener('keydown', handleEscape)
})
</script>

<style scoped>
.chain-select-trigger {
  @apply flex w-full items-center justify-between gap-2;
  @apply rounded-xl px-3.5 py-2 text-sm;
  @apply bg-white dark:bg-dark-800;
  @apply border border-gray-200 dark:border-dark-600;
  @apply transition-all duration-200;
  @apply focus:border-primary-500 focus:outline-none focus:ring-2 focus:ring-primary-500/30;
  @apply hover:border-gray-300 dark:hover:border-dark-500;
  @apply cursor-pointer;
}

.chain-select-trigger-open {
  @apply border-primary-500 ring-2 ring-primary-500/30;
}

.chain-select-dropdown {
  @apply absolute z-[100] mt-1.5 w-full;
  @apply bg-white dark:bg-dark-800;
  @apply rounded-xl;
  @apply border border-gray-200 dark:border-dark-700;
  @apply shadow-lg shadow-black/10 dark:shadow-black/30;
  @apply overflow-hidden;
}

.chain-select-header {
  @apply flex items-center gap-2 px-3 py-2;
  @apply border-b border-gray-100 dark:border-dark-700;
}

.chain-select-search-input {
  @apply flex-1 bg-transparent text-sm;
  @apply text-gray-900 dark:text-gray-100;
  @apply placeholder:text-gray-400 dark:placeholder:text-dark-400;
  @apply focus:outline-none;
}

.chain-select-options {
  @apply max-h-56 overflow-y-auto py-1;
}

.chain-select-option {
  @apply flex w-full items-center justify-between gap-2;
  @apply px-3.5 py-2 text-sm;
  @apply text-gray-700 dark:text-gray-300;
  @apply cursor-pointer transition-colors duration-150;
  @apply hover:bg-gray-50 dark:hover:bg-dark-700;
}

.chain-dropdown-enter-active,
.chain-dropdown-leave-active {
  transition: all 0.2s ease;
}

.chain-dropdown-enter-from,
.chain-dropdown-leave-to {
  opacity: 0;
  transform: translateY(-6px);
}
</style>
