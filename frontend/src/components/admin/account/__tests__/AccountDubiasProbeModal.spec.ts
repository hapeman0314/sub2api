import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AccountDubiasProbeModal from '../AccountDubiasProbeModal.vue'
import type { DubiasProbeResult } from '@/api/admin/accounts'
import {
  getAllowedDubiasProtocols,
  getPlatformFallbackDubiasModel,
  supportsDubiasProbe
} from '@/utils/dubiasProbe'

const { getAvailableModels, runDubiasProbe } = vi.hoisted(() => ({
  getAvailableModels: vi.fn(),
  runDubiasProbe: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getAvailableModels,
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

function makeSampleResult(overrides: Partial<DubiasProbeResult> = {}): DubiasProbeResult {
  return {
    account_id: 7,
    account_name: 'OpenAI Primary',
    platform: 'openai',
    account_type: 'oauth',
    protocol: 'responses',
    requested_model: 'gpt-5.4',
    upstream_model: 'gpt-5.4',
    observed_model: 'gpt-5.4-2026-04-01',
    data_built_at: '2026-05-01T00:00:00Z',
    decision: 'scored',
    prediction: 'gpt-5.4',
    prediction_name: 'GPT-5.4',
    family_prediction: 'gpt-5',
    confidence: 0.942,
    ranking_score: 4.8123,
    probability_status: 'reference_calibrated',
    valid_challenges: 3,
    total_challenges: 3,
    top_candidates: [
      {
        model: 'gpt-5.4',
        display_name: 'GPT-5.4',
        family: 'gpt-5',
        family_name: 'GPT-5',
        score: 4.8123,
        probability: 0.942
      },
      {
        model: 'claude-sonnet-4-6',
        display_name: 'Claude Sonnet 4.6',
        family: 'claude-4',
        family_name: 'Claude 4',
        score: 1.12,
        probability: 0.058
      }
    ],
    samples: [
      {
        challenge_id: 'ch-1',
        expected_count: 300,
        parsed_count: 300,
        accepted: true,
        response_model: 'gpt-5.4-2026-04-01',
        first_byte_ms: 420
      }
    ],
    duration_ms: 3450,
    ...overrides
  }
}

function mountModal(account: Record<string, unknown> = {
  id: 7,
  name: 'OpenAI Primary',
  platform: 'openai',
  type: 'oauth',
  status: 'active'
}) {
  return mount(AccountDubiasProbeModal, {
    props: {
      show: false,
      account
    } as any,
    global: {
      stubs: {
        BaseDialog: {
          props: ['show', 'title'],
          emits: ['close'],
          template: '<div v-if="show" class="dialog-stub"><slot /><slot name="footer" /></div>'
        },
        Select: {
          props: ['modelValue', 'options'],
          emits: ['update:modelValue'],
          template: '<div class="select-stub"></div>'
        },
        Icon: true
      }
    }
  })
}

describe('AccountDubiasProbeModal', () => {
  beforeEach(() => {
    getAvailableModels.mockReset()
    runDubiasProbe.mockReset()
    getAvailableModels.mockResolvedValue([
      { id: 'gpt-5.4', display_name: 'GPT-5.4', type: 'model', created_at: '' }
    ])
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('pre-fills platform default model and executes one-click probe with expected payload', async () => {
    runDubiasProbe.mockResolvedValue(makeSampleResult())
    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    const modelInput = wrapper.get('#dubias-probe-model-input')
    expect((modelInput.element as HTMLInputElement).value).toBe('gpt-5.4')

    await wrapper.get('[data-testid="dubias-probe-submit"]').trigger('click')
    await flushPromises()

    expect(runDubiasProbe).toHaveBeenCalledTimes(1)
    const [accountId, payload, signal] = runDubiasProbe.mock.calls[0]
    expect(accountId).toBe(7)
    expect(payload).toEqual({
      model: 'gpt-5.4',
      protocol: 'auto',
      effort: '',
      count: 3,
      parallel: 3,
      strict: false,
      tokenizer_probe: false
    })
    expect(signal).toBeInstanceOf(AbortSignal)

    expect(wrapper.get('[data-testid="dubias-verdict-prediction"]').text()).toBe('GPT-5.4')
    expect(wrapper.get('[data-testid="dubias-verdict-confidence"]').text()).toBe('94.2%')
    expect(wrapper.text()).toContain('4.8123')
    expect(wrapper.text()).toContain('3 / 3')
    expect(wrapper.text()).toContain('gpt-5.4-2026-04-01')
    expect(wrapper.text()).toContain('2026-05-01T00:00:00Z')
    expect(wrapper.text()).toContain('ch-1')
    expect(wrapper.text()).toContain('420 ms')
    expect(wrapper.find('[data-testid="dubias-tokenizer-section"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('renders optional tokenizer probe section when tokenizer summary is present', async () => {
    runDubiasProbe.mockResolvedValue(
      makeSampleResult({
        tokenizer: {
          answered_probes: 8,
          baseline_drift: true,
          verdict: {
            kind: 'exact',
            confidence: 0.991,
            top: {
              id: 'o200k_base',
              exact: 0.991,
              related: 0.004,
              matched: 8,
              compared: 8,
              overhead: 12
            },
            claim: {
              expected: ['o200k_base'],
              vendor: 'openai',
              first_party: true,
              probability: 0.995,
              status: 'consistent'
            }
          },
          top_labs: [{ lab: 'openai', lab_name: 'OpenAI', total: 0.995 }],
          top_classes: [
            { id: 'o200k_base', exact: 0.991, related: 0.004, matched: 8, compared: 8, overhead: 12 }
          ]
        }
      })
    )

    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="dubias-probe-submit"]').trigger('click')
    await flushPromises()

    const tokSection = wrapper.get('[data-testid="dubias-tokenizer-section"]')
    expect(tokSection.text()).toContain('o200k_base')
    expect(tokSection.text()).toContain('99.1%')
    expect(tokSection.text()).toContain('OpenAI')
    expect(tokSection.text()).toContain('admin.accounts.dubiasProbe.baselineDrift')
    wrapper.unmount()
  })

  it('shows busy error title on HTTP 409', async () => {
    runDubiasProbe.mockRejectedValue({
      status: 409,
      message: 'a dubias probe is already running for this account'
    })

    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="dubias-probe-submit"]').trigger('click')
    await flushPromises()

    const errBox = wrapper.get('[data-testid="dubias-probe-error"]')
    expect(errBox.text()).toContain('admin.accounts.dubiasProbe.errorBusyTitle')
    expect(errBox.text()).toContain('a dubias probe is already running for this account')
    wrapper.unmount()
  })

  it('aborts in-flight probe cleanly when modal closes', async () => {
    let capturedSignal: AbortSignal | undefined
    runDubiasProbe.mockImplementation((_id: number, _payload: unknown, signal?: AbortSignal) => {
      capturedSignal = signal
      return new Promise(() => {
        // stays pending until aborted
      })
    })

    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    await wrapper.get('[data-testid="dubias-probe-submit"]').trigger('click')
    await flushPromises()

    expect(capturedSignal).toBeDefined()
    expect(capturedSignal!.aborted).toBe(false)

    await wrapper.setProps({ show: false })
    await flushPromises()

    expect(capturedSignal!.aborted).toBe(true)
    wrapper.unmount()
  })
})

describe('dubiasProbe utils', () => {
  it.each([
    { platform: 'anthropic', type: 'oauth' },
    { platform: 'anthropic', type: 'setup-token' },
    { platform: 'anthropic', type: 'apikey' },
    { platform: 'anthropic', type: 'bedrock' },
    { platform: 'anthropic', type: 'service_account' },
    { platform: 'openai', type: 'oauth' },
    { platform: 'openai', type: 'setup-token' },
    { platform: 'openai', type: 'cpr' },
    { platform: 'openai', type: 'apikey' },
    { platform: 'gemini', type: 'apikey' },
    { platform: 'gemini', type: 'oauth' },
    { platform: 'gemini', type: 'service_account' },
    { platform: 'grok', type: 'oauth' },
    { platform: 'grok', type: 'apikey' },
    { platform: 'antigravity', type: 'oauth' },
    { platform: 'antigravity', type: 'apikey' },
    { platform: 'antigravity', type: 'upstream' },
    { platform: 'kimi', type: 'apikey' },
    { platform: 'zhipu', type: 'apikey' },
    { platform: 'deepseek', type: 'apikey' },
    { platform: 'minimax', type: 'apikey' },
    { platform: 'opencode_go', type: 'apikey' },
    { platform: 'command_code', type: 'apikey' },
    { platform: 'ollama_cloud', type: 'apikey' },
    { platform: 'cline', type: 'apikey' }
  ] as const)('allows supported account $platform/$type', (acc) => {
    expect(supportsDubiasProbe(acc)).toBe(true)
  })

  it.each([
    { platform: 'typesafe', type: 'apikey' },
    { platform: 'typesafe', type: 'oauth' },
    { platform: 'composite', type: 'apikey' },
    { platform: 'unknown_provider', type: 'apikey' },
    { platform: 'kimi', type: 'oauth' },
    { platform: 'zhipu', type: 'oauth' },
    { platform: 'deepseek', type: 'oauth' },
    { platform: 'anthropic', type: 'upstream' },
    { platform: 'openai', type: 'upstream' },
    { platform: 'openai', type: 'bedrock' },
    { platform: 'gemini', type: 'upstream' },
    { platform: 'grok', type: 'upstream' },
    { platform: 'openai', type: 'oauth', credentials: { auth_mode: 'agent_identity' } }
  ] as const)('rejects unsupported account $platform/$type', (acc) => {
    expect(supportsDubiasProbe(acc as any)).toBe(false)
  })

  it('rejects null/undefined accounts', () => {
    expect(supportsDubiasProbe(null)).toBe(false)
    expect(supportsDubiasProbe(undefined)).toBe(false)
  })

  it('filters allowed protocols by account platform and type matching backend matrix', () => {
    expect(getAllowedDubiasProtocols({ platform: 'anthropic', type: 'oauth' })).toEqual(['auto', 'messages'])
    expect(getAllowedDubiasProtocols({ platform: 'anthropic', type: 'bedrock' })).toEqual(['auto', 'messages'])
    expect(getAllowedDubiasProtocols({ platform: 'openai', type: 'oauth' })).toEqual(['auto', 'responses'])
    expect(getAllowedDubiasProtocols({ platform: 'openai', type: 'setup-token' })).toEqual(['auto', 'responses'])
    expect(getAllowedDubiasProtocols({ platform: 'openai', type: 'cpr' })).toEqual(['auto', 'responses'])
    expect(getAllowedDubiasProtocols({ platform: 'openai', type: 'apikey' })).toEqual(['auto', 'responses', 'chat_completions'])
    expect(getAllowedDubiasProtocols({ platform: 'gemini', type: 'apikey' })).toEqual(['auto', 'gemini'])
    expect(getAllowedDubiasProtocols({ platform: 'gemini', type: 'oauth' })).toEqual(['auto', 'gemini'])
    expect(getAllowedDubiasProtocols({ platform: 'grok', type: 'oauth' })).toEqual(['auto', 'responses', 'chat_completions'])
    expect(getAllowedDubiasProtocols({ platform: 'antigravity', type: 'oauth' })).toEqual(['auto', 'gemini'])
    expect(getAllowedDubiasProtocols({ platform: 'antigravity', type: 'apikey' })).toEqual(['auto', 'messages', 'gemini'])
    expect(getAllowedDubiasProtocols({ platform: 'antigravity', type: 'upstream' })).toEqual(['auto', 'messages'])
    expect(getAllowedDubiasProtocols({ platform: 'zhipu', type: 'apikey' })).toEqual(['auto', 'chat_completions', 'messages'])
    expect(getAllowedDubiasProtocols({ platform: 'deepseek', type: 'apikey' })).toEqual(['auto', 'chat_completions', 'responses', 'messages'])
    expect(getAllowedDubiasProtocols({ platform: 'cline', type: 'apikey' })).toEqual(['auto', 'chat_completions'])
  })

  it('returns backend-aligned default models for all supported platforms', () => {
    expect(getPlatformFallbackDubiasModel('openai')).toBe('gpt-5.4')
    expect(getPlatformFallbackDubiasModel('anthropic')).toBe('claude-sonnet-4-6')
    expect(getPlatformFallbackDubiasModel('antigravity')).toBe('claude-sonnet-4-6')
    expect(getPlatformFallbackDubiasModel('gemini')).toBe('gemini-3.5-flash')
    expect(getPlatformFallbackDubiasModel('grok')).toBe('grok-4.5')
    expect(getPlatformFallbackDubiasModel('kimi')).toBe('kimi-k2')
    expect(getPlatformFallbackDubiasModel('zhipu')).toBe('glm-4.7')
    expect(getPlatformFallbackDubiasModel('deepseek')).toBe('deepseek-flash')
    expect(getPlatformFallbackDubiasModel('minimax')).toBe('MiniMax-M2.5')
    expect(getPlatformFallbackDubiasModel('opencode_go')).toBe('glm-5.3')
    expect(getPlatformFallbackDubiasModel('command_code')).toBe('deepseek/deepseek-v4-flash')
    expect(getPlatformFallbackDubiasModel('ollama_cloud')).toBe('glm-5.3')
    expect(getPlatformFallbackDubiasModel('cline')).toBe('deepseek/deepseek-v4-flash')
    expect(getPlatformFallbackDubiasModel('typesafe')).toBe('')
  })
})
