<template>
  <div class="rounded-lg border border-gray-200 dark:border-dark-600">
    <button
      type="button"
      :data-testid="`${testIdPrefix}-codex-wire-settings-toggle`"
      class="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors hover:bg-gray-50/70 dark:hover:bg-dark-700/40"
      @click="expanded = !expanded"
    >
      <div class="min-w-0">
        <div class="flex flex-wrap items-center gap-2">
          <span class="text-sm font-medium text-gray-800 dark:text-gray-200">
            {{ t('admin.accounts.openai.codexWireSettingsTitle') }}
          </span>
          <span
            class="rounded-full bg-gray-100 px-2 py-0.5 text-[11px] font-normal text-gray-500 dark:bg-dark-700 dark:text-gray-400"
          >
            {{ collapsedSummary }}
          </span>
        </div>
        <p class="mt-0.5 text-xs text-gray-500 dark:text-gray-400">
          {{ t('admin.accounts.openai.codexWireSettingsDesc') }}
        </p>
      </div>
      <Icon
        name="chevronDown"
        size="sm"
        :class="['shrink-0 text-gray-400 transition-transform duration-200', expanded && 'rotate-180']"
      />
    </button>

    <div
      v-if="expanded"
      class="space-y-4 border-t border-gray-200 px-4 py-4 dark:border-dark-600"
    >
      <!-- 1. Codex Client Profile (extra.codex_client_profile) -->
      <div class="space-y-1.5">
        <div class="flex items-center justify-between gap-4">
          <div class="min-w-0">
            <label class="input-label mb-0">
              {{ t('admin.accounts.openai.codexClientProfile') }}
            </label>
            <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
              {{
                hideClientProfile
                  ? t('admin.accounts.openai.codexClientProfileShadowHint')
                  : t('admin.accounts.openai.codexClientProfileDesc')
              }}
            </p>
          </div>
          <div v-if="!hideClientProfile" class="w-56 flex-shrink-0">
            <Select
              :model-value="clientProfile"
              :data-testid="`${testIdPrefix}-codex-client-profile-select`"
              :options="clientProfileOptions"
              @update:model-value="handleClientProfileChange"
            />
          </div>
        </div>
        <p
          v-if="!hideClientProfile && clientProfile === 'custom' && customClientProfileSummary"
          class="rounded-md bg-amber-50 px-2.5 py-1.5 font-mono text-[11px] text-amber-800 dark:bg-amber-900/20 dark:text-amber-300"
        >
          {{ t('admin.accounts.openai.codexClientProfileCustomPreserved', { summary: customClientProfileSummary }) }}
        </p>
      </div>

      <!-- 2. Exit Timezone & Geo Alignment (extra.codex_wire_timezone) -->
      <div class="space-y-2 border-t border-gray-100 pt-4 dark:border-dark-700">
        <div class="flex items-center justify-between gap-4">
          <div class="min-w-0">
            <label class="input-label mb-0">
              {{ t('admin.accounts.openai.codexWireTimezone') }}
            </label>
            <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
              {{ t('admin.accounts.openai.codexWireTimezoneDesc') }}
            </p>
          </div>
          <div class="w-56 flex-shrink-0">
            <Select
              :model-value="wireTimezoneMode"
              :data-testid="`${testIdPrefix}-codex-wire-timezone-mode-select`"
              :options="wireTimezoneModeOptions"
              @update:model-value="handleWireTimezoneModeChange"
            />
          </div>
        </div>

        <div v-if="wireTimezoneMode === 'manual'" class="space-y-1">
          <input
            :value="wireTimezoneManual"
            :data-testid="`${testIdPrefix}-codex-wire-timezone-manual-input`"
            type="text"
            class="input w-full font-mono text-sm"
            :placeholder="t('admin.accounts.openai.codexWireTimezonePlaceholder')"
            @input="emit('update:wireTimezoneManual', ($event.target as HTMLInputElement).value)"
          />
          <p
            v-if="showManualTimezoneError"
            class="text-xs text-red-600 dark:text-red-400"
          >
            {{ t('admin.accounts.openai.codexWireTimezoneInvalid') }}
          </p>
        </div>

        <div
          v-if="wireResolvedInfo?.hasAny || hasAccountContext"
          :data-testid="`${testIdPrefix}-codex-wire-resolved-info`"
          class="flex flex-wrap items-center justify-between gap-2 rounded-md bg-gray-50 px-2.5 py-1.5 text-[11px] text-gray-600 dark:bg-dark-700/60 dark:text-gray-300"
        >
          <div class="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
            <span class="font-medium text-gray-500 dark:text-gray-400">
              {{ t('admin.accounts.openai.codexWireResolvedStatus') }}:
            </span>
            <template v-if="wireResolvedInfo?.hasAny">
              <span v-if="wireResolvedInfo.timezone" class="font-mono">
                {{ wireResolvedInfo.timezone }}
              </span>
              <span v-if="wireResolvedInfo.locationSummary">
                {{ wireResolvedInfo.locationSummary }}
              </span>
              <span v-if="wireResolvedInfo.ip" class="font-mono text-gray-400 dark:text-gray-500">
                ({{ wireResolvedInfo.ip }})
              </span>
            </template>
            <span v-else class="text-gray-400 dark:text-gray-500">
              {{ t('admin.accounts.openai.codexWireResolvedEmpty') }}
            </span>
          </div>
          <button
            v-if="hasAccountContext"
            type="button"
            :data-testid="`${testIdPrefix}-codex-wire-refresh-geo-btn`"
            :disabled="refreshingGeo"
            class="inline-flex shrink-0 items-center gap-1 rounded-md border border-gray-200 bg-white px-2 py-0.5 text-[11px] font-medium text-gray-700 transition-colors hover:bg-gray-100 disabled:cursor-not-allowed disabled:opacity-60 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-200 dark:hover:bg-dark-600"
            @click="emit('refresh-geo')"
          >
            <Icon
              name="refresh"
              size="xs"
              :class="refreshingGeo ? 'animate-spin' : ''"
              :stroke-width="2"
            />
            <span>
              {{ refreshingGeo ? t('admin.accounts.openai.codexWireRefreshingGeo') : t('admin.accounts.openai.codexWireRefreshGeo') }}
            </span>
          </button>
        </div>
      </div>

      <!-- 3. TLS Fingerprint (extra.enable_tls_fingerprint & extra.tls_fingerprint_profile_id) -->
      <div class="space-y-2.5 border-t border-gray-100 pt-4 dark:border-dark-700">
        <div class="flex items-center justify-between gap-4">
          <div class="min-w-0">
            <label class="input-label mb-0">
              {{ t('admin.accounts.openai.codexTLSFingerprint') }}
            </label>
            <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
              {{ t('admin.accounts.openai.codexTLSFingerprintDesc') }}
            </p>
          </div>
          <button
            type="button"
            role="switch"
            :data-testid="`${testIdPrefix}-codex-tls-fingerprint-toggle`"
            :aria-checked="tlsFingerprintEnabled"
            :class="[
              'relative inline-flex h-6 w-11 flex-shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-primary-500 focus:ring-offset-2',
              tlsFingerprintEnabled ? 'bg-primary-600' : 'bg-gray-200 dark:bg-dark-600'
            ]"
            @click="emit('update:tlsFingerprintEnabled', !tlsFingerprintEnabled)"
          >
            <span
              :class="[
                'pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out',
                tlsFingerprintEnabled ? 'translate-x-5' : 'translate-x-0'
              ]"
            />
          </button>
        </div>

        <div v-if="tlsFingerprintEnabled" class="space-y-1">
          <select
            :value="tlsFingerprintProfileId === null ? '' : String(tlsFingerprintProfileId)"
            :data-testid="`${testIdPrefix}-codex-tls-profile-select`"
            class="input"
            @change="handleTLSProfileChange"
          >
            <option value="">
              {{ t('admin.accounts.openai.codexTLSDefaultProfile') }}
            </option>
            <option v-if="tlsFingerprintProfiles.length > 0" value="-1">
              {{ t('admin.accounts.quotaControl.tlsFingerprint.randomProfile') }}
            </option>
            <option v-for="p in tlsFingerprintProfiles" :key="p.id" :value="String(p.id)">
              {{ p.name }}
            </option>
          </select>
          <p class="text-[11px] text-gray-500 dark:text-gray-400">
            {{ t('admin.accounts.openai.codexTLSProfileHint') }}
          </p>
        </div>
      </div>

      <!-- 4. Outbound Fingerprint Dry-Run Preview (Edit mode only) -->
      <div
        v-if="hasAccountContext"
        class="flex flex-wrap items-center justify-between gap-2 border-t border-gray-100 pt-3 dark:border-dark-700"
      >
        <span class="text-[11px] text-gray-500 dark:text-gray-400">
          {{ t('admin.accounts.openai.codexWirePreviewHint') }}
        </span>
        <button
          type="button"
          :data-testid="`${testIdPrefix}-codex-wire-preview-btn`"
          class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-primary-200 bg-primary-50/70 px-2.5 py-1 text-xs font-medium text-primary-700 transition-colors hover:bg-primary-100 dark:border-primary-800/60 dark:bg-primary-900/20 dark:text-primary-300 dark:hover:bg-primary-900/40"
          @click="emit('open-preview')"
        >
          <Icon name="eye" size="xs" :stroke-width="2" />
          <span>{{ t('admin.accounts.openai.codexWirePreviewButton') }}</span>
        </button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Select from '@/components/common/Select.vue'
import { Icon } from '@/components/icons'
import {
  isValidCodexWireTimezoneName,
  type CodexClientProfilePresetKey,
  type CodexWireResolvedInfo,
  type CodexWireTimezoneMode
} from '@/utils/codexAccountExtra'

const { t } = useI18n()

const props = withDefaults(defineProps<{
  clientProfile: CodexClientProfilePresetKey
  customClientProfileSummary?: string
  hideClientProfile?: boolean
  wireTimezoneMode: CodexWireTimezoneMode
  wireTimezoneManual: string
  wireResolvedInfo?: CodexWireResolvedInfo | null
  tlsFingerprintEnabled: boolean
  tlsFingerprintProfileId: number | null
  tlsFingerprintProfiles: Array<{ id: number; name: string }>
  accountId?: number | null
  refreshingGeo?: boolean
  testIdPrefix?: string
}>(), {
  customClientProfileSummary: '',
  hideClientProfile: false,
  wireResolvedInfo: null,
  accountId: null,
  refreshingGeo: false,
  testIdPrefix: 'codex'
})

const emit = defineEmits<{
  (e: 'update:clientProfile', value: CodexClientProfilePresetKey): void
  (e: 'update:wireTimezoneMode', value: CodexWireTimezoneMode): void
  (e: 'update:wireTimezoneManual', value: string): void
  (e: 'update:tlsFingerprintEnabled', value: boolean): void
  (e: 'update:tlsFingerprintProfileId', value: number | null): void
  (e: 'refresh-geo'): void
  (e: 'open-preview'): void
}>()

const expanded = ref(false)
const hasAccountContext = computed(() => typeof props.accountId === 'number' && props.accountId > 0)

const clientProfileOptions = computed(() => {
  const options: Array<{ value: CodexClientProfilePresetKey; label: string }> = [
    { value: 'default', label: t('admin.accounts.openai.codexClientProfileDefault') },
    { value: 'desktop_macos', label: t('admin.accounts.openai.codexClientProfileDesktopMacos') },
    { value: 'desktop_windows', label: t('admin.accounts.openai.codexClientProfileDesktopWindows') },
    { value: 'desktop_linux', label: t('admin.accounts.openai.codexClientProfileDesktopLinux') },
    { value: 'cli_macos', label: t('admin.accounts.openai.codexClientProfileCliMacos') },
    { value: 'cli_windows', label: t('admin.accounts.openai.codexClientProfileCliWindows') },
    { value: 'cli_linux', label: t('admin.accounts.openai.codexClientProfileCliLinux') }
  ]
  if (props.clientProfile === 'custom' || props.customClientProfileSummary) {
    options.push({
      value: 'custom',
      label: props.customClientProfileSummary
        ? `${t('admin.accounts.openai.codexClientProfileCustom')} (${props.customClientProfileSummary})`
        : t('admin.accounts.openai.codexClientProfileCustom')
    })
  }
  return options
})

const wireTimezoneModeOptions = computed(() => [
  { value: 'auto' as CodexWireTimezoneMode, label: t('admin.accounts.openai.codexWireTimezoneAuto') },
  { value: 'off' as CodexWireTimezoneMode, label: t('admin.accounts.openai.codexWireTimezoneOff') },
  { value: 'manual' as CodexWireTimezoneMode, label: t('admin.accounts.openai.codexWireTimezoneManual') }
])

const showManualTimezoneError = computed(() => {
  if (props.wireTimezoneMode !== 'manual') return false
  const trimmed = props.wireTimezoneManual.trim()
  return trimmed.length > 0 && !isValidCodexWireTimezoneName(trimmed)
})

const collapsedSummary = computed(() => {
  const parts: string[] = []
  if (!props.hideClientProfile && props.clientProfile !== 'default') {
    const match = clientProfileOptions.value.find((o) => o.value === props.clientProfile)
    parts.push(match?.label || props.clientProfile)
  }
  if (props.wireTimezoneMode === 'off') {
    parts.push(t('admin.accounts.openai.codexWireTimezoneOff'))
  } else if (props.wireTimezoneMode === 'manual' && props.wireTimezoneManual.trim()) {
    parts.push(props.wireTimezoneManual.trim())
  }
  if (!props.tlsFingerprintEnabled) {
    parts.push(t('admin.accounts.openai.codexTLSDisabledShort'))
  } else if (props.tlsFingerprintProfileId != null) {
    parts.push(t('admin.accounts.openai.codexTLSCustomShort'))
  }
  return parts.length > 0 ? parts.join(' · ') : t('admin.accounts.openai.codexWireSettingsDefaultSummary')
})

const validProfileKeys = new Set<CodexClientProfilePresetKey>([
  'default',
  'desktop_macos',
  'desktop_windows',
  'desktop_linux',
  'cli_macos',
  'cli_windows',
  'cli_linux',
  'custom'
])

const handleClientProfileChange = (value: string | number | boolean | null) => {
  if (typeof value === 'string' && validProfileKeys.has(value as CodexClientProfilePresetKey)) {
    emit('update:clientProfile', value as CodexClientProfilePresetKey)
  }
}

const handleWireTimezoneModeChange = (value: string | number | boolean | null) => {
  if (value === 'auto' || value === 'off' || value === 'manual') {
    emit('update:wireTimezoneMode', value)
  }
}

const handleTLSProfileChange = (event: Event) => {
  const raw = (event.target as HTMLSelectElement).value
  if (!raw) {
    emit('update:tlsFingerprintProfileId', null)
    return
  }
  const parsed = Number(raw)
  emit('update:tlsFingerprintProfileId', Number.isInteger(parsed) ? parsed : null)
}
</script>
