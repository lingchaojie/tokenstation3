import { ref, shallowRef, watch } from 'vue'
import { fetchOpenCodeGatewayCatalog, type OpenCodeGatewayModel } from '@/api/openCodeCatalog'

interface OpenCodeCatalogRequest {
  baseUrl: string
  apiKey: string
}

export function useOpenCodeCatalog(request: () => OpenCodeCatalogRequest | null) {
  const status = ref<'idle' | 'loading' | 'ready' | 'error'>('idle')
  const models = shallowRef<OpenCodeGatewayModel[]>([])
  const attempt = ref(0)

  watch([request, attempt], ([current], _, onCleanup) => {
    models.value = []
    if (!current) {
      status.value = 'idle'
      return
    }

    const controller = new AbortController()
    onCleanup(() => controller.abort())
    status.value = 'loading'
    const { baseUrl, apiKey } = current
    void fetchOpenCodeGatewayCatalog(baseUrl, apiKey, controller.signal)
      .then((available) => {
        if (controller.signal.aborted) return
        models.value = available
        status.value = 'ready'
      })
      .catch(() => {
        if (!controller.signal.aborted) status.value = 'error'
      })
  }, { immediate: true })

  return { status, models, retry: () => { attempt.value++ } }
}
