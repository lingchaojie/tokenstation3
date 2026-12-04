export function gatewayRoot(baseUrl: string): string {
  return baseUrl.trim().replace(/\/+$/, '').replace(/\/v1$/, '').replace(/\/+$/, '')
}

export function openAIV1BaseUrl(baseUrl: string): string {
  return `${gatewayRoot(baseUrl)}/v1`
}
