import { describe, expect, it } from 'vitest'

import { BEGINNER_GUIDE_STEP_ORDER } from '@/api/beginnerGuide'
import enLocale from '@/i18n/locales/en/gettingStarted'
import zhLocale from '@/i18n/locales/zh/gettingStarted'
import {
  GUIDE_CLIENT_IDS,
  GUIDE_OS_IDS,
  GUIDE_STEP_IDS,
  GUIDE_VARIANTS
} from '../curriculum'

const APPROVED_STEP_IDS = [
  'understand',
  'choose',
  'terminal',
  'install',
  'api_key',
  'configure',
  'first_run',
  'troubleshoot'
] as const

const REQUIRED_LOCALE_PATHS = [
  'gettingStarted.title',
  'gettingStarted.discovery.navLabel',
  'gettingStarted.discovery.eyebrow',
  'gettingStarted.discovery.title',
  'gettingStarted.discovery.description',
  'gettingStarted.discovery.homeCta',
  'gettingStarted.discovery.stages.choose',
  'gettingStarted.discovery.stages.install',
  'gettingStarted.discovery.stages.connect',
  'gettingStarted.discovery.stages.firstTask',
  'gettingStarted.dashboard.quickActionTitle',
  'gettingStarted.dashboard.quickActionDescription',
  'gettingStarted.dashboard.sidebarLabel',
  'gettingStarted.welcome.title',
  'gettingStarted.welcome.description',
  'gettingStarted.welcome.start',
  'gettingStarted.welcome.closeLabel',
  'gettingStarted.chrome.guideLabel',
  'gettingStarted.chrome.clientSelector',
  'gettingStarted.chrome.osSelector',
  'gettingStarted.chrome.progress',
  'gettingStarted.chrome.back',
  'gettingStarted.chrome.next',
  'gettingStarted.chrome.copy',
  'gettingStarted.chrome.copied',
  'gettingStarted.chrome.copyFailed',
  'gettingStarted.chrome.manualCopy',
  'gettingStarted.chrome.mobileStepMenu',
  'gettingStarted.chrome.openStepMenu',
  'gettingStarted.chrome.closeStepMenu',
  'gettingStarted.clients.claude_code',
  'gettingStarted.clients.codex',
  'gettingStarted.clients.opencode',
  'gettingStarted.clients.cc_switch',
  'gettingStarted.operatingSystems.macos',
  'gettingStarted.operatingSystems.windows',
  'gettingStarted.operatingSystems.linux',
  'gettingStarted.steps.understand.title',
  'gettingStarted.steps.understand.description',
  'gettingStarted.steps.choose.title',
  'gettingStarted.steps.choose.description',
  'gettingStarted.steps.terminal.title',
  'gettingStarted.steps.terminal.description',
  'gettingStarted.steps.install.title',
  'gettingStarted.steps.install.description',
  'gettingStarted.steps.api_key.title',
  'gettingStarted.steps.api_key.description',
  'gettingStarted.steps.configure.title',
  'gettingStarted.steps.configure.description',
  'gettingStarted.steps.first_run.title',
  'gettingStarted.steps.first_run.description',
  'gettingStarted.steps.troubleshoot.title',
  'gettingStarted.steps.troubleshoot.description',
  'gettingStarted.definitions.model.title',
  'gettingStarted.definitions.model.description',
  'gettingStarted.definitions.agent.title',
  'gettingStarted.definitions.agent.description',
  'gettingStarted.definitions.terminal.title',
  'gettingStarted.definitions.terminal.description',
  'gettingStarted.definitions.gateway.title',
  'gettingStarted.definitions.gateway.description',
  'gettingStarted.definitions.apiKey.title',
  'gettingStarted.definitions.apiKey.description',
  'gettingStarted.terminal.macos.appName',
  'gettingStarted.terminal.macos.openInstructions',
  'gettingStarted.terminal.windows.appName',
  'gettingStarted.terminal.windows.openInstructions',
  'gettingStarted.terminal.linux.appName',
  'gettingStarted.terminal.linux.openInstructions',
  'gettingStarted.terminal.pasteAndRun',
  'gettingStarted.terminal.normalOutput',
  'gettingStarted.installation.explanation',
  'gettingStarted.installation.npmRequired',
  'gettingStarted.installation.expectedResult',
  'gettingStarted.installation.restartShell',
  'gettingStarted.installation.downloadDesktop',
  'gettingStarted.installation.cliFallback',
  'gettingStarted.installation.desktopCLI',
  'gettingStarted.installation.desktopGateway',
  'gettingStarted.installation.migrateOpenCode',
  'gettingStarted.installation.officialSource',
  'gettingStarted.apiKey.anonymousTitle',
  'gettingStarted.apiKey.anonymousDescription',
  'gettingStarted.apiKey.login',
  'gettingStarted.apiKey.register',
  'gettingStarted.apiKey.loading',
  'gettingStarted.apiKey.existingTitle',
  'gettingStarted.apiKey.emptyTitle',
  'gettingStarted.apiKey.emptyDescription',
  'gettingStarted.apiKey.create',
  'gettingStarted.apiKey.inactive',
  'gettingStarted.apiKey.incompatible',
  'gettingStarted.apiKey.secretWarning',
  'gettingStarted.configuration.mergeWarning',
  'gettingStarted.configuration.restartInstruction',
  'gettingStarted.configuration.reselectAfterRefresh',
  'gettingStarted.firstRun.promptLabel',
  'gettingStarted.firstRun.prompt',
  'gettingStarted.firstRun.restartInstruction',
  'gettingStarted.firstRun.expectedResult',
  'gettingStarted.firstRun.confirmSuccess',
  'gettingStarted.troubleshooting.version',
  'gettingStarted.troubleshooting.filePath',
  'gettingStarted.troubleshooting.baseUrl',
  'gettingStarted.troubleshooting.restart',
  'gettingStarted.troubleshooting.authentication',
  'gettingStarted.troubleshooting.connection',
  'gettingStarted.troubleshooting.shell',
  'gettingStarted.troubleshooting.permissions',
  'gettingStarted.troubleshooting.officialSource',
  'gettingStarted.troubleshooting.retry',
  'gettingStarted.troubleshooting.retryLoading',
  'gettingStarted.completion.title',
  'gettingStarted.completion.description',
  'gettingStarted.completion.dashboard',
  'gettingStarted.completion.keys',
  'gettingStarted.completion.usage',
  'gettingStarted.warnings.progressUnavailable',
  'gettingStarted.warnings.progressSaveFailed',
  'gettingStarted.warnings.promptSaveFailed',
  'gettingStarted.warnings.networkAccess'
] as const

function recursiveLeafPaths(value: unknown, prefix = ''): string[] {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    return [prefix]
  }

  return Object.entries(value).flatMap(([key, child]) =>
    recursiveLeafPaths(child, prefix ? `${prefix}.${key}` : key)
  )
}

function recursiveStringValues(value: unknown): string[] {
  if (typeof value === 'string') {
    return [value]
  }
  if (Array.isArray(value)) {
    return value.flatMap(recursiveStringValues)
  }
  if (typeof value === 'object' && value !== null) {
    return Object.values(value).flatMap(recursiveStringValues)
  }
  return []
}

function containsCaseSensitiveAsciiToken(value: string, token: string): boolean {
  const escapedToken = token.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  return new RegExp(`(?:^|[^A-Za-z0-9_])${escapedToken}(?=$|[^A-Za-z0-9_])`).test(value)
}

describe('beginner guide curriculum contract', () => {
  it('reuses the canonical approved eight-step order', () => {
    expect(GUIDE_STEP_IDS).toBe(BEGINNER_GUIDE_STEP_ORDER)
    expect(GUIDE_STEP_IDS).toEqual(APPROVED_STEP_IDS)
  })

  it('supports the four requested clients on macOS, Windows, and Linux', () => {
    expect(GUIDE_CLIENT_IDS).toEqual(['claude_code', 'codex', 'opencode', 'cc_switch'])
    expect(GUIDE_OS_IDS).toEqual(['macos', 'windows', 'linux'])
    expect(GUIDE_VARIANTS).toHaveLength(12)
    expect(GUIDE_VARIANTS.map(({ client, os }) => `${client}:${os}`)).toEqual([
      'claude_code:macos',
      'claude_code:windows',
      'claude_code:linux',
      'codex:macos',
      'codex:windows',
      'codex:linux',
      'opencode:macos',
      'opencode:windows',
      'opencode:linux',
      'cc_switch:macos',
      'cc_switch:windows',
      'cc_switch:linux'
    ])
  })

  it('maps every client and OS to the exact official install action', () => {
    const installations = Object.fromEntries(
      GUIDE_VARIANTS.map(({ client, os, installCommand, desktopDownloadUrl }) => [
        `${client}:${os}`,
        {
          command: installCommand,
          desktopDownloadUrl: desktopDownloadUrl ?? null
        }
      ])
    )

    expect(installations).toEqual({
      'claude_code:macos': {
        command: 'curl -fsSL https://claude.ai/install.sh | bash',
        desktopDownloadUrl: null
      },
      'claude_code:windows': {
        command: 'irm https://claude.ai/install.ps1 | iex',
        desktopDownloadUrl:
          'https://claude.ai/api/desktop/win32/x64/setup/latest/redirect?utm_source=claude_code&utm_medium=docs'
      },
      'claude_code:linux': {
        command: 'curl -fsSL https://claude.ai/install.sh | bash',
        desktopDownloadUrl: null
      },
      'codex:macos': {
        command: 'curl -fsSL https://chatgpt.com/codex/install.sh | sh',
        desktopDownloadUrl: null
      },
      'codex:windows': {
        command: 'powershell -ExecutionPolicy ByPass -c "irm https://chatgpt.com/codex/install.ps1 | iex"',
        desktopDownloadUrl:
          'https://get.microsoft.com/installer/download/9PLM9XGG6VKS?cid=website_cta_psi'
      },
      'codex:linux': {
        command: 'curl -fsSL https://chatgpt.com/codex/install.sh | sh',
        desktopDownloadUrl: null
      },
      'opencode:macos': {
        command: 'curl -fsSL https://opencode.ai/v2/install | bash',
        desktopDownloadUrl: 'https://opencode.ai/product'
      },
      'opencode:windows': {
        command: 'npm install -g @opencode/cli',
        desktopDownloadUrl: 'https://opencode.ai/product'
      },
      'opencode:linux': {
        command: 'curl -fsSL https://opencode.ai/v2/install | bash',
        desktopDownloadUrl: 'https://opencode.ai/product'
      },
      'cc_switch:macos': {
        command: 'brew install --cask cc-switch',
        desktopDownloadUrl: 'https://github.com/farion1231/cc-switch/releases/latest'
      },
      'cc_switch:windows': {
        command: undefined,
        desktopDownloadUrl: 'https://github.com/farion1231/cc-switch/releases/latest'
      },
      'cc_switch:linux': {
        command: undefined,
        desktopDownloadUrl: 'https://github.com/farion1231/cc-switch/releases/latest'
      }
    })
  })

  it('records exact verification, launch, diagnostics, shell, and official-source metadata', () => {
    for (const variant of GUIDE_VARIANTS) {
      expect(variant.verifiedAt).toBe('2026-12-04')
      expect(variant.officialSourceUrl).toMatch(/^https:\/\//)
      expect(variant.shell).toBe(variant.os === 'windows' ? 'powershell' : 'terminal')

      if (variant.client === 'claude_code') {
        expect(variant.verifyCommand).toBe('claude --version')
        expect(variant.launchCommand).toBe('claude')
        expect(variant.diagnosticCommands).toEqual(['claude doctor'])
        expect(variant.officialSourceUrl).toBe(
          'https://code.claude.com/docs/en/installation'
        )
      } else if (variant.client === 'codex') {
        expect(variant.verifyCommand).toBe('codex --version')
        expect(variant.launchCommand).toBe('codex')
        expect(variant.diagnosticCommands).toEqual(['codex login status', 'codex doctor'])
        expect(variant.officialSourceUrl).toBe(
          'https://learn.chatgpt.com/docs/codex/cli'
        )
      } else if (variant.client === 'opencode') {
        expect(variant.verifyCommand).toBe('opencode --version')
        expect(variant.launchCommand).toBe('opencode')
        expect(variant.diagnosticCommands).toEqual(['opencode auth list', 'opencode models'])
        expect(variant.officialSourceUrl).toBe('https://opencode.ai/docs')
      } else {
        expect(variant.verifyCommand).toBeUndefined()
        expect(variant.launchCommand).toBeUndefined()
        expect(variant.diagnosticCommands).toEqual([])
        expect(variant.officialSourceUrl).toBe(
          'https://github.com/farion1231/cc-switch#download--installation'
        )
      }
    }
  })

  it('contains no unsupported or future-client curriculum text', () => {
    const serialized = JSON.stringify({
      clients: GUIDE_CLIENT_IDS,
      variants: GUIDE_VARIANTS,
      enLocale,
      zhLocale
    }).toLowerCase()

    for (const forbidden of ['workbuddy', 'gemini cli', 'coming soon']) {
      expect(serialized).not.toContain(forbidden)
    }
  })
})

describe('beginner guide locales', () => {
  it('advertises all four supported clients from the dashboard entry point', () => {
    for (const locale of [enLocale, zhLocale]) {
      expect(locale.gettingStarted.dashboard.quickActionDescription).toContain('OpenCode')
      expect(locale.gettingStarted.dashboard.quickActionDescription).toContain('CC Switch')
    }
  })

  it('keeps the English and Chinese recursive key sets identical and complete', () => {
    const enPaths = recursiveLeafPaths(enLocale).sort()
    const zhPaths = recursiveLeafPaths(zhLocale).sort()

    expect(enPaths).toEqual(zhPaths)
    expect(enPaths).toEqual([...REQUIRED_LOCALE_PATHS].sort())
  })

  it('uses case-sensitive ASCII token boundaries for short launch commands', () => {
    expect(containsCaseSensitiveAsciiToken('Run codex now.', 'codex')).toBe(true)
    expect(containsCaseSensitiveAsciiToken('Run Codex now.', 'codex')).toBe(false)
    expect(containsCaseSensitiveAsciiToken('A microcodexical example.', 'codex')).toBe(false)
    expect(containsCaseSensitiveAsciiToken('Use claude_helper.', 'claude')).toBe(false)
    expect(containsCaseSensitiveAsciiToken('Launch (claude).', 'claude')).toBe(true)
  })

  it('keeps every structured command and official source out of translated string values', () => {
    const localeValues = [enLocale, zhLocale].flatMap(recursiveStringValues)
    const commandValues = [
      ...new Set(
        GUIDE_VARIANTS.flatMap((variant) => [
          ...(variant.installCommand ? [variant.installCommand] : []),
          ...(variant.cliFallbackCommand ? [variant.cliFallbackCommand] : []),
          ...(variant.verifyCommand ? [variant.verifyCommand] : []),
          ...(variant.launchCommand ? [variant.launchCommand] : []),
          ...variant.diagnosticCommands
        ])
      )
    ]
    const officialSourceUrls = [
      ...new Set(GUIDE_VARIANTS.flatMap((variant) => [
        variant.officialSourceUrl,
        ...(variant.desktopGatewayUrl ? [variant.desktopGatewayUrl] : []),
        ...(variant.migrationGuideUrl ? [variant.migrationGuideUrl] : [])
      ]))
    ]
    const launchCommands = [
      ...new Set(GUIDE_VARIANTS.flatMap(({ launchCommand }) => launchCommand ? [launchCommand] : []))
    ]

    for (const structuredValue of [...commandValues, ...officialSourceUrls]) {
      expect(
        localeValues,
        `structured value must not be an entire translated string: ${structuredValue}`
      ).not.toContain(structuredValue)
    }

    const distinctiveStructuredValues = [
      ...commandValues.filter((command) => /\s|\|/.test(command)),
      ...officialSourceUrls
    ]
    for (const localeValue of localeValues) {
      for (const structuredValue of distinctiveStructuredValues) {
        expect(
          localeValue,
          `translated prose must not embed structured value: ${structuredValue}`
        ).not.toContain(structuredValue)
      }
      for (const launchCommand of launchCommands) {
        expect(
          containsCaseSensitiveAsciiToken(localeValue, launchCommand),
          `translated prose must not contain launch-command token: ${launchCommand}`
        ).toBe(false)
      }
    }
  })

  it('keeps source metadata field names and markup out of translated prose', () => {
    for (const locale of [enLocale, zhLocale]) {
      const serialized = JSON.stringify(locale)
      expect(serialized).not.toContain('verifiedAt')
      expect(serialized).not.toContain('officialSourceUrl')
      expect(serialized).not.toMatch(/<\/?[a-z][^>]*>/i)
    }
  })
})
