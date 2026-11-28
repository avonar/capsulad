import { jsonHeaders } from './session.js'
import { t } from './i18n.js'

// Requests are bounded and can also be cancelled when the settings card unmounts.
async function request(path, { method = 'GET', body, signal, timeout = 15000 } = {}) {
  const controller = new AbortController()
  const abort = () => controller.abort()
  if (signal?.aborted) abort()
  else signal?.addEventListener('abort', abort, { once: true })
  const timer = setTimeout(abort, timeout)
  try {
    const response = await fetch(path, {
      method,
      credentials: 'same-origin',
      headers: method === 'POST' ? jsonHeaders() : { Accept: 'application/json' },
      body: body ? JSON.stringify(body) : undefined,
      signal: controller.signal
    })
    const data = await response.json().catch(() => ({}))
    if (!response.ok) throw new Error(data.error || t('errors.requestFailed', { status: response.status }))
    return data
  } finally {
    clearTimeout(timer)
    signal?.removeEventListener('abort', abort)
  }
}

export function checkCoreUpdate(signal) {
  return request('/api/update/check', { signal, timeout: 40000 })
}

export function coreUpdateStatus(signal) {
  return request('/api/update/status', { signal })
}

export function applyCoreUpdate(version, signal) {
  return request('/api/update/apply', { method: 'POST', body: { version, confirm: true }, signal })
}
