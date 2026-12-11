import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import CodexWireSettingsSection from '../CodexWireSettingsSection.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({
    t: (key: string, params?: Record<string, string | number>) =>
      params ? `${key}:${JSON.stringify(params)}` : key
  })
}))

function mountSection(propsOverrides: Record<string, unknown> = {}) {
  return mount(CodexWireSettingsSection, {
    props: {
      clientProfile: 'default',
      wireTimezoneMode: 'auto',
      wireTimezoneManual: '',
      tlsFingerprintEnabled: true,
      tlsFingerprintProfileId: null,
      tlsFingerprintProfiles: [
        { id: 10, name: 'Custom Chrome' },
        { id: 20, name: 'Custom Rustls' }
      ],
      testIdPrefix: 'edit',
      ...propsOverrides
    } as any,
    global: {
      stubs: {
        Select: {
          props: ['modelValue', 'options'],
          emits: ['update:modelValue'],
          template: '<select class="select-stub" :value="modelValue" @change="$emit(\'update:modelValue\', $event.target.value)"><option v-for="o in options" :key="o.value" :value="o.value">{{ o.label }}</option></select>'
        },
        Icon: true
      }
    }
  })
}

describe('CodexWireSettingsSection', () => {
  it('starts collapsed and expands to show client profile, timezone, and TLS controls', async () => {
    const wrapper = mountSection({
      wireResolvedInfo: {
        timezone: 'America/Los_Angeles',
        city: 'Los Angeles',
        region: 'California',
        country: 'US',
        ip: '203.0.113.5',
        resolvedAt: '2026-12-11T00:00:00Z',
        locationSummary: 'Los Angeles, California, US',
        hasAny: true
      }
    })

    expect(wrapper.find('[data-testid="edit-codex-tls-fingerprint-toggle"]').exists()).toBe(false)
    await wrapper.get('[data-testid="edit-codex-wire-settings-toggle"]').trigger('click')

    expect(wrapper.get('[data-testid="edit-codex-wire-resolved-info"]').text()).toContain('America/Los_Angeles')
    expect(wrapper.get('[data-testid="edit-codex-wire-resolved-info"]').text()).toContain('Los Angeles, California, US')

    const toggle = wrapper.get('[data-testid="edit-codex-tls-fingerprint-toggle"]')
    expect(toggle.attributes('aria-checked')).toBe('true')
    await toggle.trigger('click')
    expect(wrapper.emitted('update:tlsFingerprintEnabled')).toEqual([[false]])

    const tlsSelect = wrapper.get('[data-testid="edit-codex-tls-profile-select"]')
    await tlsSelect.setValue('10')
    expect(wrapper.emitted('update:tlsFingerprintProfileId')).toEqual([[10]])
    await tlsSelect.setValue('')
    expect(wrapper.emitted('update:tlsFingerprintProfileId')?.[1]).toEqual([null])

    wrapper.unmount()
  })

  it('hides client profile selector on spark shadow accounts and shows preserved custom summary on parent', async () => {
    const shadow = mountSection({ hideClientProfile: true })
    await shadow.get('[data-testid="edit-codex-wire-settings-toggle"]').trigger('click')
    expect(shadow.find('[data-testid="edit-codex-client-profile-select"]').exists()).toBe(false)
    expect(shadow.text()).toContain('admin.accounts.openai.codexClientProfileShadowHint')
    shadow.unmount()

    const customParent = mountSection({
      clientProfile: 'custom',
      customClientProfileSummary: 'desktop / macos / v0.163.0'
    })
    await customParent.get('[data-testid="edit-codex-wire-settings-toggle"]').trigger('click')
    expect(customParent.text()).toContain('desktop / macos / v0.163.0')
    customParent.unmount()
  })

  it('shows manual timezone input and inline validation when manual mode is selected', async () => {
    const wrapper = mountSection({
      wireTimezoneMode: 'manual',
      wireTimezoneManual: 'invalid tz!'
    })
    await wrapper.get('[data-testid="edit-codex-wire-settings-toggle"]').trigger('click')

    expect(wrapper.find('[data-testid="edit-codex-wire-timezone-manual-input"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('admin.accounts.openai.codexWireTimezoneInvalid')
    wrapper.unmount()
  })

  it('hides refresh-geo and preview buttons in create mode (no accountId)', async () => {
    const wrapper = mountSection({ testIdPrefix: 'create' })
    await wrapper.get('[data-testid="create-codex-wire-settings-toggle"]').trigger('click')

    expect(wrapper.find('[data-testid="create-codex-wire-refresh-geo-btn"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="create-codex-wire-preview-btn"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows refresh-geo and preview buttons in edit mode, handles loading state, emits events, and live-updates resolved info', async () => {
    const wrapper = mountSection({
      accountId: 42,
      refreshingGeo: false,
      wireResolvedInfo: null
    })
    await wrapper.get('[data-testid="edit-codex-wire-settings-toggle"]').trigger('click')

    expect(wrapper.get('[data-testid="edit-codex-wire-resolved-info"]').text()).toContain(
      'admin.accounts.openai.codexWireResolvedEmpty'
    )

    const refreshBtn = wrapper.get('[data-testid="edit-codex-wire-refresh-geo-btn"]')
    await refreshBtn.trigger('click')
    expect(wrapper.emitted('refresh-geo')).toHaveLength(1)

    await wrapper.setProps({ refreshingGeo: true })
    expect(refreshBtn.attributes('disabled')).toBeDefined()
    expect(refreshBtn.text()).toContain('admin.accounts.openai.codexWireRefreshingGeo')

    await wrapper.setProps({
      refreshingGeo: false,
      wireResolvedInfo: {
        timezone: 'Asia/Tokyo',
        city: 'Tokyo',
        region: 'Tokyo',
        country: 'JP',
        ip: '198.51.100.42',
        resolvedAt: '2026-12-11T08:30:00Z',
        locationSummary: 'Tokyo, Tokyo, JP',
        hasAny: true
      }
    })
    const resolvedText = wrapper.get('[data-testid="edit-codex-wire-resolved-info"]').text()
    expect(resolvedText).toContain('Asia/Tokyo')
    expect(resolvedText).toContain('Tokyo, Tokyo, JP')
    expect(resolvedText).toContain('198.51.100.42')

    const previewBtn = wrapper.get('[data-testid="edit-codex-wire-preview-btn"]')
    await previewBtn.trigger('click')
    expect(wrapper.emitted('open-preview')).toHaveLength(1)

    wrapper.unmount()
  })
})
