import { describe, expect, it } from 'vitest'

import { buildClientConfigFiles, type ClientConfigInput } from '../clientConfigFiles'

const CLAUDE_SETTINGS = `{
  "env": {
    "ANTHROPIC_BASE_URL": "https://gateway.example.com",
    "ANTHROPIC_AUTH_TOKEN": "sk-test",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "CLAUDE_CODE_ATTRIBUTION_HEADER": "0",
    "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1"
  }
}`

const CODEX_CONFIG = `model_provider = "linx2ai"
model = "gpt-6.1-sol"
review_model = "gpt-6.1-sol"
web_search = "live"
model_reasoning_effort = "xhigh"

[model_providers.linx2ai]
name = "linx2ai"
base_url = "https://gateway.example.com"
wire_api = "responses"
env_key = "LINX2_API_KEY"
requires_openai_auth = false
http_headers = { "x-openai-actor-authorization" = "local-image-extension" }

[features]
image_generation = true
goals = true`

function input(overrides: Partial<ClientConfigInput> = {}): ClientConfigInput {
  return {
    client: 'claude_code',
    os: 'macos',
    platform: 'unified',
    apiKey: 'sk-test',
    baseUrl: 'https://gateway.example.com/v1/',
    ...overrides
  }
}

describe('buildClientConfigFiles', () => {
  it('generates a single native OpenCode V2 config from the selected Key model catalog', () => {
    const files = buildClientConfigFiles(input({
      client: 'opencode',
      openCodeModels: [{ id: 'claude-sonnet-4-6' }, { id: 'gpt-6.1-sol' }]
    }))
    expect(files).toHaveLength(1)
    const config = JSON.parse(files[0]!.content)
    expect(config.model).toBe('linx-claude/claude-sonnet-4-6')
    expect(Object.keys(config.providers['linx-claude'].models)).toEqual(['claude-sonnet-4-6'])
    expect(Object.keys(config.providers['linx-openai'].models)).toEqual(['gpt-6.1-sol'])
    expect(config.providers['linx-openai'].settings.baseURL).toBe('https://gateway.example.com/v1')
    expect(files[0]!.content).not.toContain('claude-fable-5')
  })

  it('binds the Codex remote catalog and inference to the gateway environment variable', () => {
    const [config, shell] = buildClientConfigFiles(input({
      client: 'codex',
      codexModelCatalogUrl: 'https://gateway.example.com/v1/models'
    }))
    expect(config?.content).toContain('env_key = "LINX2_API_KEY"')
    expect(config?.content).not.toContain('sk-test')
    expect(config?.content).not.toContain('network_access = "enabled"')
    expect(config?.content).not.toContain('disable_response_storage')
    expect(shell?.content).toContain("export LINX2_API_KEY='sk-test'")
  })

  it.each(['macos', 'linux'] as const)(
    'builds the current Claude Code files for %s',
    (os) => {
      expect(buildClientConfigFiles(input({ os }))).toEqual([
        {
          path: 'Terminal',
          content: `export ANTHROPIC_BASE_URL="https://gateway.example.com"
export ANTHROPIC_AUTH_TOKEN="sk-test"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
export CLAUDE_CODE_ATTRIBUTION_HEADER=0
export CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`
        },
        {
          path: '~/.claude/settings.json',
          content: CLAUDE_SETTINGS,
          hintKey: 'keys.useKeyModal.claudeSettingsHint'
        }
      ])
    }
  )

  it('defaults Windows Claude Code output to PowerShell', () => {
    expect(buildClientConfigFiles(input({ os: 'windows' }))).toEqual([
      {
        path: 'PowerShell',
        content: `$env:ANTHROPIC_BASE_URL="https://gateway.example.com"
$env:ANTHROPIC_AUTH_TOKEN="sk-test"
$env:CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
$env:CLAUDE_CODE_ATTRIBUTION_HEADER=0
$env:CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`
      },
      {
        path: '%userprofile%\\.claude\\settings.json',
        content: CLAUDE_SETTINGS,
        hintKey: 'keys.useKeyModal.claudeSettingsHint'
      }
    ])
  })

  it('builds the current Claude Code CMD output when explicitly selected', () => {
    expect(buildClientConfigFiles(input({ os: 'windows', windowsShell: 'cmd' }))).toEqual([
      {
        path: 'Command Prompt',
        content: `set ANTHROPIC_BASE_URL=https://gateway.example.com
set ANTHROPIC_AUTH_TOKEN=sk-test
set CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
set CLAUDE_CODE_ATTRIBUTION_HEADER=0
set CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`
      },
      {
        path: '%userprofile%\\.claude\\settings.json',
        content: CLAUDE_SETTINGS,
        hintKey: 'keys.useKeyModal.claudeSettingsHint'
      }
    ])
  })

  it.each(['macos', 'linux'] as const)(
    'builds the current Codex files for %s',
    (os) => {
      expect(buildClientConfigFiles(input({ client: 'codex', os }))).toEqual([
        {
          path: '~/.codex/config.toml',
          content: CODEX_CONFIG,
          hintKey: 'keys.useKeyModal.openai.configTomlHint'
        },
        {
          path: 'Terminal',
          content: "export LINX2_API_KEY='sk-test'",
          hintKey: 'keys.useKeyModal.openai.environmentHint'
        }
      ])
    }
  )

  it('builds the current Codex files for Windows', () => {
    expect(buildClientConfigFiles(input({ client: 'codex', os: 'windows' }))).toEqual([
      {
        path: '%userprofile%\\.codex/config.toml',
        content: CODEX_CONFIG,
        hintKey: 'keys.useKeyModal.openai.configTomlHint'
      },
      {
        path: 'PowerShell',
        content: "$env:LINX2_API_KEY = 'sk-test'",
        hintKey: 'keys.useKeyModal.openai.environmentHint'
      }
    ])
  })

  it('normalizes the base path for each client protocol', () => {
    const claudeFiles = buildClientConfigFiles(input())
    const codexFiles = buildClientConfigFiles(input({ client: 'codex' }))
    const ccSwitchFiles = buildClientConfigFiles(input({ client: 'cc_switch' }))
    expect([...claudeFiles, ...codexFiles, ...ccSwitchFiles]
      .every((file) => !file.content.includes('https://gateway.example.com/v1'))).toBe(true)
    const [openCodeFile] = buildClientConfigFiles(input({ client: 'opencode', openCodeModels: [{ id: 'gpt-6.1-sol' }] }))
    expect(JSON.parse(openCodeFile!.content).providers['linx-openai'].settings.baseURL).toBe('https://gateway.example.com/v1')
  })

  it('keeps the Claude key only in its required shell and settings values', () => {
    const files = buildClientConfigFiles(input())

    expect(files).toHaveLength(2)
    expect(files[0]?.content.match(/sk-test/g)).toHaveLength(1)
    expect(files[1]?.content.match(/sk-test/g)).toHaveLength(1)
    expect(files.map((file) => file.path).join('\n')).not.toContain('sk-test')
  })

  it('keeps the Codex key in the shell command and out of config.toml', () => {
    for (const codexAuthMode of ['api-key', 'legacy'] as const) {
      const [config, shell] = buildClientConfigFiles(input({ client: 'codex', codexAuthMode }))
      expect(config?.content).not.toContain('sk-test')
      expect(config?.content).toContain('env_key = "LINX2_API_KEY"')
      expect(shell?.content).toBe("export LINX2_API_KEY='sk-test'")
    }
  })

  it.each([
    ['macos', '~/.config/opencode/opencode.json'],
    ['linux', '~/.config/opencode/opencode.json'],
    ['windows', '%userprofile%\\.config\\opencode\\opencode.json']
  ] as const)('builds an official OpenCode provider config for %s', (os, expectedPath) => {
    const [file] = buildClientConfigFiles(input({
      client: 'opencode',
      os,
      platform: 'openai',
      openCodeModels: [{ id: 'gpt-6.1-sol', name: 'GPT-6.1 Sol' }]
    }))

    expect(file?.path).toBe(expectedPath)
    expect(file?.hintKey).toBe('keys.useKeyModal.opencode.hint')
    const parsed = JSON.parse(file?.content ?? '')
    expect(parsed.$schema).toBe('https://opencode.ai/config.json')
    expect(parsed.model).toBe('linx-openai/gpt-6.1-sol')
    expect(parsed.agents.title.model).toBe('linx-openai/gpt-6.1-sol')
    expect(parsed.providers['linx-openai'].models).toEqual({
      'gpt-6.1-sol': { name: 'GPT-6.1 Sol', capabilities: { tools: true, input: ['text'] } }
    })
    expect(parsed.providers['linx-openai'].settings).toEqual({
      baseURL: 'https://gateway.example.com/v1',
      apiKey: 'sk-test'
    })
  })

  it('does not generate an OpenCode default before a compatible model is available', () => {
    expect(buildClientConfigFiles(input({ client: 'opencode' }))).toEqual([])
    expect(buildClientConfigFiles(input({ client: 'opencode', openCodeModels: [] }))).toEqual([])
  })

  it('uses the first routed model when the preferred default is unavailable', () => {
    const [file] = buildClientConfigFiles(input({
      client: 'opencode',
      platform: 'deepseek',
      openCodeModels: [{ id: 'deepseek-v4-pro' }]
    }))
    const parsed = JSON.parse(file?.content ?? '')
    expect(parsed.model).toBe('linx-openai/deepseek-v4-pro')
    expect(Object.keys(parsed.providers['linx-openai'].models)).toEqual(['deepseek-v4-pro'])
  })

  it('builds copyable CC Switch fields for a unified key', () => {
    expect(buildClientConfigFiles(input({ client: 'cc_switch' }))).toEqual([
      {
        path: 'CC Switch → Claude Code → Custom',
        content: `App: Claude Code
Preset: Custom
Name: TokenStation
Endpoint: https://gateway.example.com
API Key: sk-test`,
        hintKey: 'keys.useKeyModal.ccSwitch.hint'
      },
      {
        path: 'CC Switch → Codex → Custom',
        content: `App: Codex
Preset: Custom
Name: TokenStation
Endpoint: https://gateway.example.com
API Key: sk-test
Model: gpt-6.1-sol
Wire API: responses`,
        hintKey: 'keys.useKeyModal.ccSwitch.hint'
      }
    ])
  })

  it('keeps the Anthropic protocol for alternate model IDs on a fixed Anthropic key', () => {
    const [file] = buildClientConfigFiles(input({
      client: 'opencode',
      platform: 'anthropic',
      openCodeModels: [{ id: 'custom-model' }]
    }))
    const parsed = JSON.parse(file?.content ?? '')
    expect(parsed.model).toBe('linx-claude/custom-model')
    expect(parsed.providers['linx-openai']).toBeUndefined()
  })

  it('builds only the compatible CC Switch target for typed keys', () => {
    expect(buildClientConfigFiles(input({
      client: 'cc_switch',
      platform: 'anthropic'
    })).map((file) => file.path)).toEqual(['CC Switch → Claude Code → Custom'])

    const codexFiles = buildClientConfigFiles(input({
      client: 'cc_switch',
      platform: 'openai'
    }))
    expect(codexFiles.map((file) => file.path)).toEqual(['CC Switch → Codex → Custom'])
    expect(codexFiles[0]?.content).toContain('Model: gpt-6.1-sol')
  })
})
