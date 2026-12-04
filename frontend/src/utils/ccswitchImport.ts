import type { GroupPlatform } from '@/types'
import { DEFAULT_OPENAI_CLIENT_MODEL } from '@/constants/clientModels'
import { gatewayRoot } from '@/utils/gatewayBaseUrl'

export const GROK_CC_SWITCH_MODEL = 'grok-4.5'

export type CcSwitchClientType = 'claude' | 'codex' | 'gemini'
type CcSwitchImportPlatform = GroupPlatform | 'unified'

export interface CcSwitchImportConfig {
  app: string
  endpoint: string
  model?: string
  apiFormat?: 'anthropic' | 'openai_responses'
}

export interface CcSwitchImportDeeplinkInput {
  baseUrl: string
  platform?: CcSwitchImportPlatform | null
  clientType: CcSwitchClientType
  providerName: string
  apiKey: string
  usageScript: string
}

/**
 * Imports keep the bare gateway root. Users may subsequently edit CC Switch's
 * stored base URL to include /v1, so balance queries normalize it independently.
 */
export const CC_SWITCH_USAGE_SCRIPT = `({
    request: {
      url: "{{baseUrl}}".replace(/\\/+$/, "").replace(/\\/v1$/, "") + "/v1/usage",
      method: "GET",
      headers: { "Authorization": "Bearer {{apiKey}}" }
    },
    extractor: function(response) {
      const remaining = response?.remaining ?? response?.quota?.remaining ?? response?.balance;
      const unit = response?.unit ?? response?.quota?.unit ?? "USD";
      return {
        isValid: response?.is_active ?? response?.isValid ?? true,
        remaining,
        unit
      };
    }
  })`

export function resolveCcSwitchImportConfig(
  platform: CcSwitchImportPlatform | undefined | null,
  clientType: CcSwitchClientType,
  baseUrl: string
): CcSwitchImportConfig {
  const root = gatewayRoot(baseUrl)

  switch (platform || 'anthropic') {
    case 'unified':
      return clientType === 'codex'
        ? { app: 'codex', endpoint: root, apiFormat: 'openai_responses', model: DEFAULT_OPENAI_CLIENT_MODEL }
        : { app: 'claude', endpoint: root, apiFormat: 'anthropic' }
    case 'antigravity':
      return {
        app: clientType === 'gemini' ? 'gemini' : 'claude',
        endpoint: `${root}/antigravity`
      }
    case 'openai':
      return {
        app: 'codex',
        endpoint: root,
        model: DEFAULT_OPENAI_CLIENT_MODEL
      }
    case 'gemini':
      return {
        app: 'gemini',
        endpoint: root
      }
    case 'grok':
      return {
        app: 'grokbuild',
        endpoint: root,
        model: GROK_CC_SWITCH_MODEL
      }
    default:
      return {
        app: 'claude',
        endpoint: root
      }
  }
}

export function buildCcSwitchImportDeeplink(input: CcSwitchImportDeeplinkInput): string {
  const config = resolveCcSwitchImportConfig(input.platform, input.clientType, input.baseUrl)
  const entries: [string, string][] = [
    ['resource', 'provider'],
    ['app', config.app],
    ['name', input.providerName],
    ['homepage', input.baseUrl],
    ['endpoint', config.endpoint],
    ['apiKey', input.apiKey],
    ['configFormat', 'json'],
    ['usageEnabled', 'true'],
    ['usageScript', btoa(input.usageScript)],
    ['usageAutoInterval', '30']
  ]

  if (config.model) {
    entries.splice(2, 0, ['model', config.model])
  }
  if (config.apiFormat) {
    entries.push(['apiFormat', config.apiFormat])
  }

  return `ccswitch://v1/import?${new URLSearchParams(entries).toString()}`
}
