import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AccountCodexWirePreviewModal from '../AccountCodexWirePreviewModal.vue'
import AccountActionMenu from '../AccountActionMenu.vue'
import type { CodexWireGeoRefreshResult, CodexWirePreviewResult } from '@/api/admin/accounts'
import type { Account } from '@/types'

const { getCodexWirePreview, refreshCodexWireGeo, showSuccess, showError, showInfo } = vi.hoisted(() => ({
  getCodexWirePreview: vi.fn(),
  refreshCodexWireGeo: vi.fn(),
  showSuccess: vi.fn(),
  showError: vi.fn(),
  showInfo: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getCodexWirePreview,
      refreshCodexWireGeo
    }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showSuccess,
    showError,
    showInfo
  })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, string | number>) =>
        params ? `${key}:${JSON.stringify(params)}` : key
    })
  }
})

function makePreview(overrides: Partial<CodexWirePreviewResult> = {}): CodexWirePreviewResult {
  return {
    account_id: 42,
    account_name: 'OpenAI Codex Primary',
    platform: 'openai',
    type: 'oauth',
    tls: {
      enabled: true,
      profile_name: 'Codex (rustls)',
      profile_id: null,
      source: 'builtin_codex_rustls',
      alpn: ['h2', 'http/1.1'],
      grease: false,
      cipher_suite_count: 9,
      curve_count: 4,
      ws_profile_name: 'Codex WS (rustls)',
      http2_enabled: true
    },
    identity: {
      user_agent: 'codex_cli_rs/0.118.0 (Mac OS 26.0.1; arm64) Apple_Terminal',
      originator: 'codex_cli_rs',
      version: '0.118.0',
      source: 'account_preset',
      force_codex_cli: false,
      synced_cli_version: '0.118.0',
      synced_desktop_version: '0.163.0',
      configured_profile: { client: 'cli', platform: 'macos', versionMode: 'latest' }
    },
    compression: {
      enabled: true,
      encoding: 'zstd',
      frame_header: '28 b5 2f fd 00 58'
    },
    geo: {
      mode: 'auto',
      manual_timezone: '',
      effective_timezone: 'America/Los_Angeles',
      resolved_timezone: 'America/Los_Angeles',
      resolved_ip: '203.0.113.10',
      resolved_at: '2026-12-11T08:00:00Z',
      location_city: 'Los Angeles',
      location_region: 'California',
      location_country: 'US',
      user_location_active: true,
      proxy_bound: true,
      proxy_scheme: 'socks5'
    },
    fingerprint_mode: 'session',
    chat_compat_identity_synthesis: true,
    ...overrides
  }
}

function makeAccount(overrides: Partial<Account> = {}): Account {
  return {
    id: 42,
    name: 'OpenAI Codex Primary',
    platform: 'openai',
    type: 'oauth',
    proxy_id: 3,
    concurrency: 3,
    priority: 50,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides
  }
}

function mountModal(account: Account | null = makeAccount()) {
  return mount(AccountCodexWirePreviewModal, {
    props: {
      show: false,
      account
    },
    global: {
      stubs: {
        BaseDialog: {
          props: ['show', 'title', 'zIndex'],
          emits: ['close'],
          template: '<div v-if="show" class="dialog-stub"><slot /><slot name="footer" /></div>'
        },
        Icon: true
      }
    }
  })
}

describe('AccountCodexWirePreviewModal', () => {
  beforeEach(() => {
    getCodexWirePreview.mockReset()
    refreshCodexWireGeo.mockReset()
    showSuccess.mockReset()
    showError.mockReset()
    showInfo.mockReset()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('fetches dry-run preview on open and renders TLS, identity, compression, geo, and protocol cards', async () => {
    getCodexWirePreview.mockResolvedValue(makePreview())
    const wrapper = mountModal()

    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(getCodexWirePreview).toHaveBeenCalledTimes(1)
    expect(getCodexWirePreview.mock.calls[0][0]).toBe(42)
    expect(getCodexWirePreview.mock.calls[0][1]).toBeInstanceOf(AbortSignal)

    expect(wrapper.get('[data-testid="codex-wire-preview-dryrun-badge"]').text()).toContain(
      'admin.accounts.codexWirePreview.dryRunBadge'
    )

    const tlsText = wrapper.get('[data-testid="codex-wire-preview-tls"]').text()
    expect(tlsText).toContain('Codex (rustls)')
    expect(tlsText).toContain('h2, http/1.1')
    expect(tlsText).toContain('9 / 4')
    expect(tlsText).toContain('Codex WS (rustls)')

    expect(wrapper.get('[data-testid="codex-wire-preview-ua"]').text()).toBe(
      'codex_cli_rs/0.118.0 (Mac OS 26.0.1; arm64) Apple_Terminal'
    )
    const idText = wrapper.get('[data-testid="codex-wire-preview-identity"]').text()
    expect(idText).toContain('codex_cli_rs')
    expect(idText).toContain('0.118.0')
    expect(idText).toContain('0.163.0')
    expect(idText).toContain('cli / macos / latest')

    const compText = wrapper.get('[data-testid="codex-wire-preview-compression"]').text()
    expect(compText).toContain('zstd')
    expect(compText).toContain('28 b5 2f fd 00 58')

    const geoText = wrapper.get('[data-testid="codex-wire-preview-geo"]').text()
    expect(geoText).toContain('socks5')
    expect(geoText).toContain('America/Los_Angeles')
    expect(geoText).toContain('203.0.113.10')
    expect(geoText).toContain('Los Angeles, California, US')
    expect(geoText).toContain('admin.accounts.codexWirePreview.geo.userLocationActive')

    const protoText = wrapper.get('[data-testid="codex-wire-preview-protocol"]').text()
    expect(protoText).toContain('session')
    expect(protoText).toContain('admin.accounts.codexWirePreview.active')

    wrapper.unmount()
  })

  it('refreshes exit geo inline with double-click guard, emits geo-refreshed, and reloads preview', async () => {
    const initial = makePreview()
    const updated = makePreview({
      geo: {
        mode: 'auto',
        manual_timezone: '',
        effective_timezone: 'Asia/Tokyo',
        resolved_timezone: 'Asia/Tokyo',
        resolved_ip: '198.51.100.7',
        resolved_at: '2026-12-11T09:00:00Z',
        location_city: 'Tokyo',
        location_region: 'Tokyo',
        location_country: 'JP',
        user_location_active: true,
        proxy_bound: true,
        proxy_scheme: 'http'
      }
    })
    const refreshResult: CodexWireGeoRefreshResult = {
      account_id: 42,
      refreshed: true,
      resolved_timezone: 'Asia/Tokyo',
      resolved_ip: '198.51.100.7',
      resolved_at: '2026-12-11T09:00:00Z',
      location_city: 'Tokyo',
      location_region: 'Tokyo',
      location_country: 'JP',
      effective_timezone: 'Asia/Tokyo',
      timezone_source: 'resolved'
    }

    getCodexWirePreview.mockResolvedValueOnce(initial).mockResolvedValueOnce(updated)

    let resolveRefresh!: (val: CodexWireGeoRefreshResult) => void
    refreshCodexWireGeo.mockImplementation(
      () =>
        new Promise<CodexWireGeoRefreshResult>((resolve) => {
          resolveRefresh = resolve
        })
    )

    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    const refreshBtn = wrapper.get('[data-testid="codex-wire-preview-refresh-geo-btn"]')
    await refreshBtn.trigger('click')
    // Second click while in-flight must be ignored (double-click guard)
    await refreshBtn.trigger('click')

    expect(refreshCodexWireGeo).toHaveBeenCalledTimes(1)
    expect(refreshBtn.attributes('disabled')).toBeDefined()

    resolveRefresh(refreshResult)
    await flushPromises()

    expect(showSuccess).toHaveBeenCalledTimes(1)
    expect(wrapper.emitted('geo-refreshed')).toEqual([[refreshResult]])
    expect(getCodexWirePreview).toHaveBeenCalledTimes(2)

    const geoText = wrapper.get('[data-testid="codex-wire-preview-geo"]').text()
    expect(geoText).toContain('Asia/Tokyo')
    expect(geoText).toContain('198.51.100.7')
    expect(geoText).toContain('Tokyo, Tokyo, JP')

    wrapper.unmount()
  })

  it('shows error state and retries preview fetch on retry click', async () => {
    getCodexWirePreview
      .mockRejectedValueOnce({ message: 'preview endpoint unavailable' })
      .mockResolvedValueOnce(makePreview())

    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.get('[data-testid="codex-wire-preview-error"]').text()).toContain(
      'preview endpoint unavailable'
    )

    await wrapper.get('[data-testid="codex-wire-preview-retry-btn"]').trigger('click')
    await flushPromises()

    expect(getCodexWirePreview).toHaveBeenCalledTimes(2)
    expect(wrapper.find('[data-testid="codex-wire-preview-content"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('aborts in-flight preview request when modal closes or account switches', async () => {
    const signals: AbortSignal[] = []
    getCodexWirePreview.mockImplementation((_id: number, signal?: AbortSignal) => {
      if (signal) signals.push(signal)
      return new Promise(() => {
        // stay pending until aborted
      })
    })

    const wrapper = mountModal(makeAccount({ id: 42 }))
    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(signals).toHaveLength(1)
    expect(signals[0].aborted).toBe(false)

    // Switch account while open -> previous request aborted, new request started
    await wrapper.setProps({ account: makeAccount({ id: 99, name: 'Second Account' }) })
    await flushPromises()

    expect(signals[0].aborted).toBe(true)
    expect(signals).toHaveLength(2)
    expect(signals[1].aborted).toBe(false)

    // Close modal -> second request aborted
    await wrapper.setProps({ show: false })
    await flushPromises()

    expect(signals[1].aborted).toBe(true)
    wrapper.unmount()
  })

  it('disables inline retry while geo refresh is in-flight and does not drop geo-refreshed or stick refreshingGeo', async () => {
    const initial = makePreview()
    const reloaded = makePreview({
      identity: {
        ...initial.identity,
        source: 'account_user_agent'
      },
      geo: {
        ...initial.geo,
        effective_timezone: 'Europe/London',
        resolved_timezone: 'Europe/London',
        resolved_ip: '198.51.100.20',
        location_city: 'London',
        location_region: 'England',
        location_country: 'GB'
      }
    })
    const refreshResult: CodexWireGeoRefreshResult = {
      account_id: 42,
      refreshed: true,
      resolved_timezone: 'Europe/London',
      resolved_ip: '198.51.100.20',
      resolved_at: '2026-12-11T10:00:00Z',
      location_city: 'London',
      location_region: 'England',
      location_country: 'GB',
      effective_timezone: 'Europe/London',
      timezone_source: 'auto_resolved'
    }

    // 1) Initial load succeeds; 2) Reload fails -> shows inline error banner; 3) Reload after geo refresh succeeds
    getCodexWirePreview
      .mockResolvedValueOnce(initial)
      .mockRejectedValueOnce({ message: 'transient reload error' })
      .mockResolvedValueOnce(reloaded)

    let resolveRefresh!: (val: CodexWireGeoRefreshResult) => void
    refreshCodexWireGeo.mockImplementation(
      () =>
        new Promise<CodexWireGeoRefreshResult>((resolve) => {
          resolveRefresh = resolve
        })
    )

    const wrapper = mountModal()
    await wrapper.setProps({ show: true })
    await flushPromises()

    // Trigger reload failure so inline error banner + inline retry button appear while preview stays visible
    await wrapper.get('[data-testid="codex-wire-preview-reload-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="codex-wire-preview-inline-error"]').exists()).toBe(true)

    const inlineRetryBtn = wrapper.get('[data-testid="codex-wire-preview-inline-retry-btn"]')
    const refreshBtn = wrapper.get('[data-testid="codex-wire-preview-refresh-geo-btn"]')
    expect(inlineRetryBtn.attributes('disabled')).toBeUndefined()

    // Start geo refresh -> inline retry button must be disabled while refreshingGeo=true
    await refreshBtn.trigger('click')
    expect(inlineRetryBtn.attributes('disabled')).toBeDefined()
    expect(refreshBtn.attributes('disabled')).toBeDefined()
    expect(getCodexWirePreview).toHaveBeenCalledTimes(2)

    // Resolve geo refresh -> emits geo-refreshed, resets refreshingGeo, reloads preview cleanly
    resolveRefresh(refreshResult)
    await flushPromises()

    expect(wrapper.emitted('geo-refreshed')).toEqual([[refreshResult]])
    expect(getCodexWirePreview).toHaveBeenCalledTimes(3)
    expect(wrapper.get('[data-testid="codex-wire-preview-refresh-geo-btn"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.get('[data-testid="codex-wire-preview-reload-btn"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.get('[data-testid="codex-wire-preview-geo"]').text()).toContain('Europe/London')
    expect(wrapper.get('[data-testid="codex-wire-preview-identity"]').text()).toContain(
      'admin.accounts.codexWirePreview.identity.sourceAccountUserAgent'
    )

    wrapper.unmount()
  })
})

describe('AccountActionMenu — Codex Wire Preview entry visibility', () => {
  const anchorRect = new DOMRect(100, 100, 24, 24)
  const getBodyText = () => document.body.textContent ?? ''
  const getBodyButtons = () => Array.from(document.body.querySelectorAll('button'))

  it.each(['oauth', 'setup-token'] as const)(
    'shows codex-wire-preview action for openai/%s and emits event on click',
    async (type) => {
      const account = makeAccount({ platform: 'openai', type })
      const wrapper = mount(AccountActionMenu, {
        props: { show: true, account, anchorRect },
        attachTo: document.body
      })

      expect(getBodyText()).toContain('admin.accounts.codexWirePreview.action')
      const btn = getBodyButtons().find((b) =>
        b.textContent?.includes('admin.accounts.codexWirePreview.action')
      )
      expect(btn).toBeDefined()
      btn!.click()
      await wrapper.vm.$nextTick()

      expect(wrapper.emitted('codex-wire-preview')?.[0]?.[0]).toMatchObject({ id: account.id })
      wrapper.unmount()
    }
  )

  it.each([
    { platform: 'openai', type: 'apikey' },
    { platform: 'anthropic', type: 'oauth' },
    { platform: 'gemini', type: 'oauth' }
  ] as const)('hides codex-wire-preview action for $platform/$type', ({ platform, type }) => {
    const account = makeAccount({ platform, type })
    const wrapper = mount(AccountActionMenu, {
      props: { show: true, account, anchorRect },
      attachTo: document.body
    })

    expect(getBodyText()).not.toContain('admin.accounts.codexWirePreview.action')
    wrapper.unmount()
  })
})
