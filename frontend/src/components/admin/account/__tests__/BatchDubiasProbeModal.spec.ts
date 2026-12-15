import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import BatchDubiasProbeModal from '../BatchDubiasProbeModal.vue'
import type { DubiasProbeResult } from '@/api/admin/accounts'
import type { AccountListItem } from '@/types'

const { runDubiasProbe } = vi.hoisted(() => ({
  runDubiasProbe: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      runDubiasProbe
    }
  }
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, string | number>) => {
        if (!params) return key
        return `${key}:${JSON.stringify(params)}`
      }
    })
  }
})

function makeAccount(overrides: Partial<AccountListItem>): AccountListItem {
  return {
    id: 1,
    name: 'OpenAI #1',
    platform: 'openai',
    type: 'oauth',
    status: 'active',
    schedulable: true,
    priority: 1,
    concurrency: 5,
    credentials: {},
    extra: {},
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
    ...overrides
  } as AccountListItem
}

function makeResult(accountId: number, overrides: Partial<DubiasProbeResult> = {}): DubiasProbeResult {
  return {
    account_id: accountId,
    account_name: `Account #${accountId}`,
    platform: 'openai',
    account_type: 'oauth',
    protocol: 'responses',
    requested_model: 'gpt-5.4',
    upstream_model: 'gpt-5.4',
    observed_model: 'gpt-5.4',
    decision: 'scored',
    prediction: 'gpt-5.4',
    prediction_name: 'GPT-5.4',
    family_prediction: 'gpt-5',
    confidence: 0.96,
    ranking_score: 4.5,
    valid_challenges: 3,
    total_challenges: 3,
    top_candidates: [
      {
        model: 'gpt-5.4',
        display_name: 'GPT-5.4',
        family: 'gpt-5',
        family_name: 'GPT-5',
        score: 4.5,
        probability: 0.96
      }
    ],
    samples: [
      {
        challenge_id: 'ch-1',
        expected_count: 100,
        parsed_count: 100,
        accepted: true
      }
    ],
    duration_ms: 4200,
    ...overrides
  }
}

const dialogStubs = {
  BaseDialog: {
    props: ['show', 'title', 'width'],
    template: `<div v-if="show" class="base-dialog"><slot /><div class="dialog-footer"><slot name="footer" /></div></div>`
  },
  Icon: {
    props: ['name', 'size'],
    template: `<span :data-icon="name" />`
  }
}

describe('BatchDubiasProbeModal', () => {
  beforeEach(() => {
    runDubiasProbe.mockReset()
  })

  afterEach(() => {
    vi.clearAllMocks()
  })

  it('filters unsupported and inactive accounts by default and includes inactive when toggled off', async () => {
    const accounts: AccountListItem[] = [
      makeAccount({ id: 1, name: 'Active OpenAI', platform: 'openai', type: 'oauth', status: 'active' }),
      makeAccount({ id: 2, name: 'Inactive OpenAI', platform: 'openai', type: 'oauth', status: 'inactive' }),
      makeAccount({ id: 3, name: 'Unsupported Account', platform: 'typesafe' as AccountListItem['platform'], type: 'apikey', status: 'active' })
    ]

    const wrapper = mount(BatchDubiasProbeModal, {
      props: { show: true, accounts },
      global: { stubs: dialogStubs }
    })

    expect(wrapper.find('[data-testid="batch-dubias-row-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="batch-dubias-row-2"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="batch-dubias-row-3"]').exists()).toBe(false)

    // Uncheck "Active accounts only"
    const onlyActiveCheckbox = wrapper.find('input[type="checkbox"]')
    await onlyActiveCheckbox.setValue(false)
    await flushPromises()

    expect(wrapper.find('[data-testid="batch-dubias-row-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="batch-dubias-row-2"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="batch-dubias-row-3"]').exists()).toBe(false)
  })

  it('runs probes for all eligible accounts and allows retrying failed rows only', async () => {
    const accounts: AccountListItem[] = [
      makeAccount({ id: 1, name: 'Acc 1' }),
      makeAccount({ id: 2, name: 'Acc 2' })
    ]

    runDubiasProbe
      .mockResolvedValueOnce(makeResult(1))
      .mockRejectedValueOnce(new Error('upstream 502'))
      .mockResolvedValueOnce(makeResult(2))

    const wrapper = mount(BatchDubiasProbeModal, {
      props: { show: true, accounts },
      global: { stubs: dialogStubs }
    })

    await wrapper.find('[data-testid="batch-dubias-start"]').trigger('click')
    await flushPromises()

    expect(runDubiasProbe).toHaveBeenCalledTimes(2)
    expect(runDubiasProbe).toHaveBeenNthCalledWith(
      1,
      1,
      expect.objectContaining({ protocol: 'auto', count: 3, parallel: 3 }),
      expect.any(AbortSignal)
    )
    expect(wrapper.find('[data-testid="batch-dubias-row-1"]').text()).toContain('GPT-5.4')
    expect(wrapper.find('[data-testid="batch-dubias-row-2"]').text()).toContain('upstream 502')

    const retryFailedBtn = wrapper.find('[data-testid="batch-dubias-retry-failed"]')
    expect(retryFailedBtn.exists()).toBe(true)

    await retryFailedBtn.trigger('click')
    await flushPromises()

    expect(runDubiasProbe).toHaveBeenCalledTimes(3)
    expect(runDubiasProbe).toHaveBeenLastCalledWith(
      2,
      expect.objectContaining({ protocol: 'auto' }),
      expect.any(AbortSignal)
    )
    expect(wrapper.find('[data-testid="batch-dubias-row-2"]').text()).toContain('GPT-5.4')
    expect(wrapper.find('[data-testid="batch-dubias-retry-failed"]').exists()).toBe(false)
  })

  it('aborts in-flight probes and marks remaining rows cancelled when stopped', async () => {
    const accounts: AccountListItem[] = [
      makeAccount({ id: 10, name: 'Slow 1' }),
      makeAccount({ id: 11, name: 'Slow 2' }),
      makeAccount({ id: 12, name: 'Queued 3' })
    ]

    const signals: AbortSignal[] = []
    runDubiasProbe.mockImplementation((_id: number, _req: unknown, signal?: AbortSignal) => {
      if (signal) signals.push(signal)
      return new Promise((_resolve, reject) => {
        signal?.addEventListener('abort', () => {
          const err = new Error('canceled')
          err.name = 'AbortError'
          reject(err)
        })
      })
    })

    const wrapper = mount(BatchDubiasProbeModal, {
      props: { show: true, accounts },
      global: { stubs: dialogStubs }
    })

    await wrapper.find('[data-testid="batch-dubias-start"]').trigger('click')
    await flushPromises()

    // Default concurrency is 2, so 2 requests are in flight and 3rd is pending
    expect(signals.length).toBe(2)

    await wrapper.find('[data-testid="batch-dubias-stop"]').trigger('click')
    await flushPromises()

    expect(signals.every((s) => s.aborted)).toBe(true)
    expect(wrapper.find('[data-testid="batch-dubias-row-12"]').text()).toContain('admin.accounts.dubiasProbe.batchStatusCancelled')
  })
})
