<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.dubiasProbe.modalTitle')"
    width="wide"
    :close-on-escape="status !== 'running'"
    @close="handleClose"
  >
    <div class="space-y-4">
      <!-- Account Info Card -->
      <div
        v-if="account"
        class="flex items-center justify-between rounded-xl border border-gray-200 bg-gradient-to-r from-gray-50 to-gray-100 p-3 dark:border-dark-500 dark:from-dark-700 dark:to-dark-600"
      >
        <div class="flex items-center gap-3">
          <div
            class="flex h-10 w-10 items-center justify-center rounded-lg bg-gradient-to-br from-cyan-500 to-primary-600"
          >
            <Icon name="beaker" size="md" class="text-white" :stroke-width="2" />
          </div>
          <div>
            <div class="font-semibold text-gray-900 dark:text-gray-100">{{ account.name }}</div>
            <div class="flex flex-wrap items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
              <span
                class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500"
              >
                {{ account.platform }}
              </span>
              <span
                class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500"
              >
                {{ account.type }}
              </span>
              <span>{{ t('admin.accounts.account') }}</span>
            </div>
          </div>
        </div>
        <span
          :class="[
            'rounded-full px-2.5 py-1 text-xs font-semibold',
            account.status === 'active'
              ? 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-400'
              : 'bg-gray-100 text-gray-600 dark:bg-gray-700 dark:text-gray-400'
          ]"
        >
          {{ account.status }}
        </span>
      </div>

      <!-- Model Selection & Free-text Input -->
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <label
            for="dubias-probe-model-input"
            class="text-sm font-medium text-gray-700 dark:text-gray-300"
          >
            {{ t('admin.accounts.dubiasProbe.modelLabel') }}
          </label>
          <span v-if="loadingModels" class="text-xs text-gray-400 dark:text-gray-500">
            {{ t('common.loading') }}
          </span>
        </div>
        <div class="grid grid-cols-1 gap-2 sm:grid-cols-12">
          <div :class="availableModelOptions.length > 0 ? 'sm:col-span-7' : 'sm:col-span-12'">
            <input
              id="dubias-probe-model-input"
              v-model="modelInput"
              type="text"
              :disabled="status === 'running'"
              :placeholder="t('admin.accounts.dubiasProbe.modelPlaceholder')"
              class="input w-full font-mono text-sm"
              @input="userEditedModel = true"
            />
          </div>
          <div v-if="availableModelOptions.length > 0" class="sm:col-span-5">
            <Select
              :model-value="selectedDropdownModel"
              :options="availableModelOptions"
              :disabled="status === 'running'"
              :searchable="true"
              :placeholder="t('admin.accounts.dubiasProbe.pickAvailableModel')"
              @update:model-value="handlePickAvailableModel"
            />
          </div>
        </div>
        <p class="text-xs text-gray-500 dark:text-gray-400">
          {{ t('admin.accounts.dubiasProbe.modelHint') }}
        </p>
      </div>

      <!-- Compact Advanced Options -->
      <div class="rounded-xl border border-gray-200 bg-gray-50/70 dark:border-dark-600 dark:bg-dark-700/40">
        <button
          type="button"
          class="flex w-full items-center justify-between px-3.5 py-2.5 text-left text-xs font-medium text-gray-700 transition-colors hover:text-gray-900 dark:text-gray-300 dark:hover:text-white"
          @click="showAdvanced = !showAdvanced"
        >
          <span class="flex items-center gap-2">
            <Icon name="cog" size="sm" class="text-gray-400" />
            <span>{{ t('admin.accounts.dubiasProbe.advancedOptions') }}</span>
            <span class="font-normal text-gray-400 dark:text-gray-500">
              ({{ advancedSummary }})
            </span>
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
          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <!-- Protocol -->
            <div class="space-y-1">
              <label class="text-xs font-medium text-gray-600 dark:text-gray-300">
                {{ t('admin.accounts.dubiasProbe.protocol') }}
              </label>
              <Select
                :model-value="protocol"
                :options="protocolOptions"
                :disabled="status === 'running'"
                @update:model-value="handleProtocolChange"
              />
            </div>

            <!-- Reasoning Effort -->
            <div class="space-y-1">
              <label
                for="dubias-probe-effort"
                class="text-xs font-medium text-gray-600 dark:text-gray-300"
              >
                {{ t('admin.accounts.dubiasProbe.effort') }}
              </label>
              <input
                id="dubias-probe-effort"
                v-model="effort"
                type="text"
                :disabled="status === 'running'"
                :placeholder="t('admin.accounts.dubiasProbe.effortPlaceholder')"
                class="input w-full text-sm"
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
                  :key="`count-${n}`"
                  type="button"
                  :disabled="status === 'running' || (strict && n !== 3)"
                  :class="[
                    'flex-1 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors',
                    count === n
                      ? 'border-primary-500 bg-primary-50 text-primary-700 dark:border-primary-400 dark:bg-primary-900/30 dark:text-primary-300'
                      : 'border-gray-200 bg-white text-gray-600 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700',
                    (status === 'running' || (strict && n !== 3)) && 'cursor-not-allowed opacity-50'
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
                  :key="`parallel-${n}`"
                  type="button"
                  :disabled="status === 'running' || n > count"
                  :class="[
                    'flex-1 rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors',
                    parallel === n
                      ? 'border-primary-500 bg-primary-50 text-primary-700 dark:border-primary-400 dark:bg-primary-900/30 dark:text-primary-300'
                      : 'border-gray-200 bg-white text-gray-600 hover:bg-gray-50 dark:border-dark-500 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700',
                    (status === 'running' || n > count) && 'cursor-not-allowed opacity-50'
                  ]"
                  @click="parallel = n"
                >
                  {{ n }}
                </button>
              </div>
            </div>
          </div>

          <div class="grid grid-cols-1 gap-2.5 pt-1 sm:grid-cols-2">
            <label class="flex cursor-pointer items-start gap-2 rounded-lg border border-gray-200 bg-white p-2.5 text-xs dark:border-dark-600 dark:bg-dark-800">
              <input
                v-model="strict"
                type="checkbox"
                :disabled="status === 'running'"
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
                :disabled="status === 'running'"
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

      <!-- Running State -->
      <div
        v-if="status === 'running'"
        data-testid="dubias-probe-running"
        class="rounded-xl border border-primary-200 bg-primary-50/70 p-4 dark:border-primary-800/50 dark:bg-primary-900/20"
      >
        <div class="flex items-start gap-3">
          <Icon name="refresh" size="md" class="mt-0.5 shrink-0 animate-spin text-primary-600 dark:text-primary-400" :stroke-width="2" />
          <div class="min-w-0 flex-1 space-y-1">
            <div class="flex items-center justify-between gap-2">
              <span class="text-sm font-semibold text-primary-900 dark:text-primary-100">
                {{ t('admin.accounts.dubiasProbe.runningTitle') }}
              </span>
              <span class="rounded-full bg-primary-100 px-2 py-0.5 font-mono text-xs font-semibold text-primary-700 dark:bg-primary-900/50 dark:text-primary-300">
                {{ elapsedSeconds }}s
              </span>
            </div>
            <p class="text-xs text-primary-700 dark:text-primary-300">
              {{ t('admin.accounts.dubiasProbe.runningNote', { count }) }}
            </p>
            <p v-if="tokenizerProbe" class="text-xs text-primary-600/90 dark:text-primary-300/80">
              {{ t('admin.accounts.dubiasProbe.runningTokenizerNote') }}
            </p>
          </div>
        </div>
      </div>

      <!-- Error State -->
      <div
        v-if="status === 'error' && errorMessage"
        data-testid="dubias-probe-error"
        class="rounded-xl border border-red-200 bg-red-50 p-4 dark:border-red-800/50 dark:bg-red-900/20"
      >
        <div class="flex items-start gap-3">
          <Icon name="exclamationCircle" size="md" class="mt-0.5 shrink-0 text-red-500" :stroke-width="2" />
          <div class="min-w-0 flex-1 space-y-1">
            <div class="text-sm font-semibold text-red-800 dark:text-red-300">
              {{ errorTitle }}
            </div>
            <p class="break-words text-xs text-red-700 dark:text-red-300/90">
              {{ errorMessage }}
            </p>
          </div>
        </div>
      </div>

      <!-- Result View -->
      <div v-if="result" data-testid="dubias-probe-result" class="space-y-4">
        <!-- Verdict Card -->
        <div class="rounded-xl border border-gray-200 bg-white p-4 shadow-sm dark:border-dark-600 dark:bg-dark-800">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div class="space-y-1">
              <div class="flex flex-wrap items-center gap-2">
                <span :class="['rounded-full px-2.5 py-0.5 text-xs font-semibold', decisionBadgeClass(result.decision)]">
                  {{ decisionLabel(result.decision) }}
                </span>
                <span class="font-mono text-xs text-gray-500 dark:text-gray-400">
                  {{ result.protocol }}
                </span>
              </div>
              <div class="flex flex-wrap items-baseline gap-2">
                <span class="text-lg font-bold text-gray-900 dark:text-white" data-testid="dubias-verdict-prediction">
                  {{ result.prediction_name || result.prediction || '—' }}
                </span>
                <span
                  v-if="result.prediction && result.prediction_name && result.prediction !== result.prediction_name"
                  class="font-mono text-xs text-gray-500 dark:text-gray-400"
                >
                  {{ result.prediction }}
                </span>
              </div>
              <div class="text-xs text-gray-600 dark:text-gray-300">
                <span class="text-gray-400 dark:text-gray-500">{{ t('admin.accounts.dubiasProbe.familyPrediction') }}:</span>
                <span class="ml-1 font-medium">
                  {{ result.analysis?.family_prediction_name || result.family_prediction || '—' }}
                </span>
              </div>
            </div>

            <div v-if="result.data_built_at" class="text-right text-[11px] text-gray-400 dark:text-gray-500">
              <div>{{ t('admin.accounts.dubiasProbe.dataBuiltAt') }}</div>
              <div class="font-mono text-gray-600 dark:text-gray-300">{{ result.data_built_at }}</div>
            </div>
          </div>

          <!-- Key Metrics Grid -->
          <div class="mt-3 grid grid-cols-2 gap-2 sm:grid-cols-4">
            <div class="rounded-lg bg-gray-50 px-3 py-2 dark:bg-dark-700/70">
              <div class="text-[11px] text-gray-500 dark:text-gray-400">
                {{ t('admin.accounts.dubiasProbe.confidence') }}
              </div>
              <div class="mt-0.5 text-base font-bold text-gray-900 dark:text-white" data-testid="dubias-verdict-confidence">
                {{ formatPercent(result.confidence) }}
              </div>
              <div v-if="result.probability_status" class="truncate text-[10px] text-gray-400 dark:text-gray-500">
                {{ result.probability_status }}
              </div>
            </div>

            <div class="rounded-lg bg-gray-50 px-3 py-2 dark:bg-dark-700/70">
              <div class="text-[11px] text-gray-500 dark:text-gray-400">
                {{ t('admin.accounts.dubiasProbe.rankingScore') }}
              </div>
              <div class="mt-0.5 font-mono text-base font-bold text-gray-900 dark:text-white">
                {{ formatScore(result.ranking_score) }}
              </div>
            </div>

            <div class="rounded-lg bg-gray-50 px-3 py-2 dark:bg-dark-700/70">
              <div class="text-[11px] text-gray-500 dark:text-gray-400">
                {{ t('admin.accounts.dubiasProbe.validChallenges') }}
              </div>
              <div class="mt-0.5 font-mono text-base font-bold text-gray-900 dark:text-white">
                {{ result.valid_challenges }} / {{ result.total_challenges }}
              </div>
            </div>

            <div class="rounded-lg bg-gray-50 px-3 py-2 dark:bg-dark-700/70">
              <div class="text-[11px] text-gray-500 dark:text-gray-400">
                {{ t('admin.accounts.dubiasProbe.duration') }}
              </div>
              <div class="mt-0.5 font-mono text-base font-bold text-gray-900 dark:text-white">
                {{ formatDuration(result.duration_ms) }}
              </div>
            </div>
          </div>

          <!-- Model Trace -->
          <div class="mt-3 grid grid-cols-1 gap-2 border-t border-gray-100 pt-3 text-xs sm:grid-cols-3 dark:border-dark-700">
            <div>
              <span class="text-gray-400 dark:text-gray-500">{{ t('admin.accounts.dubiasProbe.requestedModel') }}:</span>
              <div class="mt-0.5 truncate font-mono text-gray-800 dark:text-gray-200" :title="result.requested_model">
                {{ result.requested_model || '—' }}
              </div>
            </div>
            <div>
              <span class="text-gray-400 dark:text-gray-500">{{ t('admin.accounts.dubiasProbe.upstreamModel') }}:</span>
              <div class="mt-0.5 truncate font-mono text-gray-800 dark:text-gray-200" :title="result.upstream_model">
                {{ result.upstream_model || '—' }}
              </div>
            </div>
            <div>
              <span class="text-gray-400 dark:text-gray-500">{{ t('admin.accounts.dubiasProbe.observedModel') }}:</span>
              <div class="mt-0.5 truncate font-mono text-gray-800 dark:text-gray-200" :title="result.observed_model || ''">
                {{ result.observed_model || '—' }}
              </div>
            </div>
          </div>

          <!-- Evidence or Result Error Notice -->
          <div
            v-if="result.error || result.analysis?.evidence?.reason"
            :class="[
              'mt-3 rounded-lg px-3 py-2 text-xs',
              result.error
                ? 'bg-amber-50 text-amber-800 dark:bg-amber-900/20 dark:text-amber-200'
                : 'bg-gray-50 text-gray-600 dark:bg-dark-700/60 dark:text-gray-300'
            ]"
          >
            <span v-if="result.analysis?.evidence?.label" class="mr-1.5 font-semibold">
              {{ result.analysis.evidence.label }}:
            </span>
            <span>{{ result.error || result.analysis?.evidence?.reason }}</span>
          </div>
        </div>

        <!-- Candidate Ranking Table -->
        <div
          v-if="result.top_candidates && result.top_candidates.length > 0"
          class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 text-xs font-semibold text-gray-700 dark:border-dark-700 dark:bg-dark-700/50 dark:text-gray-200">
            {{ t('admin.accounts.dubiasProbe.topCandidates') }}
          </div>
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="border-b border-gray-100 text-[11px] uppercase text-gray-400 dark:border-dark-700 dark:text-gray-500">
                <tr>
                  <th class="px-3.5 py-2 font-medium">#</th>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.candidateModel') }}</th>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.candidateFamily') }}</th>
                  <th class="px-3.5 py-2 text-right font-medium">{{ t('admin.accounts.dubiasProbe.score') }}</th>
                  <th class="px-3.5 py-2 text-right font-medium">{{ t('admin.accounts.dubiasProbe.probability') }}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                <tr
                  v-for="(cand, idx) in result.top_candidates"
                  :key="cand.model"
                  :class="idx === 0 ? 'bg-primary-50/40 dark:bg-primary-900/10' : ''"
                >
                  <td class="px-3.5 py-2 font-mono text-gray-500 dark:text-gray-400">{{ idx + 1 }}</td>
                  <td class="px-3.5 py-2">
                    <div class="font-medium text-gray-900 dark:text-gray-100">
                      {{ cand.display_name || cand.model }}
                    </div>
                    <div
                      v-if="cand.display_name && cand.display_name !== cand.model"
                      class="font-mono text-[11px] text-gray-400 dark:text-gray-500"
                    >
                      {{ cand.model }}
                    </div>
                  </td>
                  <td class="px-3.5 py-2 text-gray-600 dark:text-gray-300">
                    {{ cand.family_name || cand.family || '—' }}
                  </td>
                  <td class="px-3.5 py-2 text-right font-mono text-gray-700 dark:text-gray-200">
                    {{ formatScore(cand.score) }}
                  </td>
                  <td class="px-3.5 py-2 text-right">
                    <div class="inline-flex items-center justify-end gap-2">
                      <div
                        v-if="cand.probability != null"
                        class="hidden h-1.5 w-16 overflow-hidden rounded-full bg-gray-200 sm:block dark:bg-dark-600"
                      >
                        <div
                          class="h-full rounded-full bg-primary-500"
                          :style="{ width: `${Math.min(100, Math.max(0, cand.probability * 100))}%` }"
                        />
                      </div>
                      <span class="font-mono font-medium text-gray-800 dark:text-gray-200">
                        {{ formatPercent(cand.probability) }}
                      </span>
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Challenge Sample Details -->
        <div
          v-if="result.samples && result.samples.length > 0"
          class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 text-xs font-semibold text-gray-700 dark:border-dark-700 dark:bg-dark-700/50 dark:text-gray-200">
            {{ t('admin.accounts.dubiasProbe.samplesTitle') }}
          </div>
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="border-b border-gray-100 text-[11px] uppercase text-gray-400 dark:border-dark-700 dark:text-gray-500">
                <tr>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.challengeId') }}</th>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.parsedExpected') }}</th>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.sampleStatus') }}</th>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.responseModel') }}</th>
                  <th class="px-3.5 py-2 text-right font-medium">{{ t('admin.accounts.dubiasProbe.firstByte') }}</th>
                  <th class="px-3.5 py-2 font-medium">{{ t('admin.accounts.dubiasProbe.sampleError') }}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                <tr v-for="(sample, idx) in result.samples" :key="`${sample.challenge_id}-${idx}`">
                  <td class="px-3.5 py-2 font-mono text-gray-700 dark:text-gray-300">
                    {{ sample.challenge_id }}
                  </td>
                  <td class="px-3.5 py-2 font-mono text-gray-700 dark:text-gray-300">
                    {{ sample.parsed_count }} / {{ sample.expected_count }}
                  </td>
                  <td class="px-3.5 py-2">
                    <span
                      :class="[
                        'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium',
                        sample.accepted
                          ? 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
                          : 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
                      ]"
                    >
                      <Icon :name="sample.accepted ? 'check' : 'x'" size="xs" :stroke-width="2" />
                      {{ sample.accepted ? t('admin.accounts.dubiasProbe.accepted') : t('admin.accounts.dubiasProbe.rejected') }}
                    </span>
                  </td>
                  <td class="max-w-[160px] truncate px-3.5 py-2 font-mono text-gray-600 dark:text-gray-300" :title="sample.response_model || ''">
                    {{ sample.response_model || '—' }}
                  </td>
                  <td class="px-3.5 py-2 text-right font-mono text-gray-600 dark:text-gray-300">
                    {{ sample.first_byte_ms != null ? `${sample.first_byte_ms} ms` : '—' }}
                  </td>
                  <td class="max-w-[220px] break-words px-3.5 py-2 text-red-600 dark:text-red-400">
                    {{ sample.error || '—' }}
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Optional Tokenizer Probe Section -->
        <div
          v-if="result.tokenizer"
          data-testid="dubias-tokenizer-section"
          class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 bg-gray-50/70 px-3.5 py-2 dark:border-dark-700 dark:bg-dark-700/50">
            <span class="text-xs font-semibold text-gray-700 dark:text-gray-200">
              {{ t('admin.accounts.dubiasProbe.tokenizerSectionTitle') }}
            </span>
            <div class="flex items-center gap-2 text-[11px]">
              <span class="rounded-full bg-gray-200/80 px-2 py-0.5 font-mono text-gray-700 dark:bg-dark-600 dark:text-gray-200">
                {{ t('admin.accounts.dubiasProbe.answeredProbes', { count: result.tokenizer.answered_probes }) }}
              </span>
              <span
                v-if="result.tokenizer.baseline_drift"
                class="rounded-full bg-amber-100 px-2 py-0.5 font-medium text-amber-800 dark:bg-amber-900/30 dark:text-amber-300"
              >
                {{ t('admin.accounts.dubiasProbe.baselineDrift') }}
              </span>
            </div>
          </div>

          <div class="space-y-3 p-3.5 text-xs">
            <div
              v-if="result.tokenizer.error"
              class="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-red-700 dark:border-red-800/50 dark:bg-red-900/20 dark:text-red-300"
            >
              {{ result.tokenizer.error }}
            </div>

            <div
              v-if="result.tokenizer.verdict"
              class="flex flex-wrap items-center justify-between gap-3 rounded-lg bg-gray-50 p-3 dark:bg-dark-700/60"
            >
              <div class="space-y-1">
                <div class="flex items-center gap-2">
                  <span :class="['rounded-full px-2 py-0.5 text-[11px] font-semibold uppercase', tokenizerKindBadgeClass(result.tokenizer.verdict.kind)]">
                    {{ result.tokenizer.verdict.kind }}
                  </span>
                  <span class="font-mono font-semibold text-gray-900 dark:text-white">
                    {{ result.tokenizer.verdict.top.id }}
                  </span>
                  <span class="font-mono text-gray-600 dark:text-gray-300">
                    {{ formatPercent(result.tokenizer.verdict.confidence) }}
                  </span>
                </div>
                <div class="text-[11px] text-gray-500 dark:text-gray-400">
                  {{ t('admin.accounts.dubiasProbe.tokenizerMatched', {
                    matched: result.tokenizer.verdict.top.matched,
                    compared: result.tokenizer.verdict.top.compared,
                    overhead: result.tokenizer.verdict.top.overhead
                  }) }}
                </div>
              </div>

              <div v-if="result.tokenizer.verdict.claim" class="text-right">
                <span :class="['rounded-full px-2 py-0.5 text-[11px] font-semibold', claimBadgeClass(result.tokenizer.verdict.claim.status)]">
                  {{ t('admin.accounts.dubiasProbe.claimStatusLabel', { status: result.tokenizer.verdict.claim.status }) }}
                </span>
                <div class="mt-1 text-[11px] text-gray-500 dark:text-gray-400">
                  {{ result.tokenizer.verdict.claim.vendor }} · {{ formatPercent(result.tokenizer.verdict.claim.probability) }}
                </div>
              </div>
            </div>

            <!-- Top Labs -->
            <div v-if="result.tokenizer.top_labs && result.tokenizer.top_labs.length > 0" class="space-y-1.5">
              <div class="text-[11px] font-medium text-gray-500 dark:text-gray-400">
                {{ t('admin.accounts.dubiasProbe.topLabs') }}
              </div>
              <div class="flex flex-wrap gap-1.5">
                <span
                  v-for="lab in result.tokenizer.top_labs"
                  :key="lab.lab"
                  class="inline-flex items-center gap-1.5 rounded-lg border border-gray-200 bg-gray-50 px-2.5 py-1 dark:border-dark-600 dark:bg-dark-700"
                >
                  <span class="font-medium text-gray-800 dark:text-gray-200">{{ lab.lab_name || lab.lab }}</span>
                  <span class="font-mono text-gray-500 dark:text-gray-400">{{ formatPercent(lab.total) }}</span>
                </span>
              </div>
            </div>

            <!-- Top Classes -->
            <div v-if="result.tokenizer.top_classes && result.tokenizer.top_classes.length > 0" class="overflow-x-auto">
              <table class="w-full text-left text-xs">
                <thead class="border-b border-gray-100 text-[11px] uppercase text-gray-400 dark:border-dark-700 dark:text-gray-500">
                  <tr>
                    <th class="py-1.5 pr-3 font-medium">{{ t('admin.accounts.dubiasProbe.tokenizerClass') }}</th>
                    <th class="px-3 py-1.5 text-right font-medium">{{ t('admin.accounts.dubiasProbe.tokenizerExact') }}</th>
                    <th class="px-3 py-1.5 text-right font-medium">{{ t('admin.accounts.dubiasProbe.tokenizerRelated') }}</th>
                    <th class="px-3 py-1.5 text-right font-medium">{{ t('admin.accounts.dubiasProbe.tokenizerMatchRatio') }}</th>
                    <th class="py-1.5 pl-3 text-right font-medium">{{ t('admin.accounts.dubiasProbe.tokenizerOverhead') }}</th>
                  </tr>
                </thead>
                <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                  <tr v-for="cls in result.tokenizer.top_classes" :key="cls.id">
                    <td class="py-1.5 pr-3 font-mono text-gray-800 dark:text-gray-200">{{ cls.id }}</td>
                    <td class="px-3 py-1.5 text-right font-mono text-gray-700 dark:text-gray-300">{{ formatPercent(cls.exact) }}</td>
                    <td class="px-3 py-1.5 text-right font-mono text-gray-500 dark:text-gray-400">{{ formatPercent(cls.related) }}</td>
                    <td class="px-3 py-1.5 text-right font-mono text-gray-600 dark:text-gray-300">{{ cls.matched }} / {{ cls.compared }}</td>
                    <td class="py-1.5 pl-3 text-right font-mono text-gray-600 dark:text-gray-300">{{ cls.overhead }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex items-center justify-between gap-3">
        <div>
          <button
            v-if="status === 'running'"
            type="button"
            class="rounded-lg border border-red-200 bg-red-50 px-3.5 py-2 text-sm font-medium text-red-700 transition-colors hover:bg-red-100 dark:border-red-800/50 dark:bg-red-900/20 dark:text-red-300 dark:hover:bg-red-900/40"
            @click="cancelProbe"
          >
            {{ t('admin.accounts.dubiasProbe.cancelProbe') }}
          </button>
        </div>

        <div class="flex justify-end gap-3">
          <button
            type="button"
            class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500"
            @click="handleClose"
          >
            {{ t('common.close') }}
          </button>
          <button
            type="button"
            data-testid="dubias-probe-submit"
            :disabled="!canRun"
            :class="[
              'flex items-center gap-2 rounded-lg px-4 py-2 text-sm font-medium transition-all',
              !canRun
                ? 'cursor-not-allowed bg-primary-400 text-white'
                : status === 'done'
                  ? 'bg-green-500 text-white hover:bg-green-600'
                  : status === 'error'
                    ? 'bg-orange-500 text-white hover:bg-orange-600'
                    : 'bg-primary-500 text-white hover:bg-primary-600'
            ]"
            @click="startProbe"
          >
            <Icon
              v-if="status === 'running'"
              name="refresh"
              size="sm"
              class="animate-spin"
              :stroke-width="2"
            />
            <Icon v-else-if="status === 'idle'" name="beaker" size="sm" :stroke-width="2" />
            <Icon v-else name="refresh" size="sm" :stroke-width="2" />
            <span>
              {{
                status === 'running'
                  ? t('admin.accounts.dubiasProbe.probing')
                  : status === 'idle'
                    ? t('admin.accounts.dubiasProbe.runProbe')
                    : t('admin.accounts.dubiasProbe.runAgain')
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
import {
  getAllowedDubiasProtocols,
  getPlatformFallbackDubiasModel,
  pickDefaultDubiasModel
} from '@/utils/dubiasProbe'
import type { Account, ClaudeModel } from '@/types'

const { t } = useI18n()

const props = defineProps<{
  show: boolean
  account: Account | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

type ProbeStatus = 'idle' | 'running' | 'done' | 'error'

const status = ref<ProbeStatus>('idle')
const availableModels = ref<ClaudeModel[]>([])
const loadingModels = ref(false)
const modelInput = ref('')
const userEditedModel = ref(false)

const showAdvanced = ref(false)
const protocol = ref<DubiasProbeProtocol>('auto')
const effort = ref('')
const count = ref(3)
const parallel = ref(3)
const strict = ref(false)
const tokenizerProbe = ref(false)

const result = ref<DubiasProbeResult | null>(null)
const errorTitle = ref('')
const errorMessage = ref('')
const elapsedSeconds = ref(0)

let abortController: AbortController | null = null
let elapsedTimer: ReturnType<typeof setInterval> | null = null

const protocolOptions = computed(() =>
  getAllowedDubiasProtocols(props.account).map((value) => ({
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
  const match = availableModels.value.find((m) => m.id === modelInput.value)
  return match ? match.id : ''
})

const handleProtocolChange = (value: string | number | boolean | null) => {
  if (
    value === '' ||
    value === 'auto' ||
    value === 'responses' ||
    value === 'chat_completions' ||
    value === 'messages' ||
    value === 'gemini'
  ) {
    protocol.value = value
  }
}

const advancedSummary = computed(() => {
  const parts = [
    protocol.value === 'auto' ? t('admin.accounts.dubiasProbe.protocolAuto') : protocol.value,
    `${count.value}×${parallel.value}`
  ]
  if (strict.value) parts.push(t('admin.accounts.dubiasProbe.strictShort'))
  if (tokenizerProbe.value) parts.push(t('admin.accounts.dubiasProbe.tokenizerShort'))
  return parts.join(' · ')
})

const canRun = computed(() => Boolean(props.account) && status.value !== 'running')

const setCount = (nextCount: number) => {
  count.value = nextCount
  if (parallel.value > nextCount) {
    parallel.value = nextCount
  }
}

watch(strict, (isStrict) => {
  if (isStrict) {
    count.value = 3
  }
})

const handlePickAvailableModel = (value: string | number | boolean | null) => {
  if (typeof value === 'string' && value) {
    modelInput.value = value
    userEditedModel.value = true
  }
}

const stopElapsedTimer = () => {
  if (elapsedTimer) {
    clearInterval(elapsedTimer)
    elapsedTimer = null
  }
}

const startElapsedTimer = () => {
  stopElapsedTimer()
  elapsedSeconds.value = 0
  elapsedTimer = setInterval(() => {
    elapsedSeconds.value += 1
  }, 1000)
}

const abortInFlight = () => {
  if (abortController) {
    abortController.abort()
    abortController = null
  }
  stopElapsedTimer()
}

const resetState = () => {
  status.value = 'idle'
  result.value = null
  errorTitle.value = ''
  errorMessage.value = ''
  elapsedSeconds.value = 0
  showAdvanced.value = false
  protocol.value = 'auto'
  effort.value = ''
  count.value = 3
  parallel.value = 3
  strict.value = false
  tokenizerProbe.value = false
  userEditedModel.value = false
}

const loadAvailableModels = async (account: Account) => {
  loadingModels.value = true
  availableModels.value = []
  try {
    const models = await adminAPI.accounts.getAvailableModels(account.id)
    if (props.account?.id !== account.id || !props.show) return
    availableModels.value = models
    if (!userEditedModel.value && status.value === 'idle') {
      modelInput.value = pickDefaultDubiasModel(account.platform, models)
    }
  } catch (error) {
    console.error('Failed to load available models for dubias probe:', error)
    availableModels.value = []
  } finally {
    loadingModels.value = false
  }
}

watch(
  () => [props.show, props.account?.id] as const,
  async ([isOpen]) => {
    if (isOpen && props.account) {
      abortInFlight()
      resetState()
      modelInput.value = getPlatformFallbackDubiasModel(props.account.platform)
      await loadAvailableModels(props.account)
    } else {
      abortInFlight()
    }
  },
  { immediate: true }
)

const isAbortError = (err: unknown): boolean => {
  if (axios.isCancel(err)) return true
  if (!err || typeof err !== 'object') return false
  const e = err as { code?: string; name?: string }
  return e.code === 'ERR_CANCELED' || e.name === 'AbortError' || e.name === 'CanceledError'
}

const startProbe = async () => {
  if (!props.account || status.value === 'running') return

  abortInFlight()
  status.value = 'running'
  result.value = null
  errorTitle.value = ''
  errorMessage.value = ''
  startElapsedTimer()

  const controller = new AbortController()
  abortController = controller

  const payload: DubiasProbeRequest = {
    model: modelInput.value.trim(),
    protocol: protocol.value,
    effort: effort.value.trim(),
    count: strict.value ? 3 : count.value,
    parallel: Math.min(parallel.value, strict.value ? 3 : count.value),
    strict: strict.value,
    tokenizer_probe: tokenizerProbe.value
  }

  try {
    const res = await adminAPI.accounts.runDubiasProbe(props.account.id, payload, controller.signal)
    if (abortController !== controller) return
    result.value = res
    status.value = 'done'
  } catch (err: unknown) {
    if (abortController !== controller || isAbortError(err)) {
      if (status.value === 'running') {
        status.value = result.value ? 'done' : 'idle'
      }
      return
    }
    const apiErr = (err && typeof err === 'object' ? err : {}) as {
      status?: number
      code?: string | number
      message?: string
    }
    if (apiErr.status === 409) {
      errorTitle.value = t('admin.accounts.dubiasProbe.errorBusyTitle')
      errorMessage.value = apiErr.message || t('admin.accounts.dubiasProbe.errorBusyDetail')
    } else if (apiErr.code === 'ECONNABORTED') {
      errorTitle.value = t('admin.accounts.dubiasProbe.errorTimeoutTitle')
      errorMessage.value = t('admin.accounts.dubiasProbe.errorTimeoutDetail')
    } else {
      errorTitle.value = t('admin.accounts.dubiasProbe.errorFailedTitle')
      errorMessage.value = extractApiErrorMessage(err, t('admin.accounts.dubiasProbe.errorGeneric'))
    }
    status.value = 'error'
  } finally {
    if (abortController === controller) {
      abortController = null
      stopElapsedTimer()
    }
  }
}

const cancelProbe = () => {
  abortInFlight()
  status.value = result.value ? 'done' : 'idle'
}

const handleClose = () => {
  abortInFlight()
  emit('close')
}

onUnmounted(() => {
  abortInFlight()
})

const formatPercent = (val: number | null | undefined): string => {
  if (val == null || Number.isNaN(val)) return '—'
  return `${(val * 100).toFixed(1)}%`
}

const formatScore = (val: number | null | undefined): string => {
  if (val == null || Number.isNaN(val)) return '—'
  return val.toFixed(4)
}

const formatDuration = (ms: number | null | undefined): string => {
  if (ms == null || Number.isNaN(ms)) return '—'
  if (ms < 1000) return `${ms} ms`
  return `${(ms / 1000).toFixed(2)} s`
}

const decisionLabel = (decision: string): string => {
  switch (decision) {
    case 'scored':
      return t('admin.accounts.dubiasProbe.decisions.scored')
    case 'partial':
      return t('admin.accounts.dubiasProbe.decisions.partial')
    case 'not_model':
      return t('admin.accounts.dubiasProbe.decisions.not_model')
    case 'unscorable':
      return t('admin.accounts.dubiasProbe.decisions.unscorable')
    case 'error':
      return t('admin.accounts.dubiasProbe.decisions.error')
    default:
      return decision || '—'
  }
}

const decisionBadgeClass = (decision: string): string => {
  switch (decision) {
    case 'scored':
      return 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
    case 'partial':
      return 'bg-amber-100 text-amber-800 dark:bg-amber-900/30 dark:text-amber-300'
    case 'not_model':
      return 'bg-rose-100 text-rose-700 dark:bg-rose-900/30 dark:text-rose-300'
    default:
      return 'bg-gray-100 text-gray-700 dark:bg-dark-600 dark:text-gray-300'
  }
}

const tokenizerKindBadgeClass = (kind: string): string => {
  switch (kind) {
    case 'exact':
      return 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
    case 'related':
      return 'bg-amber-100 text-amber-800 dark:bg-amber-900/30 dark:text-amber-300'
    default:
      return 'bg-gray-200 text-gray-700 dark:bg-dark-600 dark:text-gray-300'
  }
}

const claimBadgeClass = (claimStatus: string): string => {
  switch (claimStatus) {
    case 'consistent':
      return 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
    case 'inconsistent':
      return 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
    default:
      return 'bg-amber-100 text-amber-800 dark:bg-amber-900/30 dark:text-amber-300'
  }
}
</script>
