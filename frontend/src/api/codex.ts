import { openAIV1BaseUrl } from '@/utils/gatewayBaseUrl'

interface CodexManifestModel {
  slug: string
  display_name: string
  input_modalities?: string[]
  supported_reasoning_levels: { effort: string; description: string }[]
}

export interface CodexModelsManifestResult {
  content: string
  modelCount: number
  responseBytes: number
  models: CodexManifestModel[]
}

export function buildCodexModelsManifestUrl(
  baseUrl: string,
  clientVersion?: string
): string {
  // Downloads use the gateway's current Codex version. An explicit version
  // still selects a client-specific manifest.
  const params = new URLSearchParams(clientVersion
    ? { client_version: clientVersion }
    : { format: 'codex' })
  return `${buildCodexModelCatalogUrl(baseUrl)}?${params.toString()}`
}

export function buildCodexModelCatalogUrl(baseUrl: string): string {
  const fallback = typeof window !== 'undefined' ? window.location.origin : ''
  return `${openAIV1BaseUrl(baseUrl.trim() || fallback)}/models`
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

// Check required ModelInfo fields before we offer a file that Codex reads at startup.
function isCodexManifestModel(value: unknown): value is CodexManifestModel {
  return isRecord(value) &&
    typeof value.slug === 'string' && value.slug.trim() !== '' &&
    typeof value.display_name === 'string' && value.display_name.trim() !== '' &&
    Array.isArray(value.supported_reasoning_levels) &&
    value.supported_reasoning_levels.every((level: unknown) =>
      isRecord(level) && typeof level.effort === 'string' && typeof level.description === 'string') &&
    typeof value.shell_type === 'string' &&
    typeof value.visibility === 'string' &&
    typeof value.supported_in_api === 'boolean' &&
    Number.isInteger(value.priority) &&
    typeof value.support_verbosity === 'boolean' &&
    (typeof value.base_instructions === 'string' ||
      (isRecord(value.model_messages) && typeof value.model_messages.instructions_template === 'string')) &&
    isRecord(value.truncation_policy) &&
    typeof value.truncation_policy.mode === 'string' &&
    Number.isInteger(value.truncation_policy.limit) &&
    Array.isArray(value.experimental_supported_tools) &&
    value.experimental_supported_tools.every((tool: unknown) => typeof tool === 'string')
}

function isCodexModelsManifest(value: unknown): value is { models: CodexManifestModel[] } {
  return isRecord(value) && Array.isArray(value.models) && value.models.every(isCodexManifestModel)
}

export async function fetchCodexModelsManifest(
  baseUrl: string,
  apiKey: string,
  signal?: AbortSignal
): Promise<CodexModelsManifestResult> {
  const response = await fetch(buildCodexModelsManifestUrl(baseUrl), {
    method: 'GET',
    headers: {
      Accept: 'application/json',
      Authorization: `Bearer ${apiKey}`
    },
    cache: 'no-store',
    signal
  })

  if (!response.ok) {
    throw new Error(`Codex models request failed with status ${response.status}`)
  }

  const text = await response.text()
  const payload: unknown = JSON.parse(text)
  if (!isCodexModelsManifest(payload)) {
    throw new Error('Codex models response is not a valid manifest')
  }

  return {
    content: JSON.stringify(payload, null, 2),
    modelCount: payload.models.length,
    responseBytes: new TextEncoder().encode(text).byteLength,
    models: payload.models
  }
}
