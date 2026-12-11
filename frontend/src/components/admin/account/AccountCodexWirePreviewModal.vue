<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.codexWirePreview.modalTitle')"
    width="wide"
    :z-index="zIndex"
    @close="handleClose"
  >
    <div class="space-y-4">
      <!-- Account Banner + Dry-Run Badge -->
      <div
        v-if="account || preview"
        class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-gray-200 bg-gradient-to-r from-gray-50 to-gray-100 p-3 dark:border-dark-500 dark:from-dark-700 dark:to-dark-600"
      >
        <div class="flex items-center gap-3">
          <div
            class="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-gradient-to-br from-violet-500 to-primary-600"
          >
            <Icon name="eye" size="md" class="text-white" :stroke-width="2" />
          </div>
          <div class="min-w-0">
            <div class="truncate font-semibold text-gray-900 dark:text-gray-100">
              {{ preview?.account_name || account?.name }}
            </div>
            <div class="flex flex-wrap items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
              <span
                class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500"
              >
                {{ preview?.platform || account?.platform }}
              </span>
              <span
                class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500"
              >
                {{ preview?.type || account?.type }}
              </span>
              <span v-if="preview?.account_id || account?.id" class="font-mono text-[11px]">
                #{{ preview?.account_id || account?.id }}
              </span>
            </div>
          </div>
        </div>

        <span
          data-testid="codex-wire-preview-dryrun-badge"
          class="inline-flex items-center gap-1.5 rounded-full border border-emerald-200 bg-emerald-50 px-2.5 py-1 text-xs font-semibold text-emerald-700 dark:border-emerald-700/50 dark:bg-emerald-900/30 dark:text-emerald-300"
        >
          <Icon name="shield" size="xs" :stroke-width="2" />
          <span>{{ t('admin.accounts.codexWirePreview.dryRunBadge') }}</span>
        </span>
      </div>

      <!-- Initial Loading State -->
      <div
        v-if="loading && !preview"
        data-testid="codex-wire-preview-loading"
        class="flex items-center justify-center gap-2.5 rounded-xl border border-gray-200 bg-gray-50/70 py-10 text-sm text-gray-600 dark:border-dark-600 dark:bg-dark-700/40 dark:text-gray-300"
      >
        <Icon name="refresh" size="md" class="animate-spin text-primary-500" :stroke-width="2" />
        <span>{{ t('admin.accounts.codexWirePreview.loading') }}</span>
      </div>

      <!-- Error State -->
      <div
        v-else-if="errorMessage && !preview"
        data-testid="codex-wire-preview-error"
        class="rounded-xl border border-red-200 bg-red-50 p-4 dark:border-red-800/50 dark:bg-red-900/20"
      >
        <div class="flex items-start justify-between gap-3">
          <div class="flex items-start gap-3">
            <Icon name="exclamationCircle" size="md" class="mt-0.5 shrink-0 text-red-500" :stroke-width="2" />
            <div class="min-w-0 space-y-1">
              <div class="text-sm font-semibold text-red-800 dark:text-red-300">
                {{ t('admin.accounts.codexWirePreview.loadFailed') }}
              </div>
              <p class="break-words text-xs text-red-700 dark:text-red-300/90">
                {{ errorMessage }}
              </p>
            </div>
          </div>
          <button
            type="button"
            data-testid="codex-wire-preview-retry-btn"
            :disabled="loading || refreshingGeo"
            class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-red-200 bg-white px-3 py-1.5 text-xs font-medium text-red-700 transition-colors hover:bg-red-100 disabled:cursor-not-allowed disabled:opacity-50 dark:border-red-700/60 dark:bg-dark-800 dark:text-red-300 dark:hover:bg-red-900/40"
            @click="loadPreview"
          >
            <Icon name="refresh" size="xs" :stroke-width="2" />
            <span>{{ t('admin.accounts.codexWirePreview.retry') }}</span>
          </button>
        </div>
      </div>

      <!-- Preview Content Cards -->
      <div v-if="preview" data-testid="codex-wire-preview-content" class="space-y-3.5">
        <!-- Inline Non-fatal Error Banner (e.g. reload failed while keeping stale data) -->
        <div
          v-if="errorMessage"
          data-testid="codex-wire-preview-inline-error"
          class="flex items-center justify-between gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700 dark:border-red-800/50 dark:bg-red-900/20 dark:text-red-300"
        >
          <span class="min-w-0 break-words">{{ errorMessage }}</span>
          <button
            type="button"
            data-testid="codex-wire-preview-inline-retry-btn"
            :disabled="loading || refreshingGeo"
            class="shrink-0 font-medium underline hover:no-underline disabled:cursor-not-allowed disabled:opacity-50"
            @click="loadPreview"
          >
            {{ t('admin.accounts.codexWirePreview.retry') }}
          </button>
        </div>

        <!-- 1. TLS & Transport -->
        <section
          data-testid="codex-wire-preview-tls"
          class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 dark:border-dark-700 dark:bg-dark-700/50">
            <div class="flex items-center gap-2">
              <Icon name="lock" size="sm" class="text-primary-500" :stroke-width="2" />
              <span class="text-xs font-semibold text-gray-800 dark:text-gray-100">
                {{ t('admin.accounts.codexWirePreview.tls.title') }}
              </span>
            </div>
            <div class="flex flex-wrap items-center gap-1.5">
              <span
                v-if="preview.tls.source"
                class="rounded-full bg-gray-200/80 px-2 py-0.5 font-mono text-[11px] text-gray-700 dark:bg-dark-600 dark:text-gray-200"
              >
                {{ preview.tls.source }}
              </span>
              <span :class="statusBadgeClass(preview.tls.enabled)">
                {{ preview.tls.enabled ? t('admin.accounts.codexWirePreview.enabled') : t('admin.accounts.codexWirePreview.disabled') }}
              </span>
            </div>
          </div>

          <div class="grid grid-cols-2 gap-3 p-3.5 text-xs sm:grid-cols-3">
            <div class="col-span-2 sm:col-span-1">
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.tls.profileName') }}
              </div>
              <div class="mt-0.5 flex flex-wrap items-center gap-1.5 font-medium text-gray-900 dark:text-gray-100">
                <span>{{ preview.tls.profile_name || '—' }}</span>
                <span
                  v-if="preview.tls.profile_id != null && preview.tls.profile_id > 0"
                  class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-[10px] text-gray-500 dark:bg-dark-700 dark:text-gray-400"
                >
                  #{{ preview.tls.profile_id }}
                </span>
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.tls.alpn') }}
              </div>
              <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                {{ formattedAlpn }}
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.tls.grease') }}
              </div>
              <div class="mt-0.5">
                <span :class="statusBadgeClass(preview.tls.grease, true)">
                  {{ preview.tls.grease ? t('admin.accounts.codexWirePreview.enabled') : t('admin.accounts.codexWirePreview.disabled') }}
                </span>
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.tls.cipherSuites') }} / {{ t('admin.accounts.codexWirePreview.tls.curves') }}
              </div>
              <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                {{ preview.tls.cipher_suite_count }} / {{ preview.tls.curve_count }}
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.tls.wsProfile') }}
              </div>
              <div class="mt-0.5 font-medium text-gray-800 dark:text-gray-200">
                {{ preview.tls.ws_profile_name || '—' }}
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.tls.http2') }}
              </div>
              <div class="mt-0.5">
                <span :class="statusBadgeClass(preview.tls.http2_enabled, true)">
                  {{ preview.tls.http2_enabled ? t('admin.accounts.codexWirePreview.enabled') : t('admin.accounts.codexWirePreview.disabled') }}
                </span>
              </div>
            </div>
          </div>
        </section>

        <!-- 2. Client Identity -->
        <section
          data-testid="codex-wire-preview-identity"
          class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 dark:border-dark-700 dark:bg-dark-700/50">
            <div class="flex items-center gap-2">
              <Icon name="terminal" size="sm" class="text-indigo-500" :stroke-width="2" />
              <span class="text-xs font-semibold text-gray-800 dark:text-gray-100">
                {{ t('admin.accounts.codexWirePreview.identity.title') }}
              </span>
            </div>
            <div class="flex flex-wrap items-center gap-1.5">
              <span
                v-if="preview.identity.force_codex_cli"
                class="rounded-full bg-amber-100 px-2 py-0.5 text-[11px] font-medium text-amber-800 dark:bg-amber-900/30 dark:text-amber-300"
              >
                {{ t('admin.accounts.codexWirePreview.identity.forceCodexCli') }}
              </span>
              <span :class="identitySourceBadgeClass(preview.identity.source)">
                {{ identitySourceLabel(preview.identity.source) }}
              </span>
            </div>
          </div>

          <div class="space-y-3 p-3.5 text-xs">
            <!-- Exact User-Agent -->
            <div class="space-y-1">
              <div class="flex items-center justify-between gap-2">
                <span class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.identity.userAgent') }}
                </span>
                <button
                  v-if="preview.identity.user_agent"
                  type="button"
                  data-testid="codex-wire-preview-copy-ua-btn"
                  class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium text-gray-500 transition-colors hover:bg-gray-100 hover:text-gray-800 dark:text-gray-400 dark:hover:bg-dark-700 dark:hover:text-gray-200"
                  @click="copyUserAgent"
                >
                  <Icon :name="copiedUA ? 'check' : 'copy'" size="xs" :stroke-width="2" />
                  <span>{{ copiedUA ? t('admin.accounts.codexWirePreview.copied') : t('admin.accounts.codexWirePreview.copy') }}</span>
                </button>
              </div>
              <div
                data-testid="codex-wire-preview-ua"
                class="select-all break-all rounded-lg border border-gray-200 bg-gray-50 px-2.5 py-2 font-mono text-[11px] text-gray-900 dark:border-dark-600 dark:bg-dark-900/60 dark:text-gray-100"
              >
                {{ preview.identity.user_agent || '—' }}
              </div>
            </div>

            <div class="grid grid-cols-2 gap-3 sm:grid-cols-3">
              <div>
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.identity.originator') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ preview.identity.originator || '—' }}
                </div>
              </div>

              <div>
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.identity.version') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ preview.identity.version || '—' }}
                </div>
              </div>

              <div>
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.identity.configuredProfile') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ formattedConfiguredProfile }}
                </div>
              </div>

              <div>
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.identity.syncedCliVersion') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ preview.identity.synced_cli_version || '—' }}
                </div>
              </div>

              <div class="col-span-1 sm:col-span-2">
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.identity.syncedDesktopVersion') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ preview.identity.synced_desktop_version || '—' }}
                </div>
              </div>
            </div>
          </div>
        </section>

        <!-- 3. Request Compression & 5. Protocol Features side-by-side on wider viewports -->
        <div class="grid grid-cols-1 gap-3.5 sm:grid-cols-2">
          <!-- Request Compression -->
          <section
            data-testid="codex-wire-preview-compression"
            class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
          >
            <div class="flex items-center justify-between gap-2 border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 dark:border-dark-700 dark:bg-dark-700/50">
              <div class="flex items-center gap-2">
                <Icon name="bolt" size="sm" class="text-amber-500" :stroke-width="2" />
                <span class="text-xs font-semibold text-gray-800 dark:text-gray-100">
                  {{ t('admin.accounts.codexWirePreview.compression.title') }}
                </span>
              </div>
              <span :class="statusBadgeClass(preview.compression.enabled)">
                {{ preview.compression.enabled ? t('admin.accounts.codexWirePreview.enabled') : t('admin.accounts.codexWirePreview.disabled') }}
              </span>
            </div>

            <div class="grid grid-cols-2 gap-3 p-3.5 text-xs">
              <div>
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.compression.encoding') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ preview.compression.encoding || '—' }}
                </div>
              </div>

              <div>
                <div class="text-[11px] text-gray-400 dark:text-gray-500">
                  {{ t('admin.accounts.codexWirePreview.compression.frameHeader') }}
                </div>
                <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                  {{ preview.compression.frame_header || '—' }}
                </div>
              </div>
            </div>
          </section>

          <!-- Protocol Features -->
          <section
            data-testid="codex-wire-preview-protocol"
            class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
          >
            <div class="flex items-center justify-between gap-2 border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 dark:border-dark-700 dark:bg-dark-700/50">
              <div class="flex items-center gap-2">
                <Icon name="cpu" size="sm" class="text-cyan-500" :stroke-width="2" />
                <span class="text-xs font-semibold text-gray-800 dark:text-gray-100">
                  {{ t('admin.accounts.codexWirePreview.protocol.title') }}
                </span>
              </div>
            </div>

            <div class="space-y-2.5 p-3.5 text-xs">
              <div class="flex items-center justify-between gap-2">
                <span class="text-gray-500 dark:text-gray-400">
                  {{ t('admin.accounts.codexWirePreview.protocol.fingerprintMode') }}
                </span>
                <span class="rounded-md bg-gray-100 px-2 py-0.5 font-mono font-medium text-gray-800 dark:bg-dark-700 dark:text-gray-200">
                  {{ preview.fingerprint_mode || 'off' }}
                </span>
              </div>

              <div class="flex items-start justify-between gap-2">
                <div class="min-w-0">
                  <div class="text-gray-700 dark:text-gray-200">
                    {{ t('admin.accounts.codexWirePreview.protocol.chatCompatSynthesis') }}
                  </div>
                  <div class="text-[11px] text-gray-400 dark:text-gray-500">
                    {{ t('admin.accounts.codexWirePreview.protocol.chatCompatDesc') }}
                  </div>
                </div>
                <span :class="['shrink-0', statusBadgeClass(preview.chat_compat_identity_synthesis, true)]">
                  {{ preview.chat_compat_identity_synthesis ? t('admin.accounts.codexWirePreview.active') : t('admin.accounts.codexWirePreview.inactive') }}
                </span>
              </div>
            </div>
          </section>
        </div>

        <!-- 4. Exit Geo & Proxy -->
        <section
          data-testid="codex-wire-preview-geo"
          class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 dark:border-dark-700 dark:bg-dark-700/50">
            <div class="flex flex-wrap items-center gap-2">
              <Icon name="globe" size="sm" class="text-emerald-500" :stroke-width="2" />
              <span class="text-xs font-semibold text-gray-800 dark:text-gray-100">
                {{ t('admin.accounts.codexWirePreview.geo.title') }}
              </span>
              <span :class="statusBadgeClass(preview.geo.user_location_active, true)">
                {{
                  preview.geo.user_location_active
                    ? t('admin.accounts.codexWirePreview.geo.userLocationActive')
                    : t('admin.accounts.codexWirePreview.geo.userLocationInactive')
                }}
              </span>
            </div>

            <button
              type="button"
              data-testid="codex-wire-preview-refresh-geo-btn"
              :disabled="refreshingGeo || loading"
              class="inline-flex items-center gap-1.5 rounded-lg border border-gray-200 bg-white px-2.5 py-1 text-xs font-medium text-gray-700 transition-colors hover:bg-gray-100 disabled:cursor-not-allowed disabled:opacity-60 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-200 dark:hover:bg-dark-600"
              @click="handleRefreshGeo"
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

          <div class="grid grid-cols-2 gap-3 p-3.5 text-xs sm:grid-cols-3">
            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.geo.proxyStatus') }}
              </div>
              <div class="mt-0.5 flex flex-wrap items-center gap-1.5 font-medium text-gray-800 dark:text-gray-200">
                <span>
                  {{
                    preview.geo.proxy_bound
                      ? t('admin.accounts.codexWirePreview.geo.proxyBound')
                      : t('admin.accounts.codexWirePreview.geo.proxyDirect')
                  }}
                </span>
                <span
                  v-if="preview.geo.proxy_bound && preview.geo.proxy_scheme"
                  class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-[10px] uppercase text-gray-600 dark:bg-dark-700 dark:text-gray-300"
                >
                  {{ preview.geo.proxy_scheme }}
                </span>
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.geo.mode') }}
              </div>
              <div class="mt-0.5 flex flex-wrap items-center gap-1.5">
                <span class="rounded-md bg-gray-100 px-2 py-0.5 font-medium text-gray-800 dark:bg-dark-700 dark:text-gray-200">
                  {{ geoModeLabel(preview.geo.mode) }}
                </span>
                <span
                  v-if="preview.geo.mode === 'manual' && preview.geo.manual_timezone"
                  class="font-mono text-[11px] text-gray-500 dark:text-gray-400"
                >
                  {{ preview.geo.manual_timezone }}
                </span>
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.geo.effectiveTimezone') }}
              </div>
              <div class="mt-0.5 font-mono font-medium text-gray-900 dark:text-gray-100">
                {{ preview.geo.effective_timezone || '—' }}
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.geo.exitIp') }}
              </div>
              <div class="mt-0.5 font-mono text-gray-800 dark:text-gray-200">
                {{ preview.geo.resolved_ip || '—' }}
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.geo.location') }}
              </div>
              <div class="mt-0.5 text-gray-800 dark:text-gray-200">
                {{ resolvedLocationSummary || '—' }}
              </div>
            </div>

            <div>
              <div class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.codexWirePreview.geo.resolvedAt') }}
              </div>
              <div class="mt-0.5 font-mono text-[11px] text-gray-600 dark:text-gray-300">
                {{ preview.geo.resolved_at || '—' }}
              </div>
            </div>
          </div>
        </section>
      </div>
    </div>

    <template #footer>
      <div class="flex items-center justify-end gap-3">
        <button
          type="button"
          data-testid="codex-wire-preview-reload-btn"
          :disabled="loading || refreshingGeo || !account"
          class="inline-flex items-center gap-1.5 rounded-lg border border-gray-200 bg-white px-3.5 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-50 disabled:cursor-not-allowed disabled:opacity-50 dark:border-dark-500 dark:bg-dark-700 dark:text-gray-200 dark:hover:bg-dark-600"
          @click="loadPreview"
        >
          <Icon
            name="refresh"
            size="sm"
            :class="loading ? 'animate-spin' : ''"
            :stroke-width="2"
          />
          <span>{{ t('admin.accounts.codexWirePreview.reload') }}</span>
        </button>
        <button
          type="button"
          class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500"
          @click="handleClose"
        >
          {{ t('common.close') }}
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import axios from 'axios'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { Icon } from '@/components/icons'
import { adminAPI } from '@/api/admin'
import type { CodexWireGeoRefreshResult, CodexWirePreviewResult } from '@/api/admin/accounts'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'
import { formatCodexClientProfileSummary } from '@/utils/codexAccountExtra'
import type { Account } from '@/types'

const { t } = useI18n()
const appStore = useAppStore()

const props = withDefaults(defineProps<{
  show: boolean
  account: Account | null
  zIndex?: number
}>(), {
  zIndex: 50
})

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'geo-refreshed', result: CodexWireGeoRefreshResult): void
}>()

const loading = ref(false)
const refreshingGeo = ref(false)
const preview = ref<CodexWirePreviewResult | null>(null)
const errorMessage = ref('')
const copiedUA = ref(false)

let previewAbortController: AbortController | null = null
let geoAbortController: AbortController | null = null
let copyResetTimer: ReturnType<typeof setTimeout> | null = null
let requestSeq = 0
let geoRefreshSeq = 0

const isAbortError = (err: unknown): boolean => {
  if (axios.isCancel(err)) return true
  if (err && typeof err === 'object') {
    const e = err as { code?: string; name?: string }
    if (e.code === 'ERR_CANCELED' || e.name === 'AbortError' || e.name === 'CanceledError') {
      return true
    }
  }
  return false
}

const abortInFlight = () => {
  if (previewAbortController) {
    previewAbortController.abort()
    previewAbortController = null
  }
  if (geoAbortController) {
    geoAbortController.abort()
    geoAbortController = null
  }
}

const clearCopyTimer = () => {
  if (copyResetTimer) {
    clearTimeout(copyResetTimer)
    copyResetTimer = null
  }
}

const formattedAlpn = computed(() => {
  const alpn = preview.value?.tls.alpn
  if (!alpn || alpn.length === 0) return '—'
  return alpn.join(', ')
})

const formattedConfiguredProfile = computed(() => {
  const raw = preview.value?.identity.configured_profile
  if (!raw) return t('admin.accounts.codexWirePreview.identity.defaultProfile')
  const summary = formatCodexClientProfileSummary(raw)
  if (summary) return summary
  try {
    return JSON.stringify(raw)
  } catch {
    return String(raw)
  }
})

const resolvedLocationSummary = computed(() => {
  const geo = preview.value?.geo
  if (!geo) return ''
  return [geo.location_city, geo.location_region, geo.location_country]
    .map((v) => (typeof v === 'string' ? v.trim() : ''))
    .filter(Boolean)
    .join(', ')
})

const statusBadgeClass = (enabled: boolean, compact = false) => [
  'inline-flex items-center rounded-full font-medium',
  compact ? 'px-2 py-0.5 text-[11px]' : 'px-2.5 py-0.5 text-[11px]',
  enabled
    ? 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
    : 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-gray-400'
]

const identitySourceLabel = (source: string) => {
  const normalized = (source || '').trim().toLowerCase()
  if (normalized === 'default_cli' || normalized === 'default' || normalized === 'canonical_cli') {
    return t('admin.accounts.codexWirePreview.identity.sourceDefaultCli')
  }
  if (normalized === 'account_preset' || normalized === 'account_profile' || normalized === 'account') {
    return t('admin.accounts.codexWirePreview.identity.sourceAccountPreset')
  }
  if (normalized === 'force_cli' || normalized === 'force_codex_cli') {
    return t('admin.accounts.codexWirePreview.identity.sourceForceCli')
  }
  if (normalized === 'global_preset' || normalized === 'global_profile' || normalized === 'global') {
    return t('admin.accounts.codexWirePreview.identity.sourceGlobalPreset')
  }
  if (normalized === 'account_user_agent') {
    return t('admin.accounts.codexWirePreview.identity.sourceAccountUserAgent')
  }
  return source || '—'
}

const identitySourceBadgeClass = (source: string) => {
  const normalized = (source || '').trim().toLowerCase()
  if (normalized === 'force_cli' || normalized === 'force_codex_cli') {
    return 'rounded-full bg-amber-100 px-2 py-0.5 text-[11px] font-medium text-amber-800 dark:bg-amber-900/30 dark:text-amber-300'
  }
  if (
    normalized === 'account_preset' ||
    normalized === 'account_profile' ||
    normalized === 'account' ||
    normalized === 'account_user_agent'
  ) {
    return 'rounded-full bg-indigo-100 px-2 py-0.5 text-[11px] font-medium text-indigo-700 dark:bg-indigo-900/30 dark:text-indigo-300'
  }
  return 'rounded-full bg-gray-200/80 px-2 py-0.5 text-[11px] font-medium text-gray-700 dark:bg-dark-600 dark:text-gray-200'
}

const geoModeLabel = (mode: string) => {
  const normalized = (mode || '').trim().toLowerCase()
  if (normalized === 'auto') return t('admin.accounts.codexWirePreview.geo.modeAuto')
  if (normalized === 'off' || normalized === 'disabled') return t('admin.accounts.codexWirePreview.geo.modeOff')
  if (normalized === 'manual') return t('admin.accounts.codexWirePreview.geo.modeManual')
  return mode || '—'
}

const loadPreview = async () => {
  const accountId = props.account?.id
  if (!accountId || !props.show) return

  if (previewAbortController) {
    previewAbortController.abort()
  }
  const controller = new AbortController()
  previewAbortController = controller
  const seq = ++requestSeq

  loading.value = true
  errorMessage.value = ''

  try {
    const data = await adminAPI.accounts.getCodexWirePreview(accountId, controller.signal)
    if (seq !== requestSeq || !props.show || props.account?.id !== accountId) {
      return
    }
    preview.value = data
  } catch (err) {
    if (isAbortError(err) || seq !== requestSeq || !props.show || props.account?.id !== accountId) {
      return
    }
    errorMessage.value = extractApiErrorMessage(err, t('admin.accounts.codexWirePreview.loadFailed'))
  } finally {
    if (seq === requestSeq) {
      loading.value = false
      if (previewAbortController === controller) {
        previewAbortController = null
      }
    }
  }
}

const handleRefreshGeo = async () => {
  const accountId = props.account?.id
  if (!accountId || !props.show || refreshingGeo.value || loading.value) return

  if (geoAbortController) {
    geoAbortController.abort()
  }
  const controller = new AbortController()
  geoAbortController = controller
  const geoSeq = ++geoRefreshSeq

  refreshingGeo.value = true

  try {
    const refreshed = await adminAPI.accounts.refreshCodexWireGeo(accountId, controller.signal)
    if (geoSeq !== geoRefreshSeq || !props.show || props.account?.id !== accountId) {
      return
    }
    const tz = refreshed.resolved_timezone || refreshed.effective_timezone
    if (tz) {
      appStore.showSuccess(t('admin.accounts.openai.codexWireRefreshGeoSuccess', { timezone: tz }))
    } else {
      appStore.showInfo(t('admin.accounts.openai.codexWireRefreshGeoNoChange'))
    }
    emit('geo-refreshed', refreshed)
    refreshingGeo.value = false
    if (geoAbortController === controller) {
      geoAbortController = null
    }
    await loadPreview()
  } catch (err) {
    if (isAbortError(err) || geoSeq !== geoRefreshSeq || !props.show || props.account?.id !== accountId) {
      return
    }
    appStore.showError(extractApiErrorMessage(err, t('admin.accounts.openai.codexWireRefreshGeoFailed')))
  } finally {
    const isCurrentController = geoAbortController === controller
    if (isCurrentController) {
      geoAbortController = null
    }
    if (isCurrentController || geoSeq === geoRefreshSeq) {
      refreshingGeo.value = false
    }
  }
}

const copyUserAgent = async () => {
  const ua = preview.value?.identity.user_agent
  if (!ua) return
  try {
    await navigator.clipboard?.writeText(ua)
    copiedUA.value = true
    clearCopyTimer()
    copyResetTimer = setTimeout(() => {
      copiedUA.value = false
    }, 1500)
  } catch {
    // User can still select-all from the monospace box.
  }
}

const handleClose = () => {
  requestSeq++
  geoRefreshSeq++
  abortInFlight()
  loading.value = false
  refreshingGeo.value = false
  emit('close')
}

watch(
  () => [props.show, props.account?.id] as const,
  ([visible, accountId], prev) => {
    const prevVisible = prev?.[0] ?? false
    const prevAccountId = prev?.[1]
    if (!visible) {
      requestSeq++
      geoRefreshSeq++
      abortInFlight()
      loading.value = false
      refreshingGeo.value = false
      errorMessage.value = ''
      copiedUA.value = false
      clearCopyTimer()
      return
    }
    if (!accountId) {
      requestSeq++
      geoRefreshSeq++
      abortInFlight()
      loading.value = false
      refreshingGeo.value = false
      preview.value = null
      errorMessage.value = ''
      return
    }
    if (!prevVisible || prevAccountId !== accountId) {
      geoRefreshSeq++
      abortInFlight()
      refreshingGeo.value = false
      preview.value = null
      errorMessage.value = ''
      copiedUA.value = false
      loadPreview()
    }
  },
  { immediate: true }
)

onUnmounted(() => {
  requestSeq++
  geoRefreshSeq++
  abortInFlight()
  clearCopyTimer()
})
</script>
