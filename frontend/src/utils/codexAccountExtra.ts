export type CodexClientProfilePresetKey =
  | 'default'
  | 'desktop_macos'
  | 'desktop_windows'
  | 'desktop_linux'
  | 'cli_macos'
  | 'cli_windows'
  | 'cli_linux'
  | 'custom'

export interface CodexClientProfileObject {
  client: 'desktop' | 'cli'
  platform: 'macos' | 'windows' | 'linux'
  cliEntry?: string
  versionMode: 'latest' | 'fixed'
  versionLag?: number
  osType?: string
  osVersion?: string
  arch?: string
  terminal?: string
  codexVersion?: string
  desktopVersion?: string
}

export const CODEX_CLIENT_PROFILE_PRESETS: Record<
  Exclude<CodexClientProfilePresetKey, 'default' | 'custom'>,
  CodexClientProfileObject
> = {
  desktop_macos: { client: 'desktop', platform: 'macos', versionMode: 'latest' },
  desktop_windows: { client: 'desktop', platform: 'windows', versionMode: 'latest' },
  desktop_linux: { client: 'desktop', platform: 'linux', versionMode: 'latest' },
  cli_macos: { client: 'cli', platform: 'macos', versionMode: 'latest' },
  cli_windows: { client: 'cli', platform: 'windows', versionMode: 'latest' },
  cli_linux: { client: 'cli', platform: 'linux', versionMode: 'latest' }
}

export type CodexWireTimezoneMode = 'auto' | 'off' | 'manual'

export interface CodexClientProfileHydrated {
  selection: CodexClientProfilePresetKey
  customRaw: unknown | null
  customSummary: string
}

export interface CodexWireTimezoneHydrated {
  mode: CodexWireTimezoneMode
  manualTimezone: string
}

export interface CodexWireResolvedInfo {
  timezone: string
  city: string
  region: string
  country: string
  ip: string
  resolvedAt: string
  locationSummary: string
  hasAny: boolean
}

export interface CodexTLSFingerprintHydrated {
  enabled: boolean
  profileId: number | null
}

/**
 * Matches backend `codexWireTimezoneNamePattern` in
 * `backend/internal/service/openai_codex_wire_timezone.go`.
 */
export const CODEX_WIRE_TIMEZONE_NAME_PATTERN = /^[A-Za-z][A-Za-z0-9_+/-]{0,63}$/

const PRESET_STANDARD_KEYS = new Set(['client', 'platform', 'versionMode'])

function cloneValue<T>(value: T): T {
  if (value === null || typeof value !== 'object') {
    return value
  }
  try {
    return JSON.parse(JSON.stringify(value)) as T
  } catch {
    return value
  }
}

export function formatCodexClientProfileSummary(raw: unknown): string {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return typeof raw === 'string' ? raw.trim() : ''
  }
  const obj = raw as Record<string, unknown>
  const parts: string[] = []
  if (typeof obj.client === 'string' && obj.client) parts.push(obj.client)
  if (typeof obj.platform === 'string' && obj.platform) parts.push(obj.platform)
  if (typeof obj.cliEntry === 'string' && obj.cliEntry) parts.push(obj.cliEntry)
  if (obj.versionMode === 'fixed' && typeof obj.codexVersion === 'string' && obj.codexVersion) {
    parts.push(`v${obj.codexVersion}`)
  } else if (typeof obj.versionLag === 'number' && obj.versionLag > 0) {
    parts.push(`lag-${obj.versionLag}`)
  } else if (typeof obj.versionMode === 'string' && obj.versionMode) {
    parts.push(obj.versionMode)
  }
  return parts.join(' / ')
}

function summarizeCustomCodexClientProfile(raw: unknown): string {
  return formatCodexClientProfileSummary(raw)
}

function tryMatchStandardPreset(
  obj: Record<string, unknown>
): Exclude<CodexClientProfilePresetKey, 'default' | 'custom'> | null {
  const client = obj.client
  const platform = obj.platform
  const versionMode = obj.versionMode
  if (
    (client !== 'desktop' && client !== 'cli') ||
    (platform !== 'macos' && platform !== 'windows' && platform !== 'linux') ||
    versionMode !== 'latest'
  ) {
    return null
  }
  for (const [k, v] of Object.entries(obj)) {
    if (PRESET_STANDARD_KEYS.has(k)) continue
    if (v !== undefined && v !== null && v !== '' && v !== 0) {
      return null
    }
  }
  const key = `${client}_${platform}` as Exclude<CodexClientProfilePresetKey, 'default' | 'custom'>
  return key in CODEX_CLIENT_PROFILE_PRESETS ? key : null
}

export function hydrateCodexClientProfile(
  extra: Record<string, unknown> | null | undefined
): CodexClientProfileHydrated {
  const raw = extra?.codex_client_profile
  if (raw === undefined || raw === null) {
    return { selection: 'default', customRaw: null, customSummary: '' }
  }

  let parsedObj: Record<string, unknown> | null = null
  if (typeof raw === 'string') {
    const trimmed = raw.trim()
    if (!trimmed) {
      return { selection: 'default', customRaw: null, customSummary: '' }
    }
    try {
      const parsed = JSON.parse(trimmed)
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        parsedObj = parsed as Record<string, unknown>
      }
    } catch {
      return { selection: 'custom', customRaw: raw, customSummary: trimmed }
    }
  } else if (typeof raw === 'object' && !Array.isArray(raw)) {
    parsedObj = raw as Record<string, unknown>
  }

  if (parsedObj) {
    const matched = tryMatchStandardPreset(parsedObj)
    if (matched) {
      return { selection: matched, customRaw: null, customSummary: '' }
    }
    return {
      selection: 'custom',
      customRaw: cloneValue(parsedObj),
      customSummary: summarizeCustomCodexClientProfile(parsedObj)
    }
  }

  return {
    selection: 'custom',
    customRaw: cloneValue(raw),
    customSummary: summarizeCustomCodexClientProfile(raw)
  }
}

export function applyCodexClientProfileToExtra(
  extra: Record<string, unknown>,
  selection: CodexClientProfilePresetKey,
  customRaw: unknown | null,
  options?: { isShadow?: boolean }
): void {
  if (options?.isShadow) {
    delete extra.codex_client_profile
    return
  }
  if (selection === 'default') {
    delete extra.codex_client_profile
    return
  }
  if (selection === 'custom') {
    if (customRaw !== null && customRaw !== undefined) {
      extra.codex_client_profile = cloneValue(customRaw)
    } else {
      delete extra.codex_client_profile
    }
    return
  }
  const preset = CODEX_CLIENT_PROFILE_PRESETS[selection]
  if (preset) {
    extra.codex_client_profile = { ...preset }
  } else {
    delete extra.codex_client_profile
  }
}

export function isValidCodexWireTimezoneName(value: string): boolean {
  const trimmed = value.trim()
  if (!trimmed) return false
  const lower = trimmed.toLowerCase()
  if (lower === 'off' || lower === 'disabled') return false
  return CODEX_WIRE_TIMEZONE_NAME_PATTERN.test(trimmed)
}

export function hydrateCodexWireTimezone(
  extra: Record<string, unknown> | null | undefined
): CodexWireTimezoneHydrated {
  const raw = typeof extra?.codex_wire_timezone === 'string' ? extra.codex_wire_timezone.trim() : ''
  if (!raw) {
    return { mode: 'auto', manualTimezone: '' }
  }
  const lower = raw.toLowerCase()
  if (lower === 'off' || lower === 'disabled') {
    return { mode: 'off', manualTimezone: '' }
  }
  return { mode: 'manual', manualTimezone: raw }
}

export function applyCodexWireTimezoneToExtra(
  extra: Record<string, unknown>,
  mode: CodexWireTimezoneMode,
  manualTimezone: string
): void {
  if (mode === 'auto') {
    delete extra.codex_wire_timezone
    return
  }
  if (mode === 'off') {
    extra.codex_wire_timezone = 'off'
    return
  }
  const trimmed = manualTimezone.trim()
  if (trimmed) {
    extra.codex_wire_timezone = trimmed
  } else {
    delete extra.codex_wire_timezone
  }
}

export function buildCodexWireResolvedInfo(fields: {
  timezone?: string | null
  city?: string | null
  region?: string | null
  country?: string | null
  ip?: string | null
  resolvedAt?: string | null
}): CodexWireResolvedInfo {
  const clean = (value: string | null | undefined): string =>
    typeof value === 'string' ? value.trim() : ''

  const timezone = clean(fields.timezone)
  const city = clean(fields.city)
  const region = clean(fields.region)
  const country = clean(fields.country)
  const ip = clean(fields.ip)
  const resolvedAt = clean(fields.resolvedAt)
  const locationSummary = [city, region, country].filter(Boolean).join(', ')
  const hasAny = Boolean(timezone || locationSummary || ip)

  return {
    timezone,
    city,
    region,
    country,
    ip,
    resolvedAt,
    locationSummary,
    hasAny
  }
}

export function extractCodexWireResolvedInfo(
  extra: Record<string, unknown> | null | undefined
): CodexWireResolvedInfo {
  const getStr = (key: string): string =>
    typeof extra?.[key] === 'string' ? (extra[key] as string).trim() : ''

  return buildCodexWireResolvedInfo({
    timezone: getStr('codex_wire_timezone_resolved'),
    city: getStr('codex_wire_location_city'),
    region: getStr('codex_wire_location_region'),
    country: getStr('codex_wire_location_country'),
    ip: getStr('codex_wire_timezone_resolved_ip'),
    resolvedAt: getStr('codex_wire_timezone_resolved_at')
  })
}

export const CODEX_WIRE_RESOLVED_GEO_EXTRA_KEYS = [
  'codex_wire_timezone_resolved',
  'codex_wire_timezone_resolved_at',
  'codex_wire_timezone_resolved_ip',
  'codex_wire_timezone_resolved_proxy',
  'codex_wire_location_city',
  'codex_wire_location_region',
  'codex_wire_location_country'
] as const

/**
 * Strips all 7 backend-managed exit-geo keys from an outgoing account `extra` payload
 * so EditAccountModal saves never overwrite fresher server-resolved geo or proxy-tag state.
 */
export function stripCodexWireResolvedInfoFromExtra(extra: Record<string, unknown>): void {
  for (const key of CODEX_WIRE_RESOLVED_GEO_EXTRA_KEYS) {
    delete extra[key]
  }
}

/**
 * Hydrates OpenAI Codex TLS fingerprint state from `extra`.
 * Unlike Anthropic (default false), backend `ResolveOpenAITLSProfile` enables the built-in
 * `CodexRustlsProfile` by default whenever `enable_tls_fingerprint` is unset, and disables
 * TLS fingerprinting ONLY when `extra.enable_tls_fingerprint === false`.
 */
export function hydrateCodexTLSFingerprint(
  extra: Record<string, unknown> | null | undefined
): CodexTLSFingerprintHydrated {
  const enabled = extra?.enable_tls_fingerprint !== false
  const rawProfileId = extra?.tls_fingerprint_profile_id
  let profileId: number | null = null
  if (typeof rawProfileId === 'number' && Number.isInteger(rawProfileId)) {
    if (rawProfileId > 0 || rawProfileId === -1) {
      profileId = rawProfileId
    }
  }
  return { enabled, profileId }
}

/**
 * Serializes OpenAI Codex TLS fingerprint settings into `extra`.
 * - Disabled: explicitly writes `enable_tls_fingerprint: false` and deletes `tls_fingerprint_profile_id`.
 * - Enabled + custom/random profile (-1 or > 0): writes `enable_tls_fingerprint: true` and `tls_fingerprint_profile_id`.
 * - Enabled + built-in Codex (rustls) default (null): deletes `enable_tls_fingerprint` and `tls_fingerprint_profile_id`
 *   so backend uses its built-in default without cluttering `extra`.
 */
export function applyCodexTLSFingerprintToExtra(
  extra: Record<string, unknown>,
  enabled: boolean,
  profileId: number | null
): void {
  if (!enabled) {
    extra.enable_tls_fingerprint = false
    delete extra.tls_fingerprint_profile_id
    return
  }

  if (profileId !== null && Number.isInteger(profileId) && (profileId > 0 || profileId === -1)) {
    extra.enable_tls_fingerprint = true
    extra.tls_fingerprint_profile_id = profileId
  } else {
    delete extra.enable_tls_fingerprint
    delete extra.tls_fingerprint_profile_id
  }
}
