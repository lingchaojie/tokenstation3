import type { GroupPlatform } from '@/types'
import { fetchCodexModelsManifest } from './codex'

export interface OpenCodeGatewayModel {
  id: string
  name?: string
  input?: string[]
  reasoningEfforts?: string[]
}

export function usesOpenCodeGatewayCatalog(platform: GroupPlatform | 'unified'): boolean {
  return platform !== 'gemini' && platform !== 'antigravity' && platform !== 'grok'
}

export async function fetchOpenCodeGatewayCatalog(
  baseUrl: string,
  apiKey: string,
  signal: AbortSignal
): Promise<OpenCodeGatewayModel[]> {
  // The Responses catalog filters media and keeps automatic Keys' model routes.
  // Its metadata also carries the reasoning and image options for coding clients.
  const { models } = await fetchCodexModelsManifest(baseUrl, apiKey, signal)
  return models.map(({ slug, display_name, input_modalities, supported_reasoning_levels }) => ({
    id: slug,
    name: display_name,
    input: input_modalities,
    reasoningEfforts: supported_reasoning_levels.map(({ effort }) => effort)
  }))
}
