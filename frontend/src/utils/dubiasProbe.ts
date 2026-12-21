import type { Account, AccountListItem, ClaudeModel } from '@/types'
import type { DubiasProbeProtocol } from '@/api/admin/accounts'

type AccountCapabilityTarget =
  | (Pick<Account | AccountListItem, 'platform' | 'type'> & {
      credentials?: Record<string, unknown>
    })
  | null
  | undefined

function isOpenAIAgentIdentity(account: AccountCapabilityTarget): boolean {
  if (!account || account.platform !== 'openai' || account.type !== 'oauth') {
    return false
  }
  const authMode = account.credentials?.auth_mode
  return typeof authMode === 'string' && authMode.trim().toLowerCase() === 'agent_identity'
}

/**
 * Exact `(platform, type)` -> allowed `protocol` list (excluding `'auto'`),
 * mirroring backend `DubiasProbeService.resolveProbeTarget` across all 13
 * Dubias-supported Sub2API platforms.
 */
const DUBIAS_PLATFORM_TYPE_PROTOCOLS: Record<string, Record<string, DubiasProbeProtocol[]>> = {
  anthropic: {
    oauth: ['messages'],
    'setup-token': ['messages'],
    apikey: ['messages'],
    bedrock: ['messages'],
    service_account: ['messages']
  },
  openai: {
    oauth: ['responses'],
    'setup-token': ['responses'],
    cpr: ['responses'],
    apikey: ['responses', 'chat_completions']
  },
  gemini: {
    apikey: ['gemini'],
    oauth: ['gemini'],
    service_account: ['gemini']
  },
  grok: {
    oauth: ['responses', 'chat_completions'],
    apikey: ['responses', 'chat_completions']
  },
  antigravity: {
    oauth: ['gemini'],
    apikey: ['messages', 'gemini'],
    upstream: ['messages']
  },
  kimi: {
    apikey: ['chat_completions', 'responses', 'messages']
  },
  zhipu: {
    apikey: ['chat_completions', 'messages']
  },
  deepseek: {
    apikey: ['chat_completions', 'responses', 'messages']
  },
  minimax: {
    apikey: ['chat_completions', 'responses', 'messages']
  },
  opencode_go: {
    apikey: ['chat_completions', 'responses', 'messages']
  },
  command_code: {
    apikey: ['chat_completions', 'responses', 'messages']
  },
  ollama_cloud: {
    apikey: ['chat_completions', 'responses', 'messages']
  },
  cline: {
    apikey: ['chat_completions']
  }
}

/**
 * Reports whether an account is eligible for the on-demand Dubias fingerprint probe.
 * Mirrors backend fail-closed matrix (rejects typesafe, composite, OpenAI agent_identity,
 * and any unrecognized platform/type combination).
 */
export function supportsDubiasProbe(account: AccountCapabilityTarget): boolean {
  if (!account) return false
  if (isOpenAIAgentIdentity(account)) return false
  const byType = DUBIAS_PLATFORM_TYPE_PROTOCOLS[account.platform]
  if (!byType) return false
  return Array.isArray(byType[account.type])
}

export function getAllowedDubiasProtocols(account: AccountCapabilityTarget): DubiasProbeProtocol[] {
  if (!account || isOpenAIAgentIdentity(account)) {
    return ['auto', 'responses', 'chat_completions', 'messages', 'gemini']
  }
  const allowed = DUBIAS_PLATFORM_TYPE_PROTOCOLS[account.platform]?.[account.type]
  if (!allowed) {
    return ['auto']
  }
  return ['auto', ...allowed]
}

export function getPlatformFallbackDubiasModel(platform: string | undefined): string {
  switch (platform) {
    case 'openai':
      return 'gpt-5.4'
    case 'anthropic':
    case 'antigravity':
      return 'claude-sonnet-4-6'
    case 'gemini':
      return 'gemini-3.5-flash'
    case 'grok':
      return 'grok-4.5'
    case 'kimi':
      return 'kimi-k2'
    case 'zhipu':
      return 'glm-4.7'
    case 'deepseek':
      return 'deepseek-flash'
    case 'minimax':
      return 'MiniMax-M2.5'
    case 'opencode_go':
    case 'ollama_cloud':
      return 'glm-5.3'
    case 'command_code':
    case 'cline':
      return 'deepseek/deepseek-v4-flash'
    default:
      return ''
  }
}

function isNonTextProbeModel(modelId: string): boolean {
  const lower = modelId.toLowerCase()
  return (
    lower.includes('-image') ||
    lower.startsWith('gpt-image-') ||
    lower.includes('imagine') ||
    lower.includes('-video') ||
    lower.includes('embedding') ||
    lower.includes('tts') ||
    lower.includes('whisper')
  )
}

export function pickDefaultDubiasModel(
  platform: string | undefined,
  availableModels: ClaudeModel[]
): string {
  const fallback = getPlatformFallbackDubiasModel(platform)
  const textModels = availableModels.filter((m) => !isNonTextProbeModel(m.id))
  const candidates = textModels.length > 0 ? textModels : availableModels
  if (!candidates.length) {
    return fallback
  }

  if (fallback) {
    const exact = candidates.find((m) => m.id === fallback)
    if (exact) return exact.id
  }

  if (platform === 'anthropic' || platform === 'antigravity') {
    const sonnet = candidates.find((m) => m.id.toLowerCase().includes('sonnet'))
    if (sonnet) return sonnet.id
  } else if (platform === 'openai') {
    const preferred =
      candidates.find((m) => m.id.toLowerCase().startsWith('gpt-5')) ||
      candidates.find((m) => m.id.toLowerCase().startsWith('gpt-'))
    if (preferred) return preferred.id
  } else if (platform === 'gemini') {
    const preferred =
      candidates.find((m) => m.id.toLowerCase().includes('flash')) ||
      candidates.find((m) => m.id.toLowerCase().includes('pro'))
    if (preferred) return preferred.id
  } else if (platform === 'grok') {
    const preferred =
      candidates.find((m) => m.id.toLowerCase().includes('grok-4')) ||
      candidates.find((m) => m.id.toLowerCase().startsWith('grok'))
    if (preferred) return preferred.id
  }

  return candidates[0].id
}
