<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.dubiasProbe.batchModalTitle')"
    width="extra-wide"
    :close-on-escape="!isRunning"
    @close="handleClose"
  >
    <div class="space-y-4">
      <!-- Scope & Eligibility Banner -->
      <div
        class="space-y-3 rounded-xl border border-gray-200 bg-gradient-to-r from-gray-50 to-gray-100 px-4 py-3 dark:border-dark-600 dark:from-dark-700 dark:to-dark-700/60"
      >
        <div class="flex flex-wrap items-center justify-between gap-3">
          <div class="flex items-center gap-3">
            <div
              class="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-gradient-to-br from-cyan-500 to-primary-600"
            >
              <Icon name="beaker" size="md" class="text-white" :stroke-width="2" />
            </div>
            <div>
              <div class="flex flex-wrap items-center gap-2">
                <span class="font-semibold text-gray-900 dark:text-gray-100">
                  {{ scopeLabel || t('admin.accounts.dubiasProbe.batchScopeAll') }}
                </span>
                <span
                  class="rounded-full bg-primary-100 px-2.5 py-0.5 text-xs font-semibold text-primary-700 dark:bg-primary-900/40 dark:text-primary-300"
                >
                  {{ t('admin.accounts.dubiasProbe.batchEligibleCount', { count: rows.length }) }}
                </span>
              </div>
              <p class="mt-0.5 text-xs text-gray-500 dark:text-gray-400">
                <template v-if="loadingAccounts">
                  {{ t('admin.accounts.dubiasProbe.batchLoadingAccounts') }}
                </template>
                <template v-else>
                  {{
                    t('admin.accounts.dubiasProbe.batchSkippedSummary', {
                      unsupported: skippedUnsupportedCount,
                      inactive: skippedInactiveCount
                    })
                  }}
                </template>
              </p>
            </div>
          </div>

          <label
            class="flex cursor-pointer items-center gap-2 rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs font-medium text-gray-700 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-200"
          >
            <input
              v-model="onlyActive"
              type="checkbox"
              :disabled="isRunning || loadingAccounts"
              class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500"
            />
            <span>{{ t('admin.accounts.dubiasProbe.batchOnlyActive') }}</span>
          </label>
        </div>

        <!-- Platform Multi-Select Filter Pills -->
        <div
          v-if="!loadingAccounts && platformTabs.length > 1"
          data-testid="batch-dubias-platform-filter"
          class="flex flex-wrap items-center gap-1.5 border-t border-gray-200/80 pt-2.5 dark:border-dark-600"
        >
          <span class="mr-1 text-xs font-medium text-gray-500 dark:text-gray-400">
            {{ t('admin.accounts.dubiasProbe.batchPlatformFilter') }}:
          </span>
          <button
            type="button"
            data-testid="batch-dubias-platform-all"
            :disabled="isRunning"
            :class="[
              'inline-flex items-center gap-1 rounded-full border px-2.5 py-1 text-xs font-medium transition-colors',
              selectedPlatforms.length === 0
                ? 'border-primary-500 bg-primary-600 text-white'
                : 'border-gray-200 bg-white text-gray-700 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-200 dark:hover:bg-dark-700',
              isRunning && 'cursor-not-allowed opacity-50'
            ]"
            @click="clearPlatformFilter"
          >
            {{ t('admin.accounts.dubiasProbe.batchPlatformAll', { count: activeFilteredSupportedAccounts.length }) }}
          </button>
          <button
            v-for="tab in platformTabs"
            :key="tab.platform"
            type="button"
            :data-testid="`batch-dubias-platform-${tab.platform}`"
            :disabled="isRunning"
            :class="[
              'inline-flex items-center gap-1 rounded-full border px-2.5 py-1 text-xs font-medium uppercase transition-colors',
              isPlatformSelected(tab.platform)
                ? 'border-primary-500 bg-primary-600 text-white'
                : 'border-gray-200 bg-white text-gray-700 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-200 dark:hover:bg-dark-700',
              isRunning && 'cursor-not-allowed opacity-50'
            ]"
            @click="togglePlatform(tab.platform)"
          >
            <Icon v-if="isPlatformSelected(tab.platform)" name="check" size="xs" />
            <span>{{ tab.platform }} ({{ tab.count }})</span>
          </button>
        </div>
      </div>

      <!-- Model Selection & Account Concurrency -->
      <div class="space-y-2.5">
        <div class="grid grid-cols-1 gap-3 md:grid-cols-12">
          <div class="space-y-1 md:col-span-9">
            <div class="flex items-center justify-between">
              <label
                for="batch-dubias-model-input"
                class="block text-xs font-medium text-gray-700 dark:text-gray-300"
              >
                {{ t('admin.accounts.dubiasProbe.batchModelOverrideLabel') }}
              </label>
              <span v-if="loadingModels" class="text-[11px] text-gray-400 dark:text-gray-500">
                {{ t('common.loading') }}
              </span>
            </div>
            <div class="grid grid-cols-1 gap-2 sm:grid-cols-12">
              <div :class="availableModelOptions.length > 0 ? 'sm:col-span-7' : 'sm:col-span-12'">
                <input
                  id="batch-dubias-model-input"
                  v-model="modelInput"
                  type="text"
                  :disabled="isRunning"
                  :placeholder="t('admin.accounts.dubiasProbe.batchModelOverridePlaceholder')"
                  class="input w-full font-mono text-sm"
                />
              </div>
              <div v-if="availableModelOptions.length > 0" class="sm:col-span-5">
                <Select
                  data-testid="batch-dubias-model-select"
                  :model-value="selectedDropdownModel"
                  :options="availableModelOptions"
                  :disabled="isRunning"
                  :searchable="true"
                  :placeholder="t('admin.accounts.dubiasProbe.pickAvailableModel')"
                  @update:model-value="handlePickAvailableModel"
                />
              </div>
            </div>
          </div>

          <div class="space-y-1 md:col-span-3">
            <label class="block text-xs font-medium text-gray-700 dark:text-gray-300">
              {{ t('admin.accounts.dubiasProbe.batchConcurrencyLabel') }}
            </label>
            <div class="flex gap-1.5">
              <button
                v-for="n in [1, 2, 3]"
                :key="`batch-concurrency-${n}`"
                type="button"
                :disabled="isRunning"
                :class="[
                  'flex-1 rounded-lg border px-3 py-2 text-xs font-medium transition-colors',
                  batchConcurrency === n
                    ? 'border-primary-500 bg-primary-50 text-primary-700 dark:border-primary-400 dark:bg-primary-900/30 dark:text-primary-300'
                    : 'border-gray-200 bg-white text-gray-600 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700',
                  isRunning && 'cursor-not-allowed opacity-50'
                ]"
                @click="batchConcurrency = n"
              >
                {{ n }}
              </button>
            </div>
          </div>
        </div>

        <!-- Collapsible Advanced Options -->
        <div class="rounded-xl border border-gray-200 bg-gray-50/70 dark:border-dark-600 dark:bg-dark-700/40">
          <button
            type="button"
            class="flex w-full items-center justify-between px-3.5 py-2 text-left text-xs font-medium text-gray-700 transition-colors hover:text-gray-900 dark:text-gray-300 dark:hover:text-white"
            @click="showAdvanced = !showAdvanced"
          >
            <span class="flex items-center gap-2">
              <Icon name="cog" size="sm" class="text-gray-400" />
              <span>{{ t('admin.accounts.dubiasProbe.advancedOptions') }}</span>
              <span class="font-normal text-gray-400 dark:text-gray-500">({{ advancedSummary }})</span>
            </span>
            <Icon
              name="chevronDown"
              size="sm"
              :class="['text-gray-400 transition-transform duration-200', showAdvanced && 'rotate-180']"
            />
          </button>

          <div
            v-if="showAdvanced"
            class="space-y-3 border-t border-gray-200 px-3.5 py-3 dark:border-dark-600"
          >
            <div class="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
              <!-- Protocol -->
              <div class="space-y-1">
                <label class="text-xs font-medium text-gray-600 dark:text-gray-300">
                  {{ t('admin.accounts.dubiasProbe.protocol') }}
                </label>
                <Select
                  data-testid="batch-dubias-protocol-select"
                  :model-value="protocol"
                  :options="protocolOptions"
                  :disabled="isRunning"
                  @update:model-value="handleProtocolChange"
                />
              </div>

              <!-- Challenge Count -->
              <div class="space-y-1">
                <label class="text-xs font-medium text-gray-600 dark:text-gray-300">
                  {{ t('admin.accounts.dubiasProbe.count') }}
                </label>
                <div class="flex gap-1.5">
                  <button
                    v-for="n in [1, 2, 3]"
                    :key="`batch-count-${n}`"
                    type="button"
                    :disabled="isRunning || (strict && n !== 3)"
                    :class="[
                      'flex-1 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors',
                      count === n
                        ? 'border-primary-500 bg-primary-50 text-primary-700 dark:border-primary-400 dark:bg-primary-900/30 dark:text-primary-300'
                        : 'border-gray-200 bg-white text-gray-600 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700',
                      (isRunning || (strict && n !== 3)) && 'cursor-not-allowed opacity-50'
                    ]"
                    @click="setCount(n)"
                  >
                    {{ n }}
                  </button>
                </div>
              </div>

              <!-- Parallelism -->
              <div class="space-y-1">
                <label class="text-xs font-medium text-gray-600 dark:text-gray-300">
                  {{ t('admin.accounts.dubiasProbe.parallel') }}
                </label>
                <div class="flex gap-1.5">
                  <button
                    v-for="n in [1, 2, 3]"
                    :key="`batch-parallel-${n}`"
                    type="button"
                    :disabled="isRunning || n > count"
                    :class="[
                      'flex-1 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors',
                      parallel === n
                        ? 'border-primary-500 bg-primary-50 text-primary-700 dark:border-primary-400 dark:bg-primary-900/30 dark:text-primary-300'
                        : 'border-gray-200 bg-white text-gray-600 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700',
                      (isRunning || n > count) && 'cursor-not-allowed opacity-50'
                    ]"
                    @click="parallel = n"
                  >
                    {{ n }}
                  </button>
                </div>
              </div>

              <!-- Reasoning Effort -->
              <div class="space-y-1">
                <label
                  for="batch-dubias-effort"
                  class="text-xs font-medium text-gray-600 dark:text-gray-300"
                >
                  {{ t('admin.accounts.dubiasProbe.effort') }}
                </label>
                <input
                  id="batch-dubias-effort"
                  v-model="effort"
                  type="text"
                  :disabled="isRunning"
                  :placeholder="t('admin.accounts.dubiasProbe.effortPlaceholder')"
                  class="input w-full text-sm"
                />
              </div>
            </div>

            <div class="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
              <label class="flex cursor-pointer items-start gap-2 rounded-lg border border-gray-200 bg-white p-2.5 text-xs dark:border-dark-600 dark:bg-dark-800">
                <input
                  v-model="strict"
                  type="checkbox"
                  :disabled="isRunning"
                  class="mt-0.5 h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500"
                />
                <div>
                  <div class="font-medium text-gray-800 dark:text-gray-200">
                    {{ t('admin.accounts.dubiasProbe.strict') }}
                  </div>
                  <div class="text-[11px] text-gray-500 dark:text-gray-400">
                    {{ t('admin.accounts.dubiasProbe.strictHint') }}
                  </div>
                </div>
              </label>

              <label class="flex cursor-pointer items-start gap-2 rounded-lg border border-gray-200 bg-white p-2.5 text-xs dark:border-dark-600 dark:bg-dark-800">
                <input
                  v-model="tokenizerProbe"
                  type="checkbox"
                  :disabled="isRunning"
                  class="mt-0.5 h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500"
                />
                <div>
                  <div class="font-medium text-gray-800 dark:text-gray-200">
                    {{ t('admin.accounts.dubiasProbe.tokenizerProbe') }}
                  </div>
                  <div class="text-[11px] text-gray-500 dark:text-gray-400">
                    {{ t('admin.accounts.dubiasProbe.tokenizerProbeHint') }}
                  </div>
                </div>
              </label>
            </div>
          </div>
        </div>
      </div>

      <!-- Progress & Summary Bar -->
      <div
        v-if="hasStarted || isRunning"
        data-testid="batch-dubias-progress"
        class="space-y-2.5 rounded-xl border border-gray-200 bg-gray-50/80 p-3.5 dark:border-dark-600 dark:bg-dark-700/40"
      >
        <div class="flex flex-wrap items-center justify-between gap-2 text-xs">
          <div class="flex flex-wrap items-center gap-2">
            <span class="font-semibold text-gray-800 dark:text-gray-100">
              {{
                t('admin.accounts.dubiasProbe.batchProgress', {
                  done: completedCount,
                  total: rows.length
                })
              }}
            </span>
            <span class="rounded-full bg-green-100 px-2 py-0.5 font-medium text-green-700 dark:bg-green-900/40 dark:text-green-300">
              {{ t('admin.accounts.dubiasProbe.decisions.scored') }}: {{ summaryCounts.scored }}
            </span>
            <span
              v-if="summaryCounts.partial > 0"
              class="rounded-full bg-amber-100 px-2 py-0.5 font-medium text-amber-800 dark:bg-amber-900/40 dark:text-amber-300"
            >
              {{ t('admin.accounts.dubiasProbe.decisions.partial') }}: {{ summaryCounts.partial }}
            </span>
            <span
              v-if="summaryCounts.failed > 0"
              class="rounded-full bg-red-100 px-2 py-0.5 font-medium text-red-700 dark:bg-red-900/40 dark:text-red-300"
            >
              {{ t('admin.accounts.dubiasProbe.batchFailedCount', { count: summaryCounts.failed }) }}
            </span>
            <span
              v-if="summaryCounts.running > 0"
              class="rounded-full bg-primary-100 px-2 py-0.5 font-medium text-primary-700 dark:bg-primary-900/40 dark:text-primary-300"
            >
              {{ t('admin.accounts.dubiasProbe.batchRunningCount', { count: summaryCounts.running }) }}
            </span>
          </div>
          <span class="font-mono text-gray-500 dark:text-gray-400">
            {{ progressPercent }}% · {{ elapsedSeconds }}s
          </span>
        </div>

        <div class="h-2 w-full overflow-hidden rounded-full bg-gray-200 dark:bg-dark-600">
          <div
            class="h-full rounded-full bg-gradient-to-r from-cyan-500 to-primary-600 transition-all duration-300"
            :style="{ width: `${progressPercent}%` }"
          ></div>
        </div>
      </div>

      <!-- Loading Accounts State -->
      <div
        v-if="loadingAccounts"
        class="flex items-center justify-center gap-2 rounded-xl border border-dashed border-gray-300 py-12 text-sm text-gray-500 dark:border-dark-600 dark:text-gray-400"
      >
        <Icon name="refresh" size="md" class="animate-spin text-primary-500" />
        <span>{{ t('admin.accounts.dubiasProbe.batchLoadingAccounts') }}</span>
      </div>

      <!-- Empty State -->
      <div
        v-else-if="rows.length === 0"
        data-testid="batch-dubias-empty"
        class="rounded-xl border border-dashed border-gray-300 px-4 py-10 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-gray-400"
      >
        {{ t('admin.accounts.dubiasProbe.batchNoEligibleAccounts') }}
      </div>

      <!-- Results Table -->
      <div
        v-else
        class="max-h-[50vh] overflow-auto rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
      >
        <table class="w-full text-left text-xs">
          <thead class="sticky top-0 z-10 border-b border-gray-200 bg-gray-50 text-[11px] uppercase text-gray-500 dark:border-dark-600 dark:bg-dark-700 dark:text-gray-400">
            <tr>
              <th class="px-3.5 py-2.5 font-medium">{{ t('admin.accounts.account') }}</th>
              <th class="px-3 py-2.5 font-medium">{{ t('admin.accounts.dubiasProbe.sampleStatus') }}</th>
              <th class="px-3 py-2.5 font-medium">{{ t('admin.accounts.dubiasProbe.batchPrediction') }}</th>
              <th class="px-3 py-2.5 text-right font-medium">{{ t('admin.accounts.dubiasProbe.confidence') }}</th>
              <th class="px-3 py-2.5 text-right font-medium">{{ t('admin.accounts.dubiasProbe.validChallenges') }}</th>
              <th class="px-3 py-2.5 text-right font-medium">{{ t('admin.accounts.dubiasProbe.duration') }}</th>
              <th class="px-3.5 py-2.5 text-right font-medium">{{ t('common.actions') }}</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
            <template v-for="row in rows" :key="row.account.id">
              <tr
                :data-testid="`batch-dubias-row-${row.account.id}`"
                class="transition-colors hover:bg-gray-50/70 dark:hover:bg-dark-700/40"
              >
                <td class="px-3.5 py-2.5">
                  <div class="font-medium text-gray-900 dark:text-gray-100">
                    {{ row.account.name }}
                  </div>
                  <div class="mt-0.5 flex flex-wrap items-center gap-1 text-[10px] text-gray-500 dark:text-gray-400">
                    <span class="rounded bg-gray-100 px-1.5 py-0.5 font-medium uppercase dark:bg-dark-600">
                      {{ row.account.platform }}
                    </span>
                    <span class="rounded bg-gray-100 px-1.5 py-0.5 font-medium uppercase dark:bg-dark-600">
                      {{ row.account.type }}
                    </span>
                    <span v-if="row.account.status !== 'active'" class="rounded bg-amber-100 px-1.5 py-0.5 text-amber-700 dark:bg-amber-900/40 dark:text-amber-300">
                      {{ row.account.status }}
                    </span>
                  </div>
                </td>

                <td class="px-3 py-2.5 whitespace-nowrap">
                  <span :class="['inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-semibold', rowStatusClass(row)]">
                    <Icon
                      v-if="row.state === 'running'"
                      name="refresh"
                      size="xs"
                      class="animate-spin"
                    />
                    {{ rowStatusLabel(row) }}
                  </span>
                </td>

                <td class="max-w-[280px] px-3 py-2.5">
                  <template v-if="row.result">
                    <div class="truncate font-mono font-semibold text-gray-900 dark:text-white" :title="row.result.prediction_name || row.result.prediction || '—'">
                      {{ row.result.prediction_name || row.result.prediction || '—' }}
                    </div>
                    <div class="mt-0.5 flex flex-wrap items-center gap-1.5 text-[11px] text-gray-500 dark:text-gray-400">
                      <span v-if="row.result.family_prediction">{{ row.result.family_prediction }}</span>
                      <span v-if="row.result.requested_model" class="font-mono text-[10px] text-gray-400">
                        ({{ row.result.observed_model || row.result.requested_model }})
                      </span>
                    </div>
                    <div v-if="row.result.error" class="mt-0.5 break-words text-[11px] text-red-600 dark:text-red-400">
                      {{ row.result.error }}
                    </div>
                  </template>
                  <div v-else-if="row.error" class="break-words text-[11px] text-red-600 dark:text-red-400">
                    {{ row.error }}
                  </div>
                  <span v-else class="text-gray-400">—</span>
                </td>

                <td class="px-3 py-2.5 text-right font-mono text-gray-800 dark:text-gray-200">
                  {{ formatPercent(row.result?.confidence) }}
                </td>

                <td class="px-3 py-2.5 text-right font-mono text-gray-700 dark:text-gray-300">
                  <template v-if="row.result">
                    {{ row.result.valid_challenges }} / {{ row.result.total_challenges }}
                  </template>
                  <template v-else>—</template>
                </td>

                <td class="px-3 py-2.5 text-right font-mono text-gray-600 dark:text-gray-400">
                  {{ formatDuration(row.result?.duration_ms) }}
                </td>

                <td class="px-3.5 py-2.5 text-right whitespace-nowrap">
                  <div class="inline-flex items-center gap-1.5">
                    <button
                      v-if="!isRunning && row.state !== 'running'"
                      type="button"
                      :data-testid="`batch-dubias-retry-${row.account.id}`"
                      class="rounded-md border border-gray-200 bg-white px-2 py-1 text-[11px] font-medium text-gray-700 transition-colors hover:bg-gray-100 dark:border-dark-500 dark:bg-dark-700 dark:text-gray-200 dark:hover:bg-dark-600"
                      @click="probeSingleRow(row)"
                    >
                      {{ row.state === 'pending' ? t('admin.accounts.dubiasProbe.shortAction') : t('admin.accounts.dubiasProbe.batchRetryOne') }}
                    </button>
                    <button
                      v-if="row.result"
                      type="button"
                      class="rounded-md border border-gray-200 bg-white px-2 py-1 text-[11px] font-medium text-primary-700 transition-colors hover:bg-primary-50 dark:border-dark-500 dark:bg-dark-700 dark:text-primary-300 dark:hover:bg-dark-600"
                      @click="toggleRowExpanded(row.account.id)"
                    >
                      {{
                        expandedIds.has(row.account.id)
                          ? t('admin.accounts.dubiasProbe.batchHideDetails')
                          : t('admin.accounts.dubiasProbe.batchViewDetails')
                      }}
                    </button>
                  </div>
                </td>
              </tr>

              <!-- Inline Expandable Details -->
              <tr v-if="row.result && expandedIds.has(row.account.id)" class="bg-gray-50/70 dark:bg-dark-900/40">
                <td colspan="7" class="px-4 py-3">
                  <div class="space-y-3">
                    <div class="flex flex-wrap items-center gap-x-5 gap-y-1 text-[11px] text-gray-600 dark:text-gray-300">
                      <span>
                        {{ t('admin.accounts.dubiasProbe.requestedModel') }}:
                        <strong class="font-mono text-gray-900 dark:text-white">{{ row.result.requested_model }}</strong>
                      </span>
                      <span>
                        {{ t('admin.accounts.dubiasProbe.upstreamModel') }}:
                        <strong class="font-mono text-gray-900 dark:text-white">{{ row.result.upstream_model }}</strong>
                      </span>
                      <span v-if="row.result.observed_model">
                        {{ t('admin.accounts.dubiasProbe.observedModel') }}:
                        <strong class="font-mono text-gray-900 dark:text-white">{{ row.result.observed_model }}</strong>
                      </span>
                      <span v-if="row.result.protocol">
                        {{ t('admin.accounts.dubiasProbe.protocol') }}:
                        <strong class="font-mono text-gray-900 dark:text-white">{{ row.result.protocol }}</strong>
                      </span>
                    </div>

                    <div class="grid grid-cols-1 gap-3 lg:grid-cols-2">
                      <!-- Top Candidates -->
                      <div
                        v-if="row.result.top_candidates && row.result.top_candidates.length > 0"
                        class="overflow-hidden rounded-lg border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
                      >
                        <div class="border-b border-gray-100 bg-gray-50/80 px-3 py-1.5 text-[11px] font-semibold text-gray-700 dark:border-dark-700 dark:bg-dark-700/50 dark:text-gray-200">
                          {{ t('admin.accounts.dubiasProbe.topCandidates') }}
                        </div>
                        <table class="w-full text-left text-[11px]">
                          <thead class="border-b border-gray-100 text-[10px] uppercase text-gray-400 dark:border-dark-700">
                            <tr>
                              <th class="px-3 py-1.5">#</th>
                              <th class="px-2 py-1.5">{{ t('admin.accounts.dubiasProbe.candidateModel') }}</th>
                              <th class="px-2 py-1.5 text-right">{{ t('admin.accounts.dubiasProbe.score') }}</th>
                              <th class="px-3 py-1.5 text-right">{{ t('admin.accounts.dubiasProbe.probability') }}</th>
                            </tr>
                          </thead>
                          <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                            <tr v-for="(cand, idx) in row.result.top_candidates" :key="`${row.account.id}-${cand.model}`">
                              <td class="px-3 py-1 font-mono text-gray-400">{{ idx + 1 }}</td>
                              <td class="px-2 py-1 font-mono text-gray-800 dark:text-gray-200">{{ cand.display_name || cand.model }}</td>
                              <td class="px-2 py-1 text-right font-mono">{{ formatScore(cand.score) }}</td>
                              <td class="px-3 py-1 text-right font-mono">{{ formatPercent(cand.probability) }}</td>
                            </tr>
                          </tbody>
                        </table>
                      </div>

                      <!-- Samples -->
                      <div
                        v-if="row.result.samples && row.result.samples.length > 0"
                        class="overflow-hidden rounded-lg border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
                      >
                        <div class="border-b border-gray-100 bg-gray-50/80 px-3 py-1.5 text-[11px] font-semibold text-gray-700 dark:border-dark-700 dark:bg-dark-700/50 dark:text-gray-200">
                          {{ t('admin.accounts.dubiasProbe.samplesTitle') }}
                        </div>
                        <table class="w-full text-left text-[11px]">
                          <thead class="border-b border-gray-100 text-[10px] uppercase text-gray-400 dark:border-dark-700">
                            <tr>
                              <th class="px-3 py-1.5">{{ t('admin.accounts.dubiasProbe.challengeId') }}</th>
                              <th class="px-2 py-1.5">{{ t('admin.accounts.dubiasProbe.parsedExpected') }}</th>
                              <th class="px-2 py-1.5">{{ t('admin.accounts.dubiasProbe.sampleStatus') }}</th>
                              <th class="px-3 py-1.5">{{ t('admin.accounts.dubiasProbe.sampleError') }}</th>
                            </tr>
                          </thead>
                          <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                            <tr v-for="sample in row.result.samples" :key="`${row.account.id}-${sample.challenge_id}`">
                              <td class="px-3 py-1 font-mono text-gray-700 dark:text-gray-300">{{ sample.challenge_id }}</td>
                              <td class="px-2 py-1 font-mono">{{ sample.parsed_count }} / {{ sample.expected_count }}</td>
                              <td class="px-2 py-1">
                                <span
                                  :class="[
                                    'rounded-full px-1.5 py-0.5 text-[10px] font-medium',
                                    sample.accepted
                                      ? 'bg-green-100 text-green-700 dark:bg-green-900/40 dark:text-green-300'
                                      : 'bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300'
                                  ]"
                                >
                                  {{ sample.accepted ? t('admin.accounts.dubiasProbe.accepted') : t('admin.accounts.dubiasProbe.rejected') }}
                                </span>
                              </td>
                              <td class="max-w-[200px] break-words px-3 py-1 text-red-600 dark:text-red-400">
                                {{ sample.error || '—' }}
                              </td>
                            </tr>
                          </tbody>
                        </table>
                      </div>
                    </div>
                  </div>
                </td>
              </tr>
            </template>
          </tbody>
        </table>
      </div>
    </div>

    <template #footer>
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <button
            v-if="isRunning"
            type="button"
            data-testid="batch-dubias-stop"
            class="rounded-lg border border-red-200 bg-red-50 px-3.5 py-2 text-sm font-medium text-red-700 transition-colors hover:bg-red-100 dark:border-red-800/50 dark:bg-red-900/20 dark:text-red-300 dark:hover:bg-red-900/40"
            @click="stopBatch"
          >
            {{ t('admin.accounts.dubiasProbe.batchStop') }}
          </button>
          <button
            v-else-if="failedRows.length > 0"
            type="button"
            data-testid="batch-dubias-retry-failed"
            class="rounded-lg border border-amber-200 bg-amber-50 px-3.5 py-2 text-sm font-medium text-amber-800 transition-colors hover:bg-amber-100 dark:border-amber-800/50 dark:bg-amber-900/20 dark:text-amber-300 dark:hover:bg-amber-900/40"
            @click="retryFailed"
          >
            {{ t('admin.accounts.dubiasProbe.batchRetryFailed', { count: failedRows.length }) }}
          </button>
        </div>

        <div class="flex items-center gap-2">
          <button
            type="button"
            class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500"
            @click="handleClose"
          >
            {{ t('common.close') }}
          </button>
          <button
            type="button"
            data-testid="batch-dubias-start"
            :disabled="!canStart"
            :class="[
              'flex items-center gap-2 rounded-lg px-4 py-2 text-sm font-medium text-white transition-all',
              !canStart
                ? 'cursor-not-allowed bg-primary-400 opacity-60'
                : 'bg-primary-600 hover:bg-primary-700'
            ]"
            @click="startBatch"
          >
            <Icon
              v-if="isRunning"
              name="refresh"
              size="sm"
              class="animate-spin"
              :stroke-width="2"
            />
            <Icon v-else name="beaker" size="sm" :stroke-width="2" />
            <span>
              {{
                isRunning
                  ? t('admin.accounts.dubiasProbe.probing')
                  : hasStarted
                    ? t('admin.accounts.dubiasProbe.batchRunAgain')
                    : t('admin.accounts.dubiasProbe.batchStartAll', { count: rows.length })
              }}
            </span>
          </button>
        </div>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import axios from 'axios'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Select from '@/components/common/Select.vue'
import { Icon } from '@/components/icons'
import { adminAPI } from '@/api/admin'
import type { DubiasProbeProtocol, DubiasProbeRequest, DubiasProbeResult } from '@/api/admin/accounts'
import { extractApiErrorMessage } from '@/utils/apiError'
import { getAllowedDubiasProtocols, supportsDubiasProbe } from '@/utils/dubiasProbe'
import type { AccountListItem, ClaudeModel } from '@/types'

const { t } = useI18n()

const props = withDefaults(
  defineProps<{
    show: boolean
    accounts: AccountListItem[]
    loadingAccounts?: boolean
    scopeLabel?: string
  }>(),
  {
    loadingAccounts: false,
    scopeLabel: ''
  }
)

const emit = defineEmits<{
  (e: 'close'): void
}>()

type RowState = 'pending' | 'running' | 'done' | 'error' | 'cancelled'

interface BatchProbeRow {
  account: AccountListItem
  state: RowState
  result: DubiasProbeResult | null
  error: string
}

const onlyActive = ref(true)
const selectedPlatforms = ref<string[]>([])
const modelInput = ref('')
const availableModels = ref<ClaudeModel[]>([])
const loadingModels = ref(false)
const batchConcurrency = ref(2)
const showAdvanced = ref(false)
const protocol = ref<DubiasProbeProtocol>('auto')
const count = ref(3)
const parallel = ref(3)
const effort = ref('')
const strict = ref(false)
const tokenizerProbe = ref(false)

const rows = ref<BatchProbeRow[]>([])
const isRunning = ref(false)
const hasStarted = ref(false)
const elapsedSeconds = ref(0)
const expandedIds = ref<Set<number>>(new Set())

let stopRequested = false
let runToken = 0
let modelsLoadSeq = 0
const activeControllers = new Set<AbortController>()
const platformModelsCache = new Map<string, ClaudeModel[]>()
let elapsedTimer: ReturnType<typeof setInterval> | null = null

const supportedAccounts = computed(() => props.accounts.filter((acc) => supportsDubiasProbe(acc)))
const skippedUnsupportedCount = computed(() => props.accounts.length - supportedAccounts.value.length)
const skippedInactiveCount = computed(() =>
  onlyActive.value ? supportedAccounts.value.filter((acc) => acc.status !== 'active').length : 0
)

const activeFilteredSupportedAccounts = computed(() =>
  onlyActive.value
    ? supportedAccounts.value.filter((acc) => acc.status === 'active')
    : supportedAccounts.value
)

const platformTabs = computed(() => {
  const counts = new Map<string, number>()
  for (const acc of activeFilteredSupportedAccounts.value) {
    const key = (acc.platform || '').trim().toLowerCase()
    if (!key) continue
    counts.set(key, (counts.get(key) || 0) + 1)
  }
  return Array.from(counts.entries()).map(([platform, count]) => ({ platform, count }))
})

const isPlatformSelected = (platform: string): boolean => selectedPlatforms.value.includes(platform)

const clearPlatformFilter = () => {
  selectedPlatforms.value = []
}

const togglePlatform = (platform: string) => {
  const current = selectedPlatforms.value
  let next: string[]
  if (current.includes(platform)) {
    next = current.filter((p) => p !== platform)
  } else {
    next = [...current, platform]
  }
  if (next.length === 0 || next.length >= platformTabs.value.length) {
    selectedPlatforms.value = []
  } else {
    selectedPlatforms.value = next
  }
}

const targetAccounts = computed(() => {
  const list = activeFilteredSupportedAccounts.value
  if (selectedPlatforms.value.length === 0) return list
  const allowed = new Set(selectedPlatforms.value)
  return list.filter((acc) => allowed.has((acc.platform || '').trim().toLowerCase()))
})

const allowedProtocols = computed<DubiasProbeProtocol[]>(() => {
  const list = targetAccounts.value
  if (list.length === 0) return ['auto']
  let intersection = getAllowedDubiasProtocols(list[0])
  for (let i = 1; i < list.length; i++) {
    const next = new Set(getAllowedDubiasProtocols(list[i]))
    intersection = intersection.filter((p) => next.has(p))
  }
  if (!intersection.includes('auto')) {
    intersection.unshift('auto')
  }
  return intersection
})

const protocolOptions = computed(() =>
  allowedProtocols.value.map((value) => ({
    value,
    label: value === 'auto' ? t('admin.accounts.dubiasProbe.protocolAuto') : value
  }))
)

const availableModelOptions = computed(() =>
  availableModels.value.map((m) => ({
    value: m.id,
    label: m.display_name || m.id
  }))
)

const selectedDropdownModel = computed(() => {
  const trimmed = modelInput.value.trim()
  return availableModels.value.some((m) => m.id === trimmed) ? trimmed : ''
})

const handlePickAvailableModel = (val: string | number | boolean | null) => {
  if (typeof val === 'string' && val.trim()) {
    modelInput.value = val.trim()
  }
}

const handleProtocolChange = (val: string | number | boolean | null) => {
  if (typeof val === 'string' && allowedProtocols.value.includes(val as DubiasProbeProtocol)) {
    protocol.value = val as DubiasProbeProtocol
  }
}

const loadAvailableModelsForTargets = async () => {
  const targets = targetAccounts.value
  const seq = ++modelsLoadSeq
  if (!props.show || targets.length === 0) {
    availableModels.value = []
    loadingModels.value = false
    return
  }

  // Pick one representative account per (platform, type) so we don't spam N requests.
  const representatives: Array<{ cacheKey: string; account: AccountListItem }> = []
  const seenKeys = new Set<string>()
  for (const acc of targets) {
    const cacheKey = `${(acc.platform || '').toLowerCase()}:${(acc.type || '').toLowerCase()}`
    if (seenKeys.has(cacheKey)) continue
    seenKeys.add(cacheKey)
    representatives.push({ cacheKey, account: acc })
  }

  const allCached = representatives.every((r) => platformModelsCache.has(r.cacheKey))
  if (!allCached) {
    loadingModels.value = true
  }

  try {
    const fetchedLists = await Promise.all(
      representatives.map(async ({ cacheKey, account }) => {
        const cached = platformModelsCache.get(cacheKey)
        if (cached) return cached
        try {
          const models = await adminAPI.accounts.getAvailableModels(account.id)
          const normalized = Array.isArray(models) ? models : []
          platformModelsCache.set(cacheKey, normalized)
          return normalized
        } catch {
          return [] as ClaudeModel[]
        }
      })
    )
    if (seq !== modelsLoadSeq) return

    const dedup = new Map<string, ClaudeModel>()
    for (const list of fetchedLists) {
      for (const m of list) {
        if (m?.id && !dedup.has(m.id)) {
          dedup.set(m.id, m)
        }
      }
    }
    availableModels.value = Array.from(dedup.values())
  } finally {
    if (seq === modelsLoadSeq) {
      loadingModels.value = false
    }
  }
}

const rebuildRows = () => {
  const prevById = new Map(rows.value.map((r) => [r.account.id, r]))
  rows.value = targetAccounts.value.map((account) => {
    const existing = prevById.get(account.id)
    if (existing) {
      return { ...existing, account }
    }
    return {
      account,
      state: 'pending',
      result: null,
      error: ''
    }
  })
}

watch(
  () => props.show,
  (visible, wasVisible) => {
    if (!visible) {
      stopAllActive()
      modelsLoadSeq += 1
      return
    }
    if (!wasVisible) {
      selectedPlatforms.value = []
      modelInput.value = ''
      protocol.value = 'auto'
      hasStarted.value = false
      elapsedSeconds.value = 0
      expandedIds.value = new Set()
      rows.value = []
      platformModelsCache.clear()
      rebuildRows()
      void loadAvailableModelsForTargets()
    }
  },
  { immediate: true }
)

watch(
  () => [props.accounts, onlyActive.value, selectedPlatforms.value] as const,
  () => {
    if (!props.show || isRunning.value) return
    if (selectedPlatforms.value.length > 0) {
      const valid = new Set(platformTabs.value.map((tab) => tab.platform))
      const pruned = selectedPlatforms.value.filter((p) => valid.has(p))
      if (pruned.length !== selectedPlatforms.value.length) {
        selectedPlatforms.value = pruned.length >= platformTabs.value.length ? [] : pruned
        return
      }
    }
    rebuildRows()
    if (!rows.value.some((r) => r.state !== 'pending')) {
      hasStarted.value = false
      elapsedSeconds.value = 0
    }
    void loadAvailableModelsForTargets()
  }
)

watch(allowedProtocols, (allowed) => {
  if (!allowed.includes(protocol.value)) {
    protocol.value = 'auto'
  }
})

watch(strict, (val) => {
  if (val) {
    count.value = 3
  }
})

const setCount = (n: number) => {
  count.value = n
  if (parallel.value > n) {
    parallel.value = n
  }
}

const advancedSummary = computed(() => {
  const parts = [
    protocol.value === 'auto' ? t('admin.accounts.dubiasProbe.protocolAuto') : protocol.value,
    `${count.value}x`,
    `p=${parallel.value}`
  ]
  if (strict.value) parts.push(t('admin.accounts.dubiasProbe.strictShort'))
  if (tokenizerProbe.value) parts.push(t('admin.accounts.dubiasProbe.tokenizerShort'))
  if (effort.value.trim()) parts.push(effort.value.trim())
  return parts.join(' · ')
})

const completedCount = computed(
  () => rows.value.filter((r) => r.state === 'done' || r.state === 'error' || r.state === 'cancelled').length
)

const progressPercent = computed(() => {
  if (rows.value.length === 0) return 0
  return Math.round((completedCount.value / rows.value.length) * 100)
})

const summaryCounts = computed(() => {
  let scored = 0
  let partial = 0
  let failed = 0
  let running = 0
  for (const r of rows.value) {
    if (r.state === 'running') {
      running++
    } else if (r.state === 'error') {
      failed++
    } else if (r.state === 'done' && r.result) {
      if (r.result.decision === 'scored') {
        scored++
      } else if (r.result.decision === 'partial') {
        partial++
      } else {
        failed++
      }
    }
  }
  return { scored, partial, failed, running }
})

const failedRows = computed(() =>
  rows.value.filter(
    (r) =>
      r.state === 'error' ||
      r.state === 'cancelled' ||
      (r.state === 'done' && r.result && r.result.decision !== 'scored' && r.result.decision !== 'partial')
  )
)

const canStart = computed(() => !props.loadingAccounts && !isRunning.value && rows.value.length > 0)

const buildRequestPayload = (): DubiasProbeRequest => {
  const payload: DubiasProbeRequest = {
    protocol: protocol.value,
    count: count.value,
    parallel: parallel.value,
    strict: strict.value,
    tokenizer_probe: tokenizerProbe.value
  }
  const trimmedModel = modelInput.value.trim()
  if (trimmedModel) {
    payload.model = trimmedModel
  }
  const trimmedEffort = effort.value.trim()
  if (trimmedEffort) {
    payload.effort = trimmedEffort
  }
  return payload
}

const formatProbeError = (err: unknown): string => {
  const axiosErr = err as { response?: { status?: number }; code?: string; message?: string }
  if (axiosErr?.response?.status === 409) {
    return t('admin.accounts.dubiasProbe.errorBusyDetail')
  }
  if (axiosErr?.code === 'ECONNABORTED' || String(axiosErr?.message || '').toLowerCase().includes('timeout')) {
    return t('admin.accounts.dubiasProbe.errorTimeoutDetail')
  }
  return extractApiErrorMessage(err, t('admin.accounts.dubiasProbe.errorGeneric'))
}

const startTimer = () => {
  stopTimer()
  elapsedSeconds.value = 0
  elapsedTimer = setInterval(() => {
    elapsedSeconds.value += 1
  }, 1000)
}

const stopTimer = () => {
  if (elapsedTimer) {
    clearInterval(elapsedTimer)
    elapsedTimer = null
  }
}

const stopAllActive = () => {
  stopRequested = true
  runToken += 1
  for (const ctrl of activeControllers) {
    ctrl.abort()
  }
  activeControllers.clear()
  stopTimer()
  isRunning.value = false
}

const runOneAccount = async (row: BatchProbeRow, payload: DubiasProbeRequest, token: number) => {
  row.state = 'running'
  row.result = null
  row.error = ''
  const controller = new AbortController()
  activeControllers.add(controller)
  try {
    const res = await adminAPI.accounts.runDubiasProbe(row.account.id, payload, controller.signal)
    if (token !== runToken) return
    row.result = res
    row.state = 'done'
  } catch (err) {
    if (axios.isCancel(err) || (err as { name?: string })?.name === 'CanceledError' || (err as { name?: string })?.name === 'AbortError') {
      row.state = 'cancelled'
      return
    }
    if (token !== runToken) return
    row.error = formatProbeError(err)
    row.state = 'error'
  } finally {
    activeControllers.delete(controller)
  }
}

const runQueue = async (queue: BatchProbeRow[]) => {
  if (queue.length === 0 || isRunning.value) return
  stopRequested = false
  const token = ++runToken
  isRunning.value = true
  hasStarted.value = true
  startTimer()

  for (const row of queue) {
    row.state = 'pending'
    row.result = null
    row.error = ''
  }

  const payload = buildRequestPayload()
  let cursor = 0
  const workerCount = Math.min(batchConcurrency.value, queue.length)

  const worker = async () => {
    while (!stopRequested && token === runToken) {
      const idx = cursor++
      if (idx >= queue.length) return
      await runOneAccount(queue[idx], payload, token)
    }
  }

  try {
    await Promise.all(Array.from({ length: workerCount }, () => worker()))
  } finally {
    if (token === runToken) {
      if (stopRequested) {
        for (const row of queue) {
          if (row.state === 'pending') {
            row.state = 'cancelled'
          }
        }
      }
      isRunning.value = false
      stopTimer()
    }
  }
}

const startBatch = () => {
  expandedIds.value = new Set()
  void runQueue(rows.value)
}

const retryFailed = () => {
  void runQueue(failedRows.value)
}

const probeSingleRow = (row: BatchProbeRow) => {
  void runQueue([row])
}

const stopBatch = () => {
  stopRequested = true
  for (const ctrl of activeControllers) {
    ctrl.abort()
  }
  activeControllers.clear()
  for (const row of rows.value) {
    if (row.state === 'pending' || row.state === 'running') {
      row.state = 'cancelled'
    }
  }
  isRunning.value = false
  stopTimer()
}

const toggleRowExpanded = (id: number) => {
  const next = new Set(expandedIds.value)
  if (next.has(id)) {
    next.delete(id)
  } else {
    next.add(id)
  }
  expandedIds.value = next
}

const rowStatusLabel = (row: BatchProbeRow): string => {
  switch (row.state) {
    case 'pending':
      return t('admin.accounts.dubiasProbe.batchStatusPending')
    case 'running':
      return t('admin.accounts.dubiasProbe.probing')
    case 'cancelled':
      return t('admin.accounts.dubiasProbe.batchStatusCancelled')
    case 'error':
      return t('admin.accounts.dubiasProbe.decisions.error')
    case 'done': {
      const d = row.result?.decision || 'error'
      const key = `admin.accounts.dubiasProbe.decisions.${d}`
      const translated = t(key)
      return translated === key ? d : translated
    }
  }
}

const rowStatusClass = (row: BatchProbeRow): string => {
  if (row.state === 'pending') {
    return 'bg-gray-100 text-gray-600 dark:bg-dark-600 dark:text-gray-300'
  }
  if (row.state === 'running') {
    return 'bg-primary-100 text-primary-700 dark:bg-primary-900/40 dark:text-primary-300'
  }
  if (row.state === 'cancelled') {
    return 'bg-gray-200 text-gray-600 dark:bg-dark-600 dark:text-gray-400'
  }
  if (row.state === 'error') {
    return 'bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300'
  }
  switch (row.result?.decision) {
    case 'scored':
      return 'bg-green-100 text-green-700 dark:bg-green-900/40 dark:text-green-300'
    case 'partial':
      return 'bg-amber-100 text-amber-800 dark:bg-amber-900/40 dark:text-amber-300'
    case 'not_model':
    case 'error':
      return 'bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300'
    default:
      return 'bg-gray-100 text-gray-700 dark:bg-dark-600 dark:text-gray-300'
  }
}

const formatPercent = (value?: number | null): string => {
  if (value === undefined || value === null || Number.isNaN(value)) return '—'
  const pct = value <= 1 ? value * 100 : value
  return `${pct.toFixed(1)}%`
}

const formatScore = (value?: number | null): string => {
  if (value === undefined || value === null || Number.isNaN(value)) return '—'
  return value.toFixed(3)
}

const formatDuration = (ms?: number | null): string => {
  if (ms === undefined || ms === null || Number.isNaN(ms)) return '—'
  if (ms < 1000) return `${ms}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

const handleClose = () => {
  stopAllActive()
  emit('close')
}

onUnmounted(() => {
  stopAllActive()
})
</script>
