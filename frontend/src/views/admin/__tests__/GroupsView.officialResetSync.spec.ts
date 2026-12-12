import { defineComponent, h, type PropType } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { createPinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminGroup } from "@/types";
import GroupsView from "@/views/admin/GroupsView.vue";

const {
  listGroups,
  createGroup,
  updateGroup,
  getModelAllowlistCandidates,
  getUsageSummary,
  getCapacitySummary,
  getLiveCapability,
  showError,
  showSuccess,
} = vi.hoisted(() => ({
  listGroups: vi.fn(),
  createGroup: vi.fn(),
  updateGroup: vi.fn(),
  getModelAllowlistCandidates: vi.fn(),
  getUsageSummary: vi.fn(),
  getCapacitySummary: vi.fn(),
  getLiveCapability: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
}));

vi.mock("@/api/admin", () => ({
  adminAPI: {
    groups: {
      list: listGroups,
      getAll: vi.fn(),
      getModelAllowlistCandidates,
      getUsageSummary,
      getCapacitySummary,
      getLiveCapability,
      create: createGroup,
      update: updateGroup,
      delete: vi.fn(),
      duplicate: vi.fn(),
      updateSortOrder: vi.fn(),
    },
    accounts: {
      list: vi.fn(),
      getById: vi.fn(),
    },
  },
}));

vi.mock("@/stores/app", () => ({
  useAppStore: () => ({
    showError,
    showSuccess,
  }),
}));

vi.mock("@/stores/onboarding", () => ({
  useOnboardingStore: () => ({
    isCurrentStep: vi.fn(() => false),
    nextStep: vi.fn(),
  }),
}));

vi.mock("vue-i18n", async () => {
  const actual = await vi.importActual<typeof import("vue-i18n")>("vue-i18n");
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) =>
        params ? `${key}:${JSON.stringify(params)}` : key,
    }),
  };
});

const makeGroup = (overrides: Partial<AdminGroup> = {}): AdminGroup => ({
  id: 101,
  name: "OpenAI Sub",
  description: null,
  platform: "openai",
  rate_multiplier: 1,
  rpm_limit: 0,
  is_exclusive: true,
  status: "active",
  subscription_type: "subscription",
  daily_limit_usd: null,
  weekly_limit_usd: 500,
  monthly_limit_usd: null,
  long_context_pricing_enabled: true,
  force_openai_fast: false,
  force_openai_ultrafast: false,
  free_openai_fast: false,
  model_pricing: [],
  profit_control_enabled: false,
  profit_min_margin: 0,
  profit_safety_buffer: 0,
  allow_image_generation: false,
  allow_batch_image_generation: false,
  image_rate_independent: false,
  image_rate_multiplier: 1,
  batch_image_discount_multiplier: 0.5,
  batch_image_hold_multiplier: 0.6,
  image_price_1k: null,
  image_price_2k: null,
  image_price_4k: null,
  video_rate_independent: false,
  video_rate_multiplier: 1,
  video_price_480p: null,
  video_price_720p: null,
  video_price_1080p: null,
  web_search_price_per_call: null,
  search_price_per_1k: null,
  audio_realtime_price_per_min: null,
  audio_tts_price_per_million_chars: null,
  audio_stt_price_per_hour: null,
  peak_rate_enabled: false,
  peak_start: "",
  peak_end: "",
  peak_rate_multiplier: 1,
  claude_code_only: false,
  fallback_group_id: null,
  fallback_group_id_on_invalid_request: null,
  allow_messages_dispatch: false,
  allow_live: false,
  require_oauth_only: false,
  require_privacy_set: false,
  created_at: "2026-06-01T00:00:00Z",
  updated_at: "2026-06-01T00:00:00Z",
  model_routing: null,
  model_routing_enabled: false,
  mcp_xml_inject: true,
  supported_model_scopes: [],
  account_count: 2,
  active_account_count: 2,
  rate_limited_account_count: 0,
  codex_models_manifest_config: {
    enabled: false,
    account_ids: [],
    fallback_to_scheduler: false,
  },
  sort_order: 1,
  ...overrides,
});

const AppLayoutStub = defineComponent({
  template: "<main><slot /></main>",
});

const TablePageLayoutStub = defineComponent({
  template:
    '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>',
});

const DataTableStub = defineComponent({
  props: {
    data: { type: Array, default: () => [] },
  },
  template:
    '<div><div v-if="data.length"><slot name="cell-actions" :row="data[0]" /></div></div>',
});

const BaseDialogStub = defineComponent({
  props: {
    show: { type: Boolean, default: false },
  },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
});

const SelectStub = defineComponent({
  name: "SelectStub",
  props: {
    modelValue: {
      type: [String, Number, Boolean, null] as PropType<
        string | number | boolean | null | undefined
      >,
      default: null,
    },
    options: {
      type: Array as PropType<
        Array<{ value: string | number | boolean | null; label: string }>
      >,
      default: () => [],
    },
  },
  emits: ["update:modelValue"],
  setup(props, { emit, attrs }) {
    return () =>
      h(
        "select",
        {
          ...attrs,
          value: props.modelValue ?? "",
          onChange: (event: Event) =>
            emit("update:modelValue", (event.target as HTMLSelectElement).value),
        },
        props.options.map((opt) =>
          h(
            "option",
            { key: String(opt.value ?? ""), value: opt.value ?? "" },
            opt.label,
          ),
        ),
      );
  },
});

const ValidatingFieldStub = defineComponent({
  setup(_, { expose }) {
    expose({ validate: () => true, resetValidation: () => undefined });
    return () => h("div");
  },
});

const mountView = () =>
  mount(GroupsView, {
    global: {
      plugins: [createPinia()],
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        DataTable: DataTableStub,
        Pagination: true,
        BaseDialog: BaseDialogStub,
        ConfirmDialog: true,
        EmptyState: true,
        Select: SelectStub,
        PlatformIcon: true,
        Icon: true,
        GroupCapacityBadge: true,
        GroupRateMultipliersModal: true,
        GroupRPMOverridesModal: true,
        ReasoningEffortPolicyFields: ValidatingFieldStub,
        CodexManifestAccountsField: ValidatingFieldStub,
        PricingEntryCard: true,
        VueDraggable: true,
      },
    },
  });

const openEditForFirstRow = async (wrapper: ReturnType<typeof mountView>) => {
  const editButton = wrapper
    .findAll("button")
    .find((button) => button.text().includes("common.edit"));
  expect(editButton).toBeTruthy();
  await editButton!.trigger("click");
  await flushPromises();
};

describe("GroupsView official Codex 7d reset sync", () => {
  beforeEach(() => {
    localStorage.clear();
    listGroups.mockReset();
    createGroup.mockReset();
    updateGroup.mockReset();
    getModelAllowlistCandidates.mockReset();
    getUsageSummary.mockReset();
    getCapacitySummary.mockReset();
    getLiveCapability.mockReset();
    showError.mockReset();
    showSuccess.mockReset();

    getModelAllowlistCandidates.mockResolvedValue([]);
    getUsageSummary.mockResolvedValue([]);
    getCapacitySummary.mockResolvedValue([]);
    getLiveCapability.mockResolvedValue({ supported: false });
    updateGroup.mockResolvedValue({});
    createGroup.mockResolvedValue({});
  });

  it("hides OfficialResetSyncFields for standard OpenAI and non-OpenAI subscription groups", async () => {
    listGroups.mockResolvedValueOnce({
      items: [makeGroup({ platform: "openai", subscription_type: "standard" })],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });

    const stdWrapper = mountView();
    await flushPromises();
    await openEditForFirstRow(stdWrapper);
    expect(
      stdWrapper.find('[data-testid="official-reset-sync-fields"]').exists(),
    ).toBe(false);
    stdWrapper.unmount();

    listGroups.mockResolvedValueOnce({
      items: [
        makeGroup({ platform: "anthropic", subscription_type: "subscription" }),
      ],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });

    const anthWrapper = mountView();
    await flushPromises();
    await openEditForFirstRow(anthWrapper);
    expect(
      anthWrapper.find('[data-testid="official-reset-sync-fields"]').exists(),
    ).toBe(false);
    anthWrapper.unmount();
  });

  it("renders defaults (any, weekly only) and submits official_reset_sync on OpenAI subscription group", async () => {
    listGroups.mockResolvedValue({
      items: [makeGroup({ official_reset_sync: undefined })],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });

    const wrapper = mountView();
    await flushPromises();
    await openEditForFirstRow(wrapper);

    expect(
      wrapper.find('[data-testid="official-reset-sync-fields"]').exists(),
    ).toBe(true);

    const toggle = wrapper.get('[data-testid="official-reset-sync-toggle"]');
    expect(toggle.attributes("aria-checked")).toBe("false");
    await toggle.trigger("click");
    await flushPromises();

    const modeSelect = wrapper.get(
      '[data-testid="official-reset-sync-trigger-mode"]',
    );
    expect((modeSelect.element as HTMLSelectElement).value).toBe("any");
    expect(
      (
        wrapper.get('[data-testid="official-reset-sync-weekly"]')
          .element as HTMLInputElement
      ).checked,
    ).toBe(true);
    expect(
      (
        wrapper.get('[data-testid="official-reset-sync-daily"]')
          .element as HTMLInputElement
      ).checked,
    ).toBe(false);
    expect(
      (
        wrapper.get('[data-testid="official-reset-sync-monthly"]')
          .element as HTMLInputElement
      ).checked,
    ).toBe(false);

    // Switch trigger mode to 'all' and enable daily window.
    await modeSelect.setValue("all");
    await wrapper.get('[data-testid="official-reset-sync-daily"]').setValue(true);
    await flushPromises();

    await wrapper.get("#edit-group-form").trigger("submit");
    await flushPromises();

    expect(updateGroup).toHaveBeenCalledTimes(1);
    const [, submittedPayload] = updateGroup.mock.calls[0];
    expect(submittedPayload.official_reset_sync).toEqual({
      enabled: true,
      trigger_mode: "all",
      reset_daily: true,
      reset_weekly: true,
      reset_monthly: false,
    });

    wrapper.unmount();
  });

  it("hydrates saved config, displays last_synced_at, and blocks submit when zero windows checked", async () => {
    listGroups.mockResolvedValue({
      items: [
        makeGroup({
          official_reset_sync: {
            enabled: true,
            trigger_mode: "all",
            reset_daily: false,
            reset_weekly: true,
            reset_monthly: false,
            last_synced_at: "2026-06-10T09:00:00Z",
            last_synced_count: 12,
          },
        }),
      ],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    });

    const wrapper = mountView();
    await flushPromises();
    await openEditForFirstRow(wrapper);

    expect(
      wrapper
        .get('[data-testid="official-reset-sync-toggle"]')
        .attributes("aria-checked"),
    ).toBe("true");
    expect(
      (
        wrapper.get('[data-testid="official-reset-sync-trigger-mode"]')
          .element as HTMLSelectElement
      ).value,
    ).toBe("all");
    const lastSyncedText = wrapper
      .get('[data-testid="official-reset-sync-last-synced"]')
      .text();
    expect(lastSyncedText).toContain("admin.groups.officialResetSync.lastSynced");
    expect(lastSyncedText).toContain('"count":12');

    // Uncheck the only selected window -> inline validation error shown and submit blocked.
    await wrapper
      .get('[data-testid="official-reset-sync-weekly"]')
      .setValue(false);
    await flushPromises();

    expect(
      wrapper
        .find('[data-testid="official-reset-sync-validation-error"]')
        .exists(),
    ).toBe(true);

    await wrapper.get("#edit-group-form").trigger("submit");
    await flushPromises();

    expect(updateGroup).not.toHaveBeenCalled();
    expect(showError).toHaveBeenCalledWith(
      "admin.groups.officialResetSync.selectAtLeastOne",
    );

    wrapper.unmount();
  });
});
