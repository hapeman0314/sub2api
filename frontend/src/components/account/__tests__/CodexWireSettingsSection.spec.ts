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
})
