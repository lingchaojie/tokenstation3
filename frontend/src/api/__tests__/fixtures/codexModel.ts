export function codexModel(slug: string, overrides: Record<string, unknown> = {}) {
  return {
    slug,
    display_name: slug,
    description: '',
    supported_reasoning_levels: [],
    shell_type: 'shell_command',
    visibility: 'list',
    supported_in_api: true,
    priority: 0,
    support_verbosity: false,
    base_instructions: 'You are a coding assistant.',
    truncation_policy: { mode: 'tokens', limit: 10000 },
    experimental_supported_tools: [],
    ...overrides
  }
}
