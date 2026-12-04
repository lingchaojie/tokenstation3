import type { GroupPlatform } from '@/types'
import { DEFAULT_OPENAI_CLIENT_MODEL } from '@/constants/clientModels'
import type { OpenCodeGatewayModel } from '@/api/openCodeCatalog'
import { gatewayRoot, openAIV1BaseUrl } from '@/utils/gatewayBaseUrl'

export type SupportedGuideClient = 'claude_code' | 'codex' | 'opencode' | 'cc_switch'
export type SupportedGuideOS = 'macos' | 'windows' | 'linux'
export type WindowsGuideShell = 'powershell' | 'cmd'
export type CodexAuthMode = 'legacy' | 'api-key'

export interface ClientConfigInput {
  client: SupportedGuideClient
  os: SupportedGuideOS
  platform: GroupPlatform | 'unified'
  apiKey: string
  baseUrl: string
  allowMessagesDispatch?: boolean
  windowsShell?: WindowsGuideShell
  codexAuthMode?: CodexAuthMode
  codexModel?: string
  codexReasoningEffort?: string | null
  codexModelCatalogPath?: string
  codexModelCatalogUrl?: string
  openCodeModels?: OpenCodeGatewayModel[]
}

export interface ClientConfigFile {
  path: string
  content: string
  hintKey?: string
  hint?: string
}

export function getDefaultCodexAuthMode(platform?: ClientConfigInput['platform']): CodexAuthMode {
  return platform === 'openai' || platform === 'unified' ? 'api-key' : 'legacy'
}

function openCodePath(os: SupportedGuideOS): string {
  return os === 'windows'
    ? '%userprofile%\\.config\\opencode\\opencode.json'
    : '~/.config/opencode/opencode.json'
}

function escapeTomlBasicString(value: string): string {
  return value
    .replace(/\\/g, '\\\\')
    .replace(/"/g, '\\"')
    .replace(/\n/g, '\\n')
    .replace(/\r/g, '\\r')
    .replace(/\t/g, '\\t')
}

function buildOpenCodeFiles(input: ClientConfigInput): ClientConfigFile[] {
  const models = input.openCodeModels ?? []
  if (!models.length) return []

  const groups = new Map<'linx-claude' | 'linx-openai', OpenCodeGatewayModel[]>()
  for (const model of models) {
    const isClaude = input.platform === 'anthropic' || input.platform === 'kiro' ||
      (input.platform === 'unified' && model.id.toLowerCase().startsWith('claude-'))
    const provider = isClaude ? 'linx-claude' : 'linx-openai'
    if (!groups.has(provider)) groups.set(provider, [])
    groups.get(provider)!.push(model)
  }

  const providers = Object.fromEntries(Array.from(groups, ([provider, available]) => {
    const isClaude = provider === 'linx-claude'
    return [provider, {
      name: isClaude ? 'LINX2 Claude' : 'LINX2 OpenAI',
      package: isClaude ? '@opencode/ai/providers/anthropic' : '@opencode/ai/providers/openai-compatible/responses',
      settings: { baseURL: openAIV1BaseUrl(input.baseUrl), apiKey: input.apiKey },
      ...(!isClaude ? { body: { store: false } } : {}),
      models: Object.fromEntries(available.map((model) => [
        model.id,
        {
          name: model.name || model.id,
          capabilities: {
            tools: true,
            input: Array.isArray(model.input) && model.input.includes('image') ? ['text', 'image'] : ['text'],
            ...(model.reasoningEfforts?.some((effort) => effort !== 'none')
              ? { reasoning: { supported: true, effort: model.reasoningEfforts } }
              : {})
          }
        }
      ]))
    }]
  }))

  const defaultProvider = groups.has('linx-claude') ? 'linx-claude' : 'linx-openai'
  const available = groups.get(defaultProvider)!
  const preferred = defaultProvider === 'linx-claude' ? 'claude-sonnet-4-6' : DEFAULT_OPENAI_CLIENT_MODEL
  const defaultModel = available.find((model) => model.id === preferred) ?? available[0]!
  const preferredSmall = defaultProvider === 'linx-claude' ? 'claude-haiku-4-5-20251001' : 'gpt-5.3-codex-spark'
  const smallModel = available.find((model) => model.id === preferredSmall) ?? defaultModel
  const content = JSON.stringify({
    $schema: 'https://opencode.ai/config.json',
    model: `${defaultProvider}/${defaultModel.id}`,
    agents: { title: { model: `${defaultProvider}/${smallModel.id}` } },
    providers
  }, null, 2)

  return [{ path: openCodePath(input.os), content, hintKey: 'keys.useKeyModal.opencode.hint' }]
}

const CODEX_GATEWAY_KEY_ENV = 'LINX2_API_KEY'

function codexEnvironmentFile(input: ClientConfigInput): ClientConfigFile {
  const hintKey = 'keys.useKeyModal.openai.environmentHint'
  if (input.os === 'windows') {
    if (input.windowsShell === 'cmd') {
      return { path: 'Command Prompt', content: `set "${CODEX_GATEWAY_KEY_ENV}=${input.apiKey}"`, hintKey }
    }
    return {
      path: 'PowerShell',
      content: `$env:${CODEX_GATEWAY_KEY_ENV} = '${input.apiKey.replace(/'/g, "''")}'`,
      hintKey
    }
  }
  return {
    path: 'Terminal',
    content: `export ${CODEX_GATEWAY_KEY_ENV}='${input.apiKey.replace(/'/g, "'\\''")}'`,
    hintKey
  }
}

function buildCcSwitchClaudeFile(endpoint: string, apiKey: string): ClientConfigFile {
  return {
    path: 'CC Switch → Claude Code → Custom',
    content: `App: Claude Code
Preset: Custom
Name: TokenStation
Endpoint: ${endpoint}
API Key: ${apiKey}`,
    hintKey: 'keys.useKeyModal.ccSwitch.hint'
  }
}

function buildCcSwitchCodexFile(endpoint: string, apiKey: string): ClientConfigFile {
  return {
    path: 'CC Switch → Codex → Custom',
    content: `App: Codex
Preset: Custom
Name: TokenStation
Endpoint: ${endpoint}
API Key: ${apiKey}
Model: ${DEFAULT_OPENAI_CLIENT_MODEL}
Wire API: responses`,
    hintKey: 'keys.useKeyModal.ccSwitch.hint'
  }
}

export function buildClientConfigFiles(input: ClientConfigInput): ClientConfigFile[] {
  const bare = gatewayRoot(input.baseUrl)

  if (input.client === 'claude_code') {
    const isWindows = input.os === 'windows'
    const windowsShell = input.windowsShell ?? 'powershell'
    let path = 'Terminal'
    let content = `export ANTHROPIC_BASE_URL="${bare}"
export ANTHROPIC_AUTH_TOKEN="${input.apiKey}"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
export CLAUDE_CODE_ATTRIBUTION_HEADER=0
export CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`

    if (isWindows && windowsShell === 'cmd') {
      path = 'Command Prompt'
      content = `set ANTHROPIC_BASE_URL=${bare}
set ANTHROPIC_AUTH_TOKEN=${input.apiKey}
set CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
set CLAUDE_CODE_ATTRIBUTION_HEADER=0
set CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`
    } else if (isWindows) {
      path = 'PowerShell'
      content = `$env:ANTHROPIC_BASE_URL="${bare}"
$env:ANTHROPIC_AUTH_TOKEN="${input.apiKey}"
$env:CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
$env:CLAUDE_CODE_ATTRIBUTION_HEADER=0
$env:CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`
    }

    const settingsPath = isWindows
      ? '%userprofile%\\.claude\\settings.json'
      : '~/.claude/settings.json'
    const settingsContent = JSON.stringify({
      env: {
        ANTHROPIC_BASE_URL: bare,
        ANTHROPIC_AUTH_TOKEN: input.apiKey,
        CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1',
        CLAUDE_CODE_ATTRIBUTION_HEADER: '0',
        CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY: '1'
      }
    }, null, 2)

    return [
      { path, content },
      {
        path: settingsPath,
        content: settingsContent,
        hintKey: 'keys.useKeyModal.claudeSettingsHint'
      }
    ]
  }

  if (input.client === 'opencode') {
    return buildOpenCodeFiles(input)
  }

  if (input.client === 'cc_switch') {
    if (input.platform === 'unified') {
      return [
        buildCcSwitchClaudeFile(bare, input.apiKey),
        buildCcSwitchCodexFile(bare, input.apiKey)
      ]
    }
    if (input.platform === 'anthropic' || input.platform === 'antigravity') {
      const endpoint = input.platform === 'antigravity' ? `${bare}/antigravity` : bare
      return [buildCcSwitchClaudeFile(endpoint, input.apiKey)]
    }
    return [buildCcSwitchCodexFile(bare, input.apiKey)]
  }

  const configDir = input.os === 'windows' ? '%userprofile%\\.codex' : '~/.codex'
  const defaultAuthMode = getDefaultCodexAuthMode(input.platform)
  const nativeImageEnabled = (input.codexAuthMode ?? defaultAuthMode) === 'api-key'
  const providerAuthConfig = nativeImageEnabled
    ? `requires_openai_auth = false
http_headers = { "x-openai-actor-authorization" = "local-image-extension" }`
    : 'requires_openai_auth = false'
  const codexModel = escapeTomlBasicString(input.codexModel || (input.codexModelCatalogUrl ? '' : DEFAULT_OPENAI_CLIENT_MODEL))
  const codexModelLines = codexModel ? `model = "${codexModel}"\nreview_model = "${codexModel}"\n` : ''
  const reasoningEffortLine = !codexModel || input.codexReasoningEffort === null
    ? ''
    : `model_reasoning_effort = "${escapeTomlBasicString(input.codexReasoningEffort || 'xhigh')}"\n`
  const modelCatalogLine = input.codexModelCatalogPath && !input.codexModelCatalogUrl
    ? `model_catalog_json = "${escapeTomlBasicString(input.codexModelCatalogPath)}"\n`
    : ''
  const remoteCatalogLine = input.codexModelCatalogUrl
    ? `model_catalog_url = "${escapeTomlBasicString(input.codexModelCatalogUrl)}"\n`
    : ''
  const configContent = `model_provider = "linx2ai"
${codexModelLines}${defaultAuthMode === 'api-key' ? 'web_search = "live"\n' : ''}${reasoningEffortLine}${modelCatalogLine}
[model_providers.linx2ai]
name = "linx2ai"
base_url = "${escapeTomlBasicString(bare)}"
${remoteCatalogLine}wire_api = "responses"
env_key = "${CODEX_GATEWAY_KEY_ENV}"
${providerAuthConfig}

[features]
${input.codexModelCatalogUrl ? 'api_key_model_discovery = true\n' : ''}${nativeImageEnabled ? 'image_generation = true\n' : ''}goals = true`
  return [
    {
      path: `${configDir}/config.toml`,
      content: configContent,
      hintKey: 'keys.useKeyModal.openai.configTomlHint'
    },
    codexEnvironmentFile(input)
  ]
}
