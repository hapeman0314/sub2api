import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import type { Proxy } from '@/types'
import ProxyFailoverChainSelector from '../ProxyFailoverChainSelector.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) =>
        params?.max !== undefined ? `${key}:${String(params.max)}` : key
    })
  }
})

function makeProxy(overrides: Partial<Proxy> & { id: number; name: string }): Proxy {
  return {
    protocol: 'socks5',
    host: `proxy-${overrides.id}.example.com`,
    port: 1080,
    username: null,
    status: 'active',
    expires_at: null,
    fallback_mode: 'none',
    expiry_warn_days: 7,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides
  }
}

const sampleProxies: Proxy[] = [
  makeProxy({ id: 1, name: 'Primary Tokyo', host: 'tokyo.example.com' }),
  makeProxy({ id: 2, name: 'Backup Osaka', host: 'osaka.example.com' }),
  makeProxy({ id: 3, name: 'Backup Seoul', host: 'seoul.example.com' }),
  makeProxy({ id: 4, name: 'Backup Singapore', host: 'sg.example.com' }),
  makeProxy({ id: 5, name: 'Backup Frankfurt', host: 'fra.example.com' }),
  makeProxy({ id: 6, name: 'Backup Inactive', host: 'inactive.example.com', status: 'inactive' }),
  makeProxy({ id: 7, name: 'Backup Expired', host: 'expired.example.com', status: 'expired' })
]

function mountSelector(props: {
  modelValue: number[]
  proxies?: Proxy[]
  primaryProxyId?: number | null
  disabled?: boolean
  maxHops?: number
}) {
  return mount(ProxyFailoverChainSelector, {
    props: {
      proxies: sampleProxies,
      primaryProxyId: 1,
      ...props
    },
    global: {
      stubs: {
        Icon: true
      }
    }
  })
}

describe('ProxyFailoverChainSelector', () => {
  it('excludes primary and already-selected proxies from the searchable add dropdown and adds a hop', async () => {
    const wrapper = mountSelector({ modelValue: [2], primaryProxyId: 1 })

    await wrapper.get('[data-testid="proxy-failover-add-trigger"]').trigger('click')
    const optionTexts = wrapper.findAll('[data-testid="proxy-failover-option"]').map((el) => el.text())
    expect(optionTexts.some((text) => text.includes('Primary Tokyo'))).toBe(false)
    expect(optionTexts.some((text) => text.includes('Backup Osaka'))).toBe(false)
    expect(optionTexts.some((text) => text.includes('Backup Seoul'))).toBe(true)

    await wrapper.get('[data-testid="proxy-failover-search"]').setValue('seoul')
    const filteredOptions = wrapper.findAll('[data-testid="proxy-failover-option"]')
    expect(filteredOptions).toHaveLength(1)
    expect(filteredOptions[0].text()).toContain('Backup Seoul')

    await filteredOptions[0].trigger('click')
    expect(wrapper.emitted('update:modelValue')?.at(-1)).toEqual([[2, 3]])
    wrapper.unmount()
  })

  it('enforces the max 4 hops cap and hides the add dropdown when full', () => {
    const wrapper = mountSelector({ modelValue: [2, 3, 4, 5], primaryProxyId: 1 })

    expect(wrapper.find('[data-testid="proxy-failover-add-trigger"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="proxy-failover-max-reached"]').text()).toContain(
      'admin.accounts.proxyFailoverChain.maxReached:4'
    )
    expect(wrapper.findAll('[data-testid="proxy-failover-chain-item"]')).toHaveLength(4)
    wrapper.unmount()
  })

  it('reorders hops up and down and removes a hop', async () => {
    const wrapper = mountSelector({ modelValue: [2, 3, 4], primaryProxyId: 1 })
    const moveUpButtons = wrapper.findAll('[data-testid="proxy-failover-move-up"]')
    const moveDownButtons = wrapper.findAll('[data-testid="proxy-failover-move-down"]')
    const removeButtons = wrapper.findAll('[data-testid="proxy-failover-remove"]')

    expect((moveUpButtons[0].element as HTMLButtonElement).disabled).toBe(true)
    expect((moveDownButtons[2].element as HTMLButtonElement).disabled).toBe(true)

    await moveUpButtons[1].trigger('click')
    expect(wrapper.emitted('update:modelValue')?.at(-1)).toEqual([[3, 2, 4]])

    await moveDownButtons[1].trigger('click')
    expect(wrapper.emitted('update:modelValue')?.at(-1)).toEqual([[2, 4, 3]])

    await removeButtons[1].trigger('click')
    expect(wrapper.emitted('update:modelValue')?.at(-1)).toEqual([[2, 4]])
    wrapper.unmount()
  })

  it('shows unavailable, inactive, and expired warning badges for saved backup IDs', () => {
    const wrapper = mountSelector({ modelValue: [999, 6, 7], primaryProxyId: 1 })
    const items = wrapper.findAll('[data-testid="proxy-failover-chain-item"]')
    expect(items).toHaveLength(3)

    expect(items[0].text()).toContain('#999')
    expect(items[0].get('[data-testid="proxy-failover-chain-badge"]').text()).toBe(
      'admin.accounts.proxyFailoverChain.unavailable'
    )
    expect(items[1].get('[data-testid="proxy-failover-chain-badge"]').text()).toBe(
      'admin.accounts.proxyFailoverChain.inactive'
    )
    expect(items[2].get('[data-testid="proxy-failover-chain-badge"]').text()).toBe(
      'admin.accounts.proxyFailoverChain.expired'
    )
    wrapper.unmount()
  })
})
