<template>
  <div
    class="border-t border-gray-200 pt-4 mt-4 dark:border-dark-400"
    data-testid="official-reset-sync-fields"
  >
    <div class="mb-3 flex items-start justify-between gap-3">
      <div class="min-w-0 flex-1">
        <label class="text-sm font-medium text-gray-700 dark:text-gray-300">
          {{ t("admin.groups.officialResetSync.title") }}
        </label>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
          {{ t("admin.groups.officialResetSync.hint") }}
        </p>
      </div>
      <Toggle
        data-testid="official-reset-sync-toggle"
        :aria-label="t('admin.groups.officialResetSync.enable')"
        :model-value="config.enabled"
        @update:model-value="onToggleEnabled"
      />
    </div>

    <div v-if="config.enabled" class="space-y-3">
      <div>
        <label class="input-label">
          {{ t("admin.groups.officialResetSync.triggerMode") }}
        </label>
        <Select
          data-testid="official-reset-sync-trigger-mode"
          :model-value="config.trigger_mode"
          :options="triggerModeOptions"
          @update:model-value="onTriggerModeChange"
        />
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
          {{ t("admin.groups.officialResetSync.triggerModeHint") }}
        </p>
      </div>

      <div>
        <label class="input-label">
          {{ t("admin.groups.officialResetSync.resetWindows") }}
        </label>
        <div class="mt-1.5 flex flex-wrap gap-4">
          <label class="flex items-center gap-2 text-sm text-gray-700 dark:text-gray-300">
            <input
              type="checkbox"
              data-testid="official-reset-sync-weekly"
              class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500 dark:border-dark-600 dark:bg-dark-700"
              :checked="config.reset_weekly"
              @change="onWindowChange('reset_weekly', $event)"
            />
            <span>{{ t("admin.groups.officialResetSync.resetWeekly") }}</span>
          </label>
          <label class="flex items-center gap-2 text-sm text-gray-700 dark:text-gray-300">
            <input
              type="checkbox"
              data-testid="official-reset-sync-daily"
              class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500 dark:border-dark-600 dark:bg-dark-700"
              :checked="config.reset_daily"
              @change="onWindowChange('reset_daily', $event)"
            />
            <span>{{ t("admin.groups.officialResetSync.resetDaily") }}</span>
          </label>
          <label class="flex items-center gap-2 text-sm text-gray-700 dark:text-gray-300">
            <input
              type="checkbox"
              data-testid="official-reset-sync-monthly"
              class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500 dark:border-dark-600 dark:bg-dark-700"
              :checked="config.reset_monthly"
              @change="onWindowChange('reset_monthly', $event)"
            />
            <span>{{ t("admin.groups.officialResetSync.resetMonthly") }}</span>
          </label>
        </div>

        <p
          v-if="hasWindowError"
          class="mt-2 text-xs text-red-600 dark:text-red-400"
          role="alert"
          data-testid="official-reset-sync-validation-error"
        >
          {{ t("admin.groups.officialResetSync.selectAtLeastOne") }}
        </p>
      </div>
    </div>

    <p
      v-if="config.last_synced_at"
      class="mt-2 text-xs text-gray-500 dark:text-gray-400"
      data-testid="official-reset-sync-last-synced"
    >
      {{
        t("admin.groups.officialResetSync.lastSynced", {
          time: formatDateTime(config.last_synced_at),
          count: config.last_synced_count ?? 0,
        })
      }}
    </p>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "vue-i18n";
import Toggle from "@/components/common/Toggle.vue";
import Select from "@/components/common/Select.vue";
import { formatDateTime } from "@/utils/format";
import type {
  GroupOfficialResetSyncConfig,
  OfficialResetSyncTriggerMode,
} from "@/types";

const props = defineProps<{
  modelValue: GroupOfficialResetSyncConfig;
}>();

const emit = defineEmits<{
  (event: "update:modelValue", value: GroupOfficialResetSyncConfig): void;
}>();

const { t } = useI18n();

const config = computed(() => props.modelValue);

const triggerModeOptions = computed(() => [
  {
    value: "any" as OfficialResetSyncTriggerMode,
    label: t("admin.groups.officialResetSync.triggerModeAny"),
  },
  {
    value: "all" as OfficialResetSyncTriggerMode,
    label: t("admin.groups.officialResetSync.triggerModeAll"),
  },
]);

const hasSelectedWindow = computed(
  () =>
    props.modelValue.reset_daily ||
    props.modelValue.reset_weekly ||
    props.modelValue.reset_monthly,
);

const hasWindowError = computed(
  () => props.modelValue.enabled && !hasSelectedWindow.value,
);

const emitUpdate = (patch: Partial<GroupOfficialResetSyncConfig>) => {
  emit("update:modelValue", { ...props.modelValue, ...patch });
};

const onToggleEnabled = (enabled: boolean) => {
  emitUpdate({ enabled });
};

const onTriggerModeChange = (value: string | number | boolean | null) => {
  const mode: OfficialResetSyncTriggerMode = value === "all" ? "all" : "any";
  emitUpdate({ trigger_mode: mode });
};

const onWindowChange = (
  field: "reset_daily" | "reset_weekly" | "reset_monthly",
  event: Event,
) => {
  const target = event.target as HTMLInputElement | null;
  if (!target) return;
  emitUpdate({ [field]: target.checked });
};

const validate = (): boolean => !hasWindowError.value;

const resetValidation = () => undefined;

defineExpose({ validate, resetValidation });
</script>
