import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { nextTick } from 'vue'

const { copyToClipboardMock, saveAsMock } = vi.hoisted(() => ({
  copyToClipboardMock: vi.fn().mockResolvedValue(true),
  saveAsMock: vi.fn()
}))

vi.mock('vue-i18n', () => ({
  useI18n: () => ({
    t: (key: string) => key
  })
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({
    copyToClipboard: copyToClipboardMock
  })
}))

vi.mock('file-saver', () => ({
  saveAs: saveAsMock
}))

import UseKeyModal from '../UseKeyModal.vue'
import { codexModel } from '@/api/__tests__/fixtures/codexModel'
import {
  buildClientConfigFiles,
  type SupportedGuideClient,
  type SupportedGuideOS,
  type WindowsGuideShell
} from '../clientConfigFiles'
import zhDashboard from '@/i18n/locales/zh/dashboard'
import enDashboard from '@/i18n/locales/en/dashboard'

const modalStubs = {
  BaseDialog: {
    template: '<div><slot /><slot name="footer" /></div>'
  },
  Icon: {
    template: '<span />'
  }
}

function generatedFiles(wrapper: VueWrapper): Array<{ path: string; content: string }> {
  return wrapper.findAll('.linx-code-panel').map((panel) => ({
    path: panel.find('span.font-mono').text(),
    content: panel.find('pre code').text()
  }))
}

function generatedFileContent(wrapper: VueWrapper, pathSuffix: string): string {
  const panel = wrapper.findAll('.linx-code-panel').find((candidate) =>
    candidate.find('span.font-mono').text().endsWith(pathSuffix)
  )

  expect(panel, `generated file ending in ${pathSuffix}`).toBeDefined()
  return panel!.find('pre code').text()
}

async function mountCodexExample(platform: 'openai' | 'unified', baseUrl: string) {
  const wrapper = mount(UseKeyModal, {
    props: {
      show: true,
      apiKey: 'sk-test',
      baseUrl,
      platform
    },
    global: {
      stubs: {
        BaseDialog: {
          template: '<div><slot /><slot name="footer" /></div>'
        },
        Icon: {
          template: '<span />'
        }
      }
    }
  })

  const codexTab = wrapper.findAll('nav[aria-label="Client"] button').find((button) =>
    button.text().includes('keys.useKeyModal.cliTabs.codexCli')
  )

  expect(codexTab).toBeDefined()
  await codexTab!.trigger('click')
  await nextTick()

  return wrapper
}

function expectCodexFileContract(wrapper: VueWrapper, expectedBaseUrl: string) {
  const configToml = generatedFileContent(wrapper, 'config.toml')

  expect(configToml).toContain('model_provider = "linx2ai"')
  expect(configToml).toContain('model = "gpt-6.1-sol"')
  expect(configToml).toContain('review_model = "gpt-6.1-sol"')
  expect(configToml).toContain('web_search = "live"')
  expect(wrapper.get('[data-testid="codex-auth-mode-api-key"]').attributes('aria-checked')).toBe('true')
  expect(configToml).toContain(`[model_providers.linx2ai]\nname = "linx2ai"\nbase_url = "${expectedBaseUrl}"`)
  expect(configToml).toContain('wire_api = "responses"')
  expect(configToml).toContain('requires_openai_auth = false')
  const features = configToml.split('[features]\n')[1]?.split('\n[')[0]
  expect(features).toContain('goals = true')
  expect(features).toContain('image_generation = true')
  expect(configToml).not.toContain('sk-test')
  expect(configToml).toContain('env_key = "LINX2_API_KEY"')
  expect(configToml).not.toMatch(/^\s*(?:api_)?key\s*=/m)
  expect(generatedFiles(wrapper).find(({ path }) => ['PowerShell', 'Terminal'].includes(path))?.content).toContain('LINX2_API_KEY')
}

function readBlobAsText(blob: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.addEventListener('load', () => resolve(String(reader.result || '')))
    reader.addEventListener('error', () => reject(reader.error))
    reader.readAsText(blob)
  })
}

describe('UseKeyModal', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    saveAsMock.mockClear()
  })

  it('shows only native SystemOne instructions with valid CMD JSON for TypeSafe', async () => {
    const wrapper = mount(UseKeyModal, {
      props: { show: true, apiKey: 'sk-native', baseUrl: 'https://example.com/v1/', platform: 'typesafe' },
      global: { stubs: modalStubs }
    })
    const clientTabs = wrapper.get('nav[aria-label="Client"]').text()
    expect(clientTabs).toContain('keys.useKeyModal.cliTabs.systemOne')
    expect(clientTabs).not.toContain('keys.useKeyModal.cliTabs.codexCli')
    const unix = wrapper.get('pre code').text()
    expect(unix).toContain('https://example.com/v1/systemone')
    expect(unix).not.toContain('/v1/v1')
    await wrapper.findAll('button').find(button => button.text().trim() === 'Windows CMD')!.trigger('click')
    const body = wrapper.get('pre code').text().match(/--data "(.*)"$/)?.[1]
    expect(body).toContain('\\"model\\"')
    expect(JSON.parse(body!.replace(/\\"/g, '"'))).toMatchObject({ model: 'jev-latest', state: 'Text to evaluate' })
    await wrapper.findAll('button').find(button => button.text().trim() === 'PowerShell')!.trigger('click')
    expect(wrapper.get('pre code').text()).toContain('Invoke-RestMethod -Method Post -Uri "https://example.com/v1/systemone"')
  })

  it('aborts catalog requests on key changes and unmount and ignores stale results', async () => {
    let resolveOld!: (value: unknown) => void
    const fetchMock = vi.fn()
      .mockImplementationOnce(() => new Promise(resolve => { resolveOld = resolve }))
      .mockImplementationOnce(() => new Promise(() => {}))
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = await mountCodexExample('unified', 'https://example.com')
    await wrapper.get('[data-testid="codex-model-catalog-fetch"]').trigger('click')
    const oldSignal = fetchMock.mock.calls[0]![1].signal as AbortSignal
    await wrapper.setProps({ apiKey: 'sk-new' })
    expect(oldSignal.aborted).toBe(true)
    resolveOld({ ok: true, text: async () => JSON.stringify({ models: [codexModel('stale-model')] }) })
    await flushPromises()
    expect(generatedFileContent(wrapper, 'config.toml')).not.toContain('stale-model')
    await wrapper.get('[data-testid="codex-model-catalog-fetch"]').trigger('click')
    const newSignal = fetchMock.mock.calls[1]![1].signal as AbortSignal
    wrapper.unmount()
    expect(newSignal.aborted).toBe(true)
  })

  it('shows only Claude Code for Claude Code-only groups', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-anthropic-test',
        baseUrl: 'https://example.com/v1',
        platform: 'anthropic'
      },
      global: {
        stubs: {
          BaseDialog: { template: '<div><slot /><slot name="footer" /></div>' },
          Icon: { template: '<span />' }
        }
      }
    })

    const clientTabs = () => wrapper.find('nav[aria-label="Client"]').text()
    expect(clientTabs()).toContain('keys.useKeyModal.cliTabs.codexCli')
    expect(clientTabs()).toContain('keys.useKeyModal.cliTabs.opencode')

    const codexTab = wrapper.find('nav[aria-label="Client"]').findAll('button').find(
      (button) => button.text().includes('keys.useKeyModal.cliTabs.codexCli')
    )
    await codexTab!.trigger('click')
    await wrapper.setProps({ claudeCodeOnly: true })

    expect(clientTabs()).toContain('keys.useKeyModal.cliTabs.claudeCode')
    expect(clientTabs()).not.toContain('keys.useKeyModal.cliTabs.codexCli')
    expect(clientTabs()).not.toContain('keys.useKeyModal.cliTabs.opencode')
    expect(wrapper.find('pre code').text()).toContain('CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC')

    await wrapper.setProps({ platform: 'openai' })
    expect(clientTabs()).toContain('keys.useKeyModal.cliTabs.claudeCode')
    expect(clientTabs()).not.toContain('keys.useKeyModal.cliTabs.codexCli')
    expect(clientTabs()).not.toContain('keys.useKeyModal.cliTabs.opencode')
    expect(wrapper.find('pre code').text()).toContain('ANTHROPIC_BASE_URL')
  })

  it.each([
    {
      name: 'Claude Unix',
      client: 'claude_code' as SupportedGuideClient,
      os: 'macos' as SupportedGuideOS,
      clientLabel: null,
      shellLabel: null,
      windowsShell: undefined
    },
    {
      name: 'Claude PowerShell',
      client: 'claude_code' as SupportedGuideClient,
      os: 'windows' as SupportedGuideOS,
      clientLabel: null,
      shellLabel: 'PowerShell',
      windowsShell: 'powershell' as WindowsGuideShell
    },
    {
      name: 'Claude CMD',
      client: 'claude_code' as SupportedGuideClient,
      os: 'windows' as SupportedGuideOS,
      clientLabel: null,
      shellLabel: 'Windows CMD',
      windowsShell: 'cmd' as WindowsGuideShell
    },
    {
      name: 'Codex Unix',
      client: 'codex' as SupportedGuideClient,
      os: 'macos' as SupportedGuideOS,
      clientLabel: 'keys.useKeyModal.cliTabs.codexCli',
      shellLabel: null,
      windowsShell: undefined
    },
    {
      name: 'Codex Windows',
      client: 'codex' as SupportedGuideClient,
      os: 'windows' as SupportedGuideOS,
      clientLabel: 'keys.useKeyModal.cliTabs.codexCli',
      shellLabel: 'Windows',
      windowsShell: undefined
    }
  ])('matches shared configuration paths and contents for $name', async ({
    client,
    os,
    clientLabel,
    shellLabel,
    windowsShell
  }) => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://gateway.example.com/v1/',
        platform: 'unified'
      },
      global: { stubs: modalStubs }
    })

    if (clientLabel) {
      const clientTab = wrapper.findAll('nav[aria-label="Client"] button').find((button) =>
        button.text().includes(clientLabel)
      )
      expect(clientTab).toBeDefined()
      await clientTab!.trigger('click')
      await nextTick()
    }

    if (shellLabel) {
      const shellTab = wrapper.findAll('nav[aria-label="Tabs"] button').find((button) =>
        button.text().trim() === shellLabel
      )
      expect(shellTab).toBeDefined()
      await shellTab!.trigger('click')
      await nextTick()
    }

    const expected = buildClientConfigFiles({
      client,
      os,
      platform: 'unified',
      apiKey: 'sk-test',
      baseUrl: 'https://gateway.example.com/v1/',
      windowsShell
    }).map(({ path, content }) => ({ path, content }))

    expect(generatedFiles(wrapper)).toEqual(expected)
  })

  it('renders Grok Build and OpenCode setup for Grok groups', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-grok-test',
        baseUrl: 'https://example.com/v1',
        platform: 'grok'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const grokTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.grokCli')
    )
    expect(grokTab).toBeDefined()

    const allCode = wrapper.findAll('pre code').map((code) => code.text()).join('\n')
    expect(allCode).toContain('GROK_MODELS_BASE_URL')
    expect(allCode).toContain('XAI_API_KEY')
    expect(allCode).toContain('[model."grok-4.5"]')
    expect(allCode).toContain('[model."grok-build-0.1"]')
    expect(allCode).toContain('[model."grok-4.20-multi-agent-0309"]')
    expect(allCode).toContain('[model."grok-4.3"]')
    expect(allCode).toContain('default = "grok-4.5"')
    expect(allCode).toContain('models_base_url = "https://example.com"')
    expect(allCode).toContain('models_list_url = "https://example.com/models"')
    expect(allCode).toContain('xai_api_base_url = "https://example.com"')
    expect(allCode).toContain('cli_chat_proxy_base_url = "https://example.com"')
    expect(allCode).toContain('preferred_method = "api_key"')
    expect(allCode).toContain('image_description = "grok-4.5"')
    expect(allCode).toContain('auto_compact_threshold_percent = 80')
    expect(allCode).toContain('image_gen = true')
    expect(allCode).toContain('video_gen = true')
    expect(allCode).toContain('image_gen_model_override = "grok-imagine-image-quality"')
    expect(allCode).toContain('image_edit_model_override = "grok-imagine-edit"')
    expect(allCode).toContain('env_key = "XAI_API_KEY"')
    expect(allCode).toContain('Keep api_backend = "responses" on every model entry.')
    expect(allCode).toContain('grok-imagine-image')
    expect(allCode).toContain('grok-imagine-edit')
    expect(allCode).toMatch(/\[model\."grok-4\.5"\][\s\S]*?context_window = 500000/)
    expect(allCode).toMatch(/\[model\."grok-build-0\.1"\][\s\S]*?context_window = 256000/)
    // Prefer env_key; hardcode api_key only as commented alternative
    expect(allCode).not.toMatch(/^api_key = "sk-grok-test"$/m)

    const modelBlocks = allCode
      .split(/(?=^\[model\.)/m)
      .filter((block) => block.startsWith('[model."'))
    expect(modelBlocks.length).toBeGreaterThanOrEqual(4)
    for (const block of modelBlocks) {
      if (block.includes('# [model.')) continue
      expect(block).toContain('api_backend = "responses"')
    }

    const windowsTab = wrapper.findAll('button').find(
      (button) => button.text().trim() === 'Windows'
    )
    expect(windowsTab).toBeDefined()
    await windowsTab!.trigger('click')
    await nextTick()
    expect(wrapper.text().toLowerCase()).toContain('%userprofile%\\.grok\\config.toml')

    const opencodeTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.opencode')
    )
    expect(opencodeTab).toBeDefined()
    await opencodeTab!.trigger('click')
    await nextTick()

    const parsed = JSON.parse(wrapper.find('pre code').text())
    expect(parsed.provider.grok.npm).toBe('@ai-sdk/openai-compatible')
    expect(parsed.provider.grok.name).toBe('Grok via Sub2API')
    expect(parsed.provider.grok.options).toEqual({
      baseURL: 'https://example.com',
      apiKey: 'sk-grok-test'
    })
    expect(parsed.provider.grok.models['grok-4.5']).toBeDefined()
    expect(parsed.provider.grok.models['grok-4.5'].limit.context).toBe(500000)
    expect(parsed.provider.grok.models['grok-build-0.1']).toBeDefined()
    expect(parsed.provider.grok.models['grok-4.20-multi-agent-0309']).toBeDefined()
    expect(parsed.provider.grok.models['grok-composer-2.5-fast']).toBeDefined()
    expect(parsed.provider.grok.models['gpt-5.6']).toBeUndefined()
  })

  it('keeps Grok setup limited to native clients while cross-client mapping defaults off', () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-grok-test',
        baseUrl: 'https://example.com/v1',
        platform: 'grok'
      },
      global: { stubs: modalStubs }
    })

    const tabLabels = wrapper
      .findAll('nav[aria-label="Client"] button')
      .map((button) => button.text())

    expect(tabLabels).toEqual([
      'keys.useKeyModal.cliTabs.grokCli',
      'keys.useKeyModal.cliTabs.opencode'
    ])
    expect(tabLabels).not.toContain('keys.useKeyModal.cliTabs.claudeCode')
    expect(tabLabels).not.toContain('keys.useKeyModal.cliTabs.codexCli')
  })


  it('uses API Key Mode as the OpenAI Codex default', () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'openai'
      },
      global: { stubs: modalStubs }
    })

    const codeBlocks = wrapper.findAll('pre code').map((code) => code.text())
    const configToml = codeBlocks.find((content) => content.includes('model_provider = "linx2ai"'))

    expect(wrapper.get('[data-testid="codex-auth-mode-api-key"]').attributes('aria-checked')).toBe(
      'true'
    )
    expect(configToml).toBeDefined()
    expect(configToml).toContain('requires_openai_auth = false')
    expect(configToml).toContain('x-openai-actor-authorization')
    expect(configToml).toContain('env_key = "LINX2_API_KEY"')
    expect(codeBlocks).toContain("export LINX2_API_KEY='sk-test'")
    expect(wrapper.text()).not.toContain('auth.json')
    expect(wrapper.find('[data-testid="codex-api-key-restart-notice"]').exists()).toBe(true)
  })

  it('preserves the shared gateway-root configuration for Codex and Claude', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com',
        platform: 'openai',
        allowMessagesDispatch: true
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const codexConfig = wrapper.findAll('pre code')
      .map((code) => code.text())
      .find((content) => content.includes('model_provider = "linx2ai"'))
    expect(codexConfig).toContain('base_url = "https://example.com"')

    const claudeTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.claudeCode')
    )
    expect(claudeTab).toBeDefined()
    await claudeTab!.trigger('click')
    await nextTick()

    const claudeConfig = wrapper.findAll('pre code')
      .map((code) => code.text())
      .find((content) => content.startsWith('export ANTHROPIC_BASE_URL'))
    expect(claudeConfig).toContain('ANTHROPIC_BASE_URL="https://example.com"')
  })

  it('renders API Key Mode authorization in OpenAI Codex config', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'openai'
      },
      global: { stubs: modalStubs }
    })

    const apiKeyMode = wrapper.get('[data-testid="codex-auth-mode-api-key"]')
    await apiKeyMode.trigger('click')
    await nextTick()

    const codeBlocks = wrapper.findAll('pre code').map((code) => code.text())
    const configToml = codeBlocks.find((content) => content.includes('model_provider = "linx2ai"'))

    expect(apiKeyMode.attributes('aria-checked')).toBe('true')
    expect(configToml).toBeDefined()
    expect(configToml).toContain('requires_openai_auth = false')
    expect(configToml).toContain('http_headers = { "x-openai-actor-authorization" = "local-image-extension" }')
    expect(configToml).not.toContain('model_catalog_json')
    expect(configToml).not.toContain('model_catalog_url')
    expect(configToml).toContain('env_key = "LINX2_API_KEY"')
    expect(configToml).toContain('image_generation = true')
    expect(configToml).not.toContain('experimental_bearer_token')
    expect(codeBlocks).toContain("export LINX2_API_KEY='sk-test'")
    expect(wrapper.text()).not.toContain('auth.json')

    const restartNotice = wrapper.get('[data-testid="codex-api-key-restart-notice"]')
    expect(restartNotice.text()).toContain(
      'keys.useKeyModal.openai.authModeApiKeyRestartNotice'
    )

    await wrapper.get('[data-testid="codex-auth-mode-legacy"]').trigger('click')
    await nextTick()

    expect(wrapper.find('[data-testid="codex-api-key-restart-notice"]').exists()).toBe(false)
    expect(wrapper.findAll('pre code').map((code) => code.text()).join('\n')).not.toContain(
      'x-openai-actor-authorization'
    )
  })

  it('resets Codex authentication mode when the modal reopens or platform changes', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'openai'
      },
      global: { stubs: modalStubs }
    })

    await wrapper.get('[data-testid="codex-auth-mode-legacy"]').trigger('click')
    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true })
    await nextTick()

    expect(wrapper.get('[data-testid="codex-auth-mode-api-key"]').attributes('aria-checked')).toBe(
      'true'
    )
    expect(wrapper.findAll('pre code').map((code) => code.text()).join('\n')).toContain(
      'requires_openai_auth = false'
    )

    await wrapper.get('[data-testid="codex-auth-mode-legacy"]').trigger('click')
    await wrapper.setProps({ platform: 'gemini' })
    await wrapper.setProps({ platform: 'openai' })
    await nextTick()

    expect(wrapper.get('[data-testid="codex-auth-mode-api-key"]').attributes('aria-checked')).toBe(
      'true'
    )
    expect(wrapper.findAll('pre code').map((code) => code.text()).join('\n')).toContain(
      'x-openai-actor-authorization'
    )
  })

  it('orders OpenAI usage tabs with primary clients first and WorkBuddy last among them', () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'openai',
        allowMessagesDispatch: true
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const tabLabels = wrapper.findAll('nav[aria-label="Client"] button').map((button) => button.text())

    expect(tabLabels).toEqual([
      'keys.useKeyModal.cliTabs.claudeCode',
      'keys.useKeyModal.cliTabs.codexCli',
      'keys.useKeyModal.cliTabs.opencode',
      'keys.useKeyModal.cliTabs.ccSwitch',
      'keys.useKeyModal.cliTabs.openaiPythonSdk',
      'keys.useKeyModal.cliTabs.openaiImagen2PythonSdk',
      'keys.useKeyModal.cliTabs.workBuddy'
    ])
    expect(tabLabels).not.toContain('keys.useKeyModal.cliTabs.codexCliWs')
  })

  it('keeps both unified SDK tabs, appends GPT Image 2, and scrolls client tabs safely', () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com',
        platform: 'unified'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const clientNav = wrapper.find('nav[aria-label="Client"]')
    const tabLabels = clientNav.findAll('button').map((button) => button.text())

    expect(tabLabels).toEqual([
      'keys.useKeyModal.cliTabs.claudeCode',
      'keys.useKeyModal.cliTabs.codexCli',
      'keys.useKeyModal.cliTabs.opencode',
      'keys.useKeyModal.cliTabs.ccSwitch',
      'keys.keyTypes.anthropic keys.useKeyModal.cliTabs.anthropicPythonSdk',
      'keys.keyTypes.openai keys.useKeyModal.cliTabs.openaiPythonSdk',
      'keys.useKeyModal.cliTabs.openaiImagen2PythonSdk',
      'keys.useKeyModal.cliTabs.workBuddy'
    ])
    expect(clientNav.classes()).toEqual(
      expect.arrayContaining(['flex', 'min-w-max', 'gap-4', 'sm:gap-6'])
    )
    expect(clientNav.classes()).not.toContain('space-x-6')
    expect(clientNav.element.parentElement?.classList.contains('overflow-x-auto')).toBe(true)
  })

  it('renders official manual CC Switch provider fields without shell tabs', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1/',
        platform: 'unified'
      },
      global: { stubs: modalStubs }
    })

    const ccSwitchTab = wrapper.findAll('nav[aria-label="Client"] button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.ccSwitch')
    )
    expect(ccSwitchTab).toBeDefined()
    await ccSwitchTab!.trigger('click')
    await nextTick()

    expect(wrapper.find('nav[aria-label="Tabs"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('keys.useKeyModal.ccSwitch.description')
    expect(wrapper.text()).toContain('keys.useKeyModal.ccSwitch.note')
    expect(generatedFiles(wrapper)).toEqual([
      {
        path: 'CC Switch → Claude Code → Custom',
        content: expect.stringContaining('Endpoint: https://example.com')
      },
      {
        path: 'CC Switch → Codex → Custom',
        content: expect.stringContaining('Wire API: responses')
      }
    ])
  })

  it('renders WorkBuddy models.json with gateway-supported model ids', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'unified'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const workBuddyTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.workBuddy')
    )

    expect(workBuddyTab).toBeDefined()
    await workBuddyTab!.trigger('click')
    await nextTick()

    const filePath = wrapper.find('.linx-code-panel span')
    expect(filePath.text()).toBe('~/.workbuddy/models.json')

    const codeBlock = wrapper.find('pre code')
    expect(codeBlock.exists()).toBe(true)
    expect(wrapper.text()).toContain('keys.useKeyModal.workBuddy.description')
    expect(wrapper.text()).toContain('keys.useKeyModal.workBuddy.note')

    const parsed = JSON.parse(codeBlock.text())
    expect(parsed.availableModels).toEqual(['gpt-6.1-sol', 'claude-sonnet-5', 'claude-opus-4-8'])
    expect(parsed.models.map((model: any) => model.id)).toEqual(parsed.availableModels)
    expect(parsed.models.map((model: any) => model.name)).toEqual(parsed.availableModels)
    expect(parsed.models.every((model: any) => model.url === 'https://example.com/chat/completions')).toBe(true)
    expect(parsed.models.every((model: any) => model.apiKey === 'sk-test')).toBe(true)
    expect(parsed.models.every((model: any) => model.vendor === 'Custom')).toBe(true)
    expect(codeBlock.text()).not.toContain('Claude Sonnet 5')
    expect(codeBlock.text()).not.toContain('Claude Opus 4.8')
  })

  it('renders Anthropic Python SDK client config', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com',
        platform: 'anthropic'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const sdkTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.anthropicPythonSdk')
    )

    expect(sdkTab).toBeDefined()
    await sdkTab!.trigger('click')
    await nextTick()

    const codeBlock = wrapper.find('pre code')
    expect(codeBlock.exists()).toBe(true)
    expect(codeBlock.text()).toContain('from anthropic import Anthropic')
    expect(codeBlock.text()).toContain('client = Anthropic(')
    expect(codeBlock.text()).toContain('api_key="sk-test"')
    // IMPORTANT: base_url must NOT include /v1. The Anthropic Python SDK posts to
    // its hardcoded /v1/messages endpoint, so a /v1-suffixed base_url would
    // produce /v1/v1/messages and 404. Do not "fix" this back to /v1.
    expect(codeBlock.text()).toContain('base_url="https://example.com"')
    expect(codeBlock.text()).not.toContain('base_url="https://example.com/v1"')
  })

  it('strips trailing /v1 from Anthropic Python SDK base_url when admin set it on baseUrl', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'anthropic'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const sdkTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.anthropicPythonSdk')
    )

    expect(sdkTab).toBeDefined()
    await sdkTab!.trigger('click')
    await nextTick()

    const codeBlock = wrapper.find('pre code')
    expect(codeBlock.exists()).toBe(true)
    // Even when admin's api_base_url ends with /v1, the generated example must
    // pass a bare base_url to the Anthropic Python SDK.
    expect(codeBlock.text()).toContain('base_url="https://example.com"')
    expect(codeBlock.text()).not.toContain('base_url="https://example.com/v1"')
  })

  it('renders Python SDK guidance for SDK tabs', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'openai'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const sdkTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.openaiPythonSdk')
    )

    expect(sdkTab).toBeDefined()
    await sdkTab!.trigger('click')
    await nextTick()

    expect(wrapper.text()).toContain('keys.useKeyModal.pythonSdk.description')
    expect(wrapper.text()).toContain('keys.useKeyModal.pythonSdk.note')
    expect(wrapper.text()).not.toContain('keys.useKeyModal.openai.description')
    expect(wrapper.text()).not.toContain('keys.useKeyModal.openai.note')
  })

  it('renders OpenAI Python SDK responses config', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com',
        platform: 'openai'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const sdkTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.openaiPythonSdk')
    )

    expect(sdkTab).toBeDefined()
    await sdkTab!.trigger('click')
    await nextTick()

    const codeBlock = wrapper.find('pre code')
    expect(codeBlock.exists()).toBe(true)
    expect(codeBlock.text()).toContain('from openai import OpenAI')
    expect(codeBlock.text()).toContain('client = OpenAI(')
    expect(codeBlock.text()).toContain('api_key="sk-test"')
    expect(codeBlock.text()).toContain('base_url="https://example.com"')
    expect(codeBlock.text()).toContain('stream = client.responses.create(')
    expect(codeBlock.text()).toContain('model="gpt-6.1-sol"')
    expect(codeBlock.text()).toContain('stream=True')
    expect(codeBlock.text()).toContain('print(event.delta, end="", flush=True)')
  })

  it.each(['openai', 'unified'] as const)(
    'renders a streaming GPT Image 2 Python SDK example for %s keys',
    async (platform) => {
      const wrapper = mount(UseKeyModal, {
        props: {
          show: true,
          apiKey: 'sk-test',
          baseUrl: 'https://example.com',
          platform
        },
        global: {
          stubs: {
            BaseDialog: {
              template: '<div><slot /><slot name="footer" /></div>'
            },
            Icon: {
              template: '<span />'
            }
          }
        }
      })

      const imagenTab = wrapper.findAll('button').find((button) =>
        button.text().includes('keys.useKeyModal.cliTabs.openaiImagen2PythonSdk')
      )

      expect(imagenTab).toBeDefined()
      await imagenTab!.trigger('click')
      await nextTick()

      const codeBlock = wrapper.find('pre code')
      expect(codeBlock.exists()).toBe(true)
      expect(codeBlock.text()).toContain('from base64 import b64decode')
      expect(codeBlock.text()).toContain('from pathlib import Path')
      expect(codeBlock.text()).toContain('from openai import OpenAI')
      expect(codeBlock.text()).toContain('api_key="sk-test"')
      expect(codeBlock.text()).toContain('base_url="https://example.com"')
      expect(codeBlock.text()).toContain('stream = client.images.generate(')
      expect(codeBlock.text()).toContain('model="gpt-image-2"')
      expect(codeBlock.text()).not.toContain('model="imagen-2"')
      expect(codeBlock.text()).toContain('prompt="A fox mascot using an AI gateway"')
      expect(codeBlock.text()).toContain('stream=True')
      expect(codeBlock.text()).toContain('partial_images=2')
      expect(codeBlock.text()).toContain('event.type == "image_generation.partial_image"')
      expect(codeBlock.text()).toContain('event.type == "image_generation.completed"')
      expect(codeBlock.text()).toContain('image_b64 = getattr(event, "b64_json", None)')
      expect(codeBlock.text()).toContain('if not image_b64:\n        continue')
      expect(codeBlock.text()).toContain('Path(f"partial_{event.partial_image_index}.png")')
      expect(codeBlock.text()).toContain('Path("image.png")')
      expect(codeBlock.text()).toContain('else:\n        continue')
      expect(codeBlock.text()).toContain('output_path.write_bytes(b64decode(image_b64))')
      expect(codeBlock.text()).toContain('print(f"Wrote {output_path}")')
    }
  )

  it('labels the image SDK tab as GPT Image 2 in Chinese and English', () => {
    expect(zhDashboard.keys.useKeyModal.cliTabs.openaiImagen2PythonSdk).toBe(
      'GPT Image 2 Python SDK'
    )
    expect(enDashboard.keys.useKeyModal.cliTabs.openaiImagen2PythonSdk).toBe(
      'GPT Image 2 Python SDK'
    )
  })

  it.each([
    ['openai' as const, 'https://example.com', 'https://example.com'],
    ['openai' as const, 'https://example.com/v1/', 'https://example.com'],
    ['unified' as const, 'https://example.com/v1/', 'https://example.com']
  ])('renders a complete %s Codex config/auth contract for %s', async (platform, baseUrl, expectedBaseUrl) => {
    const wrapper = await mountCodexExample(platform, baseUrl)

    expectCodexFileContract(wrapper, expectedBaseUrl)
  })

  it('shows Codex-specific guidance when a unified key selects Codex', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com',
        platform: 'unified'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const codexTab = wrapper.findAll('nav[aria-label="Client"] button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.codexCli')
    )

    expect(codexTab).toBeDefined()
    await codexTab!.trigger('click')
    await nextTick()

    expect(wrapper.text()).toContain('keys.useKeyModal.openai.description')
    expect(wrapper.find('div.bg-blue-50 > p').text()).toBe('keys.useKeyModal.openai.note')
    expect(wrapper.text()).not.toContain('keys.useKeyModal.unified.note')

    const windowsTab = wrapper.findAll('nav[aria-label="Tabs"] button').find((button) =>
      button.text().includes('Windows')
    )
    expect(windowsTab).toBeDefined()
    await windowsTab!.trigger('click')
    await nextTick()

    expect(wrapper.find('div.bg-blue-50 > p').text()).toBe('keys.useKeyModal.openai.noteWindows')
  })

  it('documents the Codex launch environment in Chinese and English', () => {
    for (const locale of [zhDashboard, enDashboard]) {
      const docs = locale.keys.useKeyModal.openai
      expect(docs.description).toContain('config.toml')
      expect(docs.environmentHint).toContain('LINX2_API_KEY')
      expect(docs.environmentHint).toContain('env_key')
    }
  })

  it.each([
    { platform: 'openai', provider: 'linx-openai', defaultID: 'gpt-6.1-sol', otherID: 'gpt-5.4-mini' },
    { platform: 'anthropic', provider: 'linx-claude', defaultID: 'claude-sonnet-4-6', otherID: 'claude-opus-5-5' }
  ] as const)('generates the OpenCode V2 $platform picker from the current Key catalog', async ({ platform, provider, defaultID, otherID }) => {
    const manifest = { models: [
      codexModel(otherID),
      codexModel(defaultID, {
        display_name: 'Preferred model',
        input_modalities: ['text', 'image'],
        supported_reasoning_levels: [{ effort: 'high', description: 'High effort' }]
      })
    ] }
    const fetchMock = vi.fn().mockResolvedValue({ ok: true, text: async () => JSON.stringify(manifest) })
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = mount(UseKeyModal, {
      props: { show: true, apiKey: 'sk-test', baseUrl: 'https://example.com/v1', platform },
      global: { stubs: modalStubs }
    })
    await wrapper.findAll('button').find(button => button.text().includes('keys.useKeyModal.cliTabs.opencode'))!.trigger('click')
    await flushPromises()

    const config = JSON.parse(generatedFileContent(wrapper, 'opencode.json'))
    expect(config.model).toBe(`${provider}/${defaultID}`)
    expect(config.providers[provider].settings).toEqual({ baseURL: 'https://example.com/v1', apiKey: 'sk-test' })
    expect(Object.keys(config.providers[provider].models)).toEqual([otherID, defaultID])
    expect(config.providers[provider].models[defaultID].capabilities).toEqual({
      tools: true, input: ['text', 'image'], reasoning: { supported: true, effort: ['high'] }
    })
    expect(fetchMock).toHaveBeenCalledWith('https://example.com/v1/models?client_version=0.174.0', expect.objectContaining({
      headers: expect.objectContaining({ Authorization: 'Bearer sk-test' })
    }))
  })

  it('clears OpenCode configuration when changing keys and never falls back to unavailable models', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce({ ok: true, text: async () => JSON.stringify({ models: [codexModel('claude-sonnet-4-6')] }) })
      .mockResolvedValueOnce({ ok: true, text: async () => '{"models":[]}' })
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = mount(UseKeyModal, {
      props: { show: true, apiKey: 'sk-first', baseUrl: 'https://example.com', platform: 'unified' },
      global: { stubs: modalStubs }
    })
    await wrapper.findAll('button').find(button => button.text().includes('keys.useKeyModal.cliTabs.opencode'))!.trigger('click')
    await flushPromises()
    expect(generatedFileContent(wrapper, 'opencode.json')).toContain('claude-sonnet-4-6')
    await wrapper.setProps({ apiKey: 'sk-second', baseUrl: 'https://new-gateway.example.com' })
    await flushPromises()
    expect(generatedFiles(wrapper)).toEqual([])
    expect(wrapper.text()).toContain('keys.useKeyModal.opencode.modelsEmpty')
    expect(wrapper.text()).not.toContain('sk-first')
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(fetchMock).toHaveBeenLastCalledWith(
      'https://new-gateway.example.com/v1/models?client_version=0.174.0',
      expect.objectContaining({ headers: expect.objectContaining({ Authorization: 'Bearer sk-second' }) })
    )
  })

  it.each([
    ['gemini', 'gemini', 'https://example.com/v1beta'],
    ['antigravity', 'antigravity-gemini', 'https://example.com/antigravity/v1beta']
  ] as const)('keeps the required /v1beta OpenCode base for %s', async (platform, provider, expectedBaseURL) => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1/',
        platform
      },
      global: { stubs: modalStubs }
    })

    const opencodeTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.opencode')
    )
    expect(opencodeTab).toBeDefined()
    await opencodeTab!.trigger('click')
    await nextTick()

    const content = wrapper.findAll('pre code')
      .map((code) => code.text())
      .find((value) => value.includes(`"${provider}"`))
    expect(content).toBeDefined()
    expect(JSON.parse(content!).provider[provider].options.baseURL).toBe(expectedBaseURL)
  })

  it('renders Claude Fable 5 OpenCode config with adaptive thinking', async () => {
    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-test',
        baseUrl: 'https://example.com/v1',
        platform: 'antigravity'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    const opencodeTab = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.cliTabs.opencode')
    )

    expect(opencodeTab).toBeDefined()
    await opencodeTab!.trigger('click')
    await nextTick()

    const claudeConfig = wrapper.findAll('pre code')
      .map((code) => code.text())
      .find((content) => content.includes('"antigravity-claude"'))

    expect(claudeConfig).toBeDefined()
    const parsed = JSON.parse(claudeConfig!)
    expect(parsed.provider['antigravity-claude'].options.baseURL).toBe('https://example.com/antigravity')
    const models = parsed.provider['antigravity-claude'].models
    const fable = models['claude-fable-5']
    const mythos = models['claude-mythos-5']
    const fable51 = models['claude-fable-5-1']

    expect(fable51.name).toBe('Claude Fable 5.1')
    expect(fable51.limit).toEqual({ context: 1048576, output: 128000 })
    expect(fable51.options.thinking).toEqual({ type: 'adaptive' })
    expect(fable51.options.thinking).not.toHaveProperty('budgetTokens')
    expect(fable.name).toBe('Claude Fable 5')
    expect(fable.limit).toEqual({ context: 1048576, output: 128000 })
    expect(fable.options.thinking).toEqual({ type: 'adaptive' })
    expect(fable.options.thinking).not.toHaveProperty('budgetTokens')
    expect(mythos.name).toBe('Claude Mythos 5')
    expect(mythos.limit).toEqual({ context: 1048576, output: 128000 })
    expect(mythos.options.thinking).toEqual({ type: 'adaptive' })
    expect(mythos.options.thinking).not.toHaveProperty('budgetTokens')
  })

  it('derives OpenAI Codex reasoning effort from the selected catalog descriptor', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      text: async () => JSON.stringify({
        models: [
          codexModel('glm-5.3', {
            default_reasoning_level: 'none',
            supported_reasoning_levels: [{ effort: 'none', description: 'No reasoning' }]
          })
        ]
      })
    }))

    const wrapper = mount(UseKeyModal, {
      props: {
        show: true,
        apiKey: 'sk-openai-test',
        baseUrl: 'https://example.com/v1',
        platform: 'openai'
      },
      global: {
        stubs: {
          BaseDialog: {
            template: '<div><slot /><slot name="footer" /></div>'
          },
          Icon: {
            template: '<span />'
          }
        }
      }
    })

    await wrapper.get('[data-testid="codex-model-catalog-fetch"]').trigger('click')
    await flushPromises()

    const configToml = wrapper.findAll('pre code')
      .map((code) => code.text())
      .find((content) => content.includes('model_provider = "linx2ai"'))
    expect(configToml).toContain('model = "glm-5.3"')
    expect(configToml).not.toContain('model_catalog_json')
    expect(configToml).not.toContain('model_reasoning_effort')

    const downloadButton = wrapper.findAll('button').find((button) =>
      button.text().includes('keys.useKeyModal.codexModelCatalog.download')
    )
    expect(downloadButton).toBeDefined()
    await downloadButton!.trigger('click')

    expect(saveAsMock).toHaveBeenCalledTimes(1)
    expect(generatedFileContent(wrapper, 'config.toml')).toContain('model_catalog_json = "~/.codex/codex-models.json"')
    expect(saveAsMock.mock.calls[0]?.[1]).toBe('codex-models.json')
    await expect(readBlobAsText(saveAsMock.mock.calls[0]?.[0] as Blob)).resolves.toContain('glm-5.3')
  })

  it.each(['openai', 'unified'] as const)('keeps %s local catalogs optional and binds remote authentication', async (platform) => {
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = await mountCodexExample(platform, 'https://example.com/v1/')
    const mode = wrapper.get('[data-testid="codex-model-catalog-mode"]')
    expect((mode.element as HTMLSelectElement).value).toBe('file')
    for (const os of ['macOS / Linux', 'Windows']) {
      await wrapper.findAll('button').find(button => button.text().trim() === os)!.trigger('click')
      const localConfig = generatedFileContent(wrapper, 'config.toml')
      expect(localConfig).not.toContain('model_catalog_json')
      expect(localConfig).not.toContain('model_catalog_url')
      expect(localConfig).not.toContain('api_key_model_discovery')
      await mode.setValue('remote')
      const remoteConfig = generatedFileContent(wrapper, 'config.toml')
      expect(remoteConfig).toContain('model_catalog_url = "https://example.com/v1/models"')
      expect(remoteConfig).not.toContain('model_catalog_json')
      expect(remoteConfig).not.toMatch(/^model = /m)
      expect(remoteConfig).not.toMatch(/^review_model = /m)
      expect(remoteConfig).toContain('[features]\napi_key_model_discovery = true\nimage_generation = true\ngoals = true')
      expect(remoteConfig.indexOf('model_catalog_url')).toBeGreaterThan(remoteConfig.indexOf('[model_providers.linx2ai]'))
      expect(remoteConfig).toContain('env_key = "LINX2_API_KEY"')
      expect(generatedFiles(wrapper).some(({ path }) => path.endsWith('auth.json'))).toBe(false)
      expect(generatedFileContent(wrapper, os === 'Windows' ? 'PowerShell' : 'Terminal')).toContain('LINX2_API_KEY')
      await mode.setValue('file')
      expectCodexFileContract(wrapper, 'https://example.com')
    }
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it.each([1024 * 1024 - 1, 1024 * 1024, 1024 * 1024 + 1])(
    'uses file mode only when the manifest exceeds the remote byte limit (%s bytes)',
    async (responseBytes) => {
      const manifest = { models: [codexModel('gpt-6.1-sol')] }
      manifest.models[0]!.description = 'x'.repeat(responseBytes - JSON.stringify(manifest).length)
      const responseText = JSON.stringify(manifest)
      vi.stubGlobal('fetch', vi.fn().mockResolvedValue({
        ok: true,
        status: 200,
        text: async () => responseText
      }))
      const wrapper = mount(UseKeyModal, {
        props: {
          show: true,
          apiKey: 'sk-test',
          baseUrl: 'https://example.com/v1',
          platform: 'openai'
        },
        global: {
          stubs: {
            BaseDialog: { template: '<div><slot /><slot name="footer" /></div>' },
            Icon: { template: '<span />' }
          }
        }
      })

      await wrapper.get('[data-testid="codex-model-catalog-mode"]').setValue('remote')
      await wrapper.get('[data-testid="codex-model-catalog-fetch"]').trigger('click')
      await flushPromises()

      const oversized = responseBytes > 1024 * 1024
      const mode = wrapper.get('[data-testid="codex-model-catalog-mode"]')
      expect((mode.element as HTMLSelectElement).value).toBe(oversized ? 'file' : 'remote')
      expect((mode.get('option[value="remote"]').element as HTMLOptionElement).disabled).toBe(oversized)
      const config = wrapper.findAll('pre code').map((code) => code.text())
        .find((content) => content.includes('model_provider = "linx2ai"'))!
      if (oversized) {
        expect(config).not.toContain('model_catalog_json')
        expect(config).not.toContain('model_catalog_url')
        expect(wrapper.text()).toContain('keys.useKeyModal.codexModelCatalog.oversized')
        await wrapper.findAll('button').find((button) =>
          button.text().includes('keys.useKeyModal.codexModelCatalog.download')
        )!.trigger('click')
        expect(generatedFileContent(wrapper, 'config.toml')).toContain('model_catalog_json = "~/.codex/codex-models.json"')
        const downloaded = saveAsMock.mock.calls[0]?.[0] as Blob
        expect(JSON.parse(await readBlobAsText(downloaded))).toEqual(manifest)

        await wrapper.setProps({ apiKey: 'sk-new-group' })
        expect((mode.get('option[value="remote"]').element as HTMLOptionElement).disabled).toBe(false)
        expect(wrapper.text()).not.toContain('keys.useKeyModal.codexModelCatalog.oversized')
      } else {
        expect(config).toContain('model_catalog_url = "https://example.com/v1/models"')
        expect(config).not.toContain('model_catalog_json')
      }
    }
  )
})
