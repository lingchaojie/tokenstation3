import {
  BEGINNER_GUIDE_STEP_ORDER,
  type BeginnerGuideClient,
  type BeginnerGuideOS
} from '@/api/beginnerGuide'

export interface GuideVariant {
  client: BeginnerGuideClient
  os: BeginnerGuideOS
  shell: 'terminal' | 'powershell'
  installCommand?: string
  installRequiresNode?: boolean
  cliFallbackCommand?: string
  desktopDownloadUrl?: string
  desktopGatewayUrl?: string
  migrationGuideUrl?: string
  verifyCommand?: string
  launchCommand?: string
  diagnosticCommands: string[]
  officialSourceUrl: string
  verifiedAt: `${number}-${number}-${number}`
}

export const GUIDE_STEP_IDS = BEGINNER_GUIDE_STEP_ORDER

const verifiedAt = '2026-12-04'
const openCodeDesktopUrl = 'https://opencode.ai/product'
const openCodeMigrationUrl = 'https://opencode.ai/docs/migrate-v1/'

export const GUIDE_VARIANTS: GuideVariant[] = [
  {
    client: 'claude_code',
    os: 'macos',
    shell: 'terminal',
    installCommand: 'curl -fsSL https://claude.ai/install.sh | bash',
    verifyCommand: 'claude --version',
    launchCommand: 'claude',
    diagnosticCommands: ['claude doctor'],
    officialSourceUrl: 'https://code.claude.com/docs/en/installation',
    verifiedAt
  },
  {
    client: 'claude_code',
    os: 'windows',
    shell: 'powershell',
    installCommand: 'irm https://claude.ai/install.ps1 | iex',
    desktopDownloadUrl:
      'https://claude.ai/api/desktop/win32/x64/setup/latest/redirect?utm_source=claude_code&utm_medium=docs',
    desktopGatewayUrl: 'https://code.claude.com/docs/en/llm-gateway-connect#desktop-app',
    verifyCommand: 'claude --version',
    launchCommand: 'claude',
    diagnosticCommands: ['claude doctor'],
    officialSourceUrl: 'https://code.claude.com/docs/en/installation',
    verifiedAt
  },
  {
    client: 'claude_code',
    os: 'linux',
    shell: 'terminal',
    installCommand: 'curl -fsSL https://claude.ai/install.sh | bash',
    verifyCommand: 'claude --version',
    launchCommand: 'claude',
    diagnosticCommands: ['claude doctor'],
    officialSourceUrl: 'https://code.claude.com/docs/en/installation',
    verifiedAt
  },
  {
    client: 'codex',
    os: 'macos',
    shell: 'terminal',
    installCommand: 'curl -fsSL https://chatgpt.com/codex/install.sh | sh',
    verifyCommand: 'codex --version',
    launchCommand: 'codex',
    diagnosticCommands: ['codex login status', 'codex doctor'],
    officialSourceUrl: 'https://learn.chatgpt.com/docs/codex/cli',
    verifiedAt
  },
  {
    client: 'codex',
    os: 'windows',
    shell: 'powershell',
    installCommand: 'powershell -ExecutionPolicy ByPass -c "irm https://chatgpt.com/codex/install.ps1 | iex"',
    cliFallbackCommand: 'npm install -g @openai/codex',
    desktopDownloadUrl:
      'https://get.microsoft.com/installer/download/9PLM9XGG6VKS?cid=website_cta_psi',
    verifyCommand: 'codex --version',
    launchCommand: 'codex',
    diagnosticCommands: ['codex login status', 'codex doctor'],
    officialSourceUrl: 'https://learn.chatgpt.com/docs/codex/cli',
    verifiedAt
  },
  {
    client: 'codex',
    os: 'linux',
    shell: 'terminal',
    installCommand: 'curl -fsSL https://chatgpt.com/codex/install.sh | sh',
    verifyCommand: 'codex --version',
    launchCommand: 'codex',
    diagnosticCommands: ['codex login status', 'codex doctor'],
    officialSourceUrl: 'https://learn.chatgpt.com/docs/codex/cli',
    verifiedAt
  },
  {
    client: 'opencode',
    os: 'macos',
    shell: 'terminal',
    installCommand: 'curl -fsSL https://opencode.ai/v2/install | bash',
    desktopDownloadUrl: openCodeDesktopUrl,
    migrationGuideUrl: openCodeMigrationUrl,
    verifyCommand: 'opencode --version',
    launchCommand: 'opencode',
    diagnosticCommands: ['opencode auth list', 'opencode models'],
    officialSourceUrl: 'https://opencode.ai/docs',
    verifiedAt
  },
  {
    client: 'opencode',
    os: 'windows',
    shell: 'powershell',
    installCommand: 'npm install -g @opencode/cli',
    installRequiresNode: true,
    desktopDownloadUrl: openCodeDesktopUrl,
    migrationGuideUrl: openCodeMigrationUrl,
    verifyCommand: 'opencode --version',
    launchCommand: 'opencode',
    diagnosticCommands: ['opencode auth list', 'opencode models'],
    officialSourceUrl: 'https://opencode.ai/docs',
    verifiedAt
  },
  {
    client: 'opencode',
    os: 'linux',
    shell: 'terminal',
    installCommand: 'curl -fsSL https://opencode.ai/v2/install | bash',
    desktopDownloadUrl: openCodeDesktopUrl,
    migrationGuideUrl: openCodeMigrationUrl,
    verifyCommand: 'opencode --version',
    launchCommand: 'opencode',
    diagnosticCommands: ['opencode auth list', 'opencode models'],
    officialSourceUrl: 'https://opencode.ai/docs',
    verifiedAt
  },
  {
    client: 'cc_switch',
    os: 'macos',
    shell: 'terminal',
    installCommand: 'brew install --cask cc-switch',
    desktopDownloadUrl: 'https://github.com/farion1231/cc-switch/releases/latest',
    diagnosticCommands: [],
    officialSourceUrl: 'https://github.com/farion1231/cc-switch#download--installation',
    verifiedAt
  },
  {
    client: 'cc_switch',
    os: 'windows',
    shell: 'powershell',
    desktopDownloadUrl: 'https://github.com/farion1231/cc-switch/releases/latest',
    diagnosticCommands: [],
    officialSourceUrl: 'https://github.com/farion1231/cc-switch#download--installation',
    verifiedAt
  },
  {
    client: 'cc_switch',
    os: 'linux',
    shell: 'terminal',
    desktopDownloadUrl: 'https://github.com/farion1231/cc-switch/releases/latest',
    diagnosticCommands: [],
    officialSourceUrl: 'https://github.com/farion1231/cc-switch#download--installation',
    verifiedAt
  }
]

export const GUIDE_CLIENT_IDS: BeginnerGuideClient[] = [
  ...new Set(GUIDE_VARIANTS.map(({ client }) => client))
]

export const GUIDE_OS_IDS: BeginnerGuideOS[] = [
  ...new Set(GUIDE_VARIANTS.map(({ os }) => os))
]
