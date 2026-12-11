import { describe, expect, it } from 'vitest'
import {
  applyCodexClientProfileToExtra,
  applyCodexTLSFingerprintToExtra,
  applyCodexWireTimezoneToExtra,
  CODEX_CLIENT_PROFILE_PRESETS,
  extractCodexWireResolvedInfo,
  hydrateCodexClientProfile,
  hydrateCodexTLSFingerprint,
  hydrateCodexWireTimezone,
  isValidCodexWireTimezoneName
} from '../codexAccountExtra'

describe('codexAccountExtra — codex_client_profile', () => {
  it('hydrates unset/null as default', () => {
    expect(hydrateCodexClientProfile(undefined)).toEqual({
      selection: 'default',
      customRaw: null,
      customSummary: ''
    })
    expect(hydrateCodexClientProfile({ codex_client_profile: null })).toEqual({
      selection: 'default',
      customRaw: null,
      customSummary: ''
    })
  })

  it.each(Object.entries(CODEX_CLIENT_PROFILE_PRESETS))(
    'hydrates standard preset %s and round-trips cleanly',
    (presetKey, presetObj) => {
      const hydrated = hydrateCodexClientProfile({ codex_client_profile: presetObj })
      expect(hydrated.selection).toBe(presetKey)
      expect(hydrated.customRaw).toBeNull()

      const extra: Record<string, unknown> = {}
      applyCodexClientProfileToExtra(extra, hydrated.selection, hydrated.customRaw)
      expect(extra.codex_client_profile).toEqual(presetObj)
    }
  )

  it('preserves custom codex_client_profile (e.g. fixed version or exec entry) verbatim without overwriting', () => {
    const customObj = {
      client: 'desktop',
      platform: 'macos',
      versionMode: 'fixed',
      codexVersion: '0.163.0',
      desktopVersion: '26.1016.62342'
    }
    const hydrated = hydrateCodexClientProfile({ codex_client_profile: customObj })
    expect(hydrated.selection).toBe('custom')
    expect(hydrated.customRaw).toEqual(customObj)
    expect(hydrated.customSummary).toContain('0.163.0')

    const extra: Record<string, unknown> = { other: 1 }
    applyCodexClientProfileToExtra(extra, hydrated.selection, hydrated.customRaw)
    expect(extra.codex_client_profile).toEqual(customObj)
    expect(extra.codex_client_profile).not.toBe(customObj)
  })

  it('deletes codex_client_profile when switching back to default or on spark shadow', () => {
    const extra: Record<string, unknown> = {
      codex_client_profile: { client: 'cli', platform: 'linux', versionMode: 'latest' }
    }
    applyCodexClientProfileToExtra(extra, 'default', null)
    expect('codex_client_profile' in extra).toBe(false)

    const shadowExtra: Record<string, unknown> = {
      codex_client_profile: { client: 'cli', platform: 'linux', versionMode: 'latest' }
    }
    applyCodexClientProfileToExtra(shadowExtra, 'desktop_macos', null, { isShadow: true })
    expect('codex_client_profile' in shadowExtra).toBe(false)
  })
})

describe('codexAccountExtra — codex_wire_timezone', () => {
  it('hydrates unset/empty as auto, off/disabled as off, and IANA strings as manual', () => {
    expect(hydrateCodexWireTimezone(undefined)).toEqual({ mode: 'auto', manualTimezone: '' })
    expect(hydrateCodexWireTimezone({ codex_wire_timezone: '' })).toEqual({ mode: 'auto', manualTimezone: '' })
    expect(hydrateCodexWireTimezone({ codex_wire_timezone: 'off' })).toEqual({ mode: 'off', manualTimezone: '' })
    expect(hydrateCodexWireTimezone({ codex_wire_timezone: 'DISABLED' })).toEqual({ mode: 'off', manualTimezone: '' })
    expect(hydrateCodexWireTimezone({ codex_wire_timezone: 'America/Los_Angeles' })).toEqual({
      mode: 'manual',
      manualTimezone: 'America/Los_Angeles'
    })
  })

  it('clears codex_wire_timezone when switching back to auto and writes off or manual value', () => {
    const extra: Record<string, unknown> = { codex_wire_timezone: 'America/New_York' }
    applyCodexWireTimezoneToExtra(extra, 'auto', '')
    expect('codex_wire_timezone' in extra).toBe(false)

    applyCodexWireTimezoneToExtra(extra, 'off', '')
    expect(extra.codex_wire_timezone).toBe('off')

    applyCodexWireTimezoneToExtra(extra, 'manual', '  Europe/London  ')
    expect(extra.codex_wire_timezone).toBe('Europe/London')
  })

  it('validates IANA timezone syntax matching backend regex', () => {
    expect(isValidCodexWireTimezoneName('America/Los_Angeles')).toBe(true)
    expect(isValidCodexWireTimezoneName('Etc/GMT+8')).toBe(true)
    expect(isValidCodexWireTimezoneName('UTC')).toBe(true)
    expect(isValidCodexWireTimezoneName('')).toBe(false)
    expect(isValidCodexWireTimezoneName('off')).toBe(false)
    expect(isValidCodexWireTimezoneName('disabled')).toBe(false)
    expect(isValidCodexWireTimezoneName('America/Los Angeles')).toBe(false)
    expect(isValidCodexWireTimezoneName('123/Invalid')).toBe(false)
  })

  it('extracts read-only resolved exit timezone and geo fields', () => {
    const info = extractCodexWireResolvedInfo({
      codex_wire_timezone_resolved: 'America/Los_Angeles',
      codex_wire_location_city: 'Los Angeles',
      codex_wire_location_region: 'California',
      codex_wire_location_country: 'US',
      codex_wire_timezone_resolved_ip: '203.0.113.10',
      codex_wire_timezone_resolved_at: '2026-12-11T00:00:00Z'
    })
    expect(info.hasAny).toBe(true)
    expect(info.timezone).toBe('America/Los_Angeles')
    expect(info.locationSummary).toBe('Los Angeles, California, US')
    expect(info.ip).toBe('203.0.113.10')

    expect(extractCodexWireResolvedInfo(undefined).hasAny).toBe(false)
  })
})

describe('codexAccountExtra — OpenAI TLS fingerprint', () => {
  it('hydrates unset or true as enabled (default true for OpenAI Codex) and explicit false as disabled', () => {
    expect(hydrateCodexTLSFingerprint(undefined)).toEqual({ enabled: true, profileId: null })
    expect(hydrateCodexTLSFingerprint({})).toEqual({ enabled: true, profileId: null })
    expect(hydrateCodexTLSFingerprint({ enable_tls_fingerprint: true, tls_fingerprint_profile_id: 12 })).toEqual({
      enabled: true,
      profileId: 12
    })
    expect(hydrateCodexTLSFingerprint({ tls_fingerprint_profile_id: -1 })).toEqual({
      enabled: true,
      profileId: -1
    })
    expect(hydrateCodexTLSFingerprint({ enable_tls_fingerprint: false })).toEqual({
      enabled: false,
      profileId: null
    })
  })

  it('explicitly writes enable_tls_fingerprint=false when disabled and clears profile_id on built-in default', () => {
    const extra: Record<string, unknown> = {
      enable_tls_fingerprint: true,
      tls_fingerprint_profile_id: 9
    }

    // Turn off -> must write explicit false and clear profile_id
    applyCodexTLSFingerprintToExtra(extra, false, 9)
    expect(extra.enable_tls_fingerprint).toBe(false)
    expect('tls_fingerprint_profile_id' in extra).toBe(false)

    // Turn back on with built-in Codex rustls default -> clears both keys (unset = enabled built-in)
    applyCodexTLSFingerprintToExtra(extra, true, null)
    expect('enable_tls_fingerprint' in extra).toBe(false)
    expect('tls_fingerprint_profile_id' in extra).toBe(false)

    // Turn on with custom profile -> sets true + profile_id
    applyCodexTLSFingerprintToExtra(extra, true, 5)
    expect(extra.enable_tls_fingerprint).toBe(true)
    expect(extra.tls_fingerprint_profile_id).toBe(5)

    // Turn on with random profile (-1) -> sets true + -1
    applyCodexTLSFingerprintToExtra(extra, true, -1)
    expect(extra.enable_tls_fingerprint).toBe(true)
    expect(extra.tls_fingerprint_profile_id).toBe(-1)
  })
})
