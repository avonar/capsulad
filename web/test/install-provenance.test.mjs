import test from 'node:test'
import assert from 'node:assert/strict'
import {
  PROVENANCE_CONFIRMATION_CODE,
  installFailure,
  installPackage,
  installPackageFromURL,
  installOfficialApp
} from '../src/lib/apps.js'
import { session } from '../src/lib/session.js'

const DIGEST = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'

class FakeXHR {
  static last = null

  constructor() {
    this.upload = {}
    this.headers = {}
    this.status = 0
    FakeXHR.last = this
  }

  open(method, url) {
    this.method = method
    this.url = url
  }

  setRequestHeader(name, value) {
    this.headers[name] = value
  }

  send(body) {
    this.body = body
  }

  abort() {
    this.onabort?.()
  }

  respond(status, body) {
    this.status = status
    this.responseText = JSON.stringify(body)
    this.onload?.()
  }
}

test('the confirmation challenge is a typed install error, not a generic conflict', () => {
  const challenge = installFailure({
    error: 'This application is a binary executable without GitHub build attestations.',
    code: PROVENANCE_CONFIRMATION_CODE,
    app_name: 'Test Player',
    artifact_sha256: DIGEST
  }, 409)
  assert.equal(challenge.confirmationRequired, true)
  assert.equal(challenge.appName, 'Test Player')
  assert.equal(challenge.artifactSha256, DIGEST)

  const running = installFailure({ error: 'app is running' }, 409)
  assert.equal(running.confirmationRequired, false)
  assert.equal(running.artifactSha256, '')
})

test('a confirmed upload retries the same archive with the digest header', async () => {
  const previous = globalThis.XMLHttpRequest
  globalThis.XMLHttpRequest = FakeXHR
  try {
    const file = { size: 12, name: 'app.tar.gz' }
    const pending = installPackage(file, { confirmedUnattestedSha256: DIGEST })
    const xhr = FakeXHR.last
    assert.equal(xhr.headers['X-Capsulad-Confirmed-Unattested-Sha256'], DIGEST)
    assert.equal(xhr.body, file)
    assert.equal(xhr.headers['X-Capsulad-CSRF'], session.csrf)
    xhr.respond(200, {
      app_id: 'org.example.player', display_name: 'Player', version: '2.1.0'
    })
    const result = await pending
    assert.equal(result.appId, 'org.example.player')
  } finally {
    globalThis.XMLHttpRequest = previous
  }
})

test('a first upload carries no consent header', async () => {
  const previous = globalThis.XMLHttpRequest
  globalThis.XMLHttpRequest = FakeXHR
  try {
    const pending = installPackage({ size: 4 })
    const xhr = FakeXHR.last
    assert.equal(xhr.headers['X-Capsulad-Confirmed-Unattested-Sha256'], undefined)
    xhr.respond(409, {
      error: 'attestations missing',
      code: PROVENANCE_CONFIRMATION_CODE,
      app_name: 'Test Player',
      artifact_sha256: DIGEST
    })
    await assert.rejects(pending, (err) => err.confirmationRequired && err.artifactSha256 === DIGEST)
  } finally {
    globalThis.XMLHttpRequest = previous
  }
})

test('URL and catalog retries send the digest in the JSON body', async () => {
  const previous = globalThis.fetch
  const requests = []
  globalThis.fetch = async (url, options) => {
    requests.push({ url, options, body: JSON.parse(options.body) })
    return { ok: true, status: 200, json: async () => ({
      app_id: 'org.example.player', display_name: 'Player', version: '2.1.0'
    }) }
  }
  try {
    await installPackageFromURL('https://example.test/app.tar.gz', {
      confirmedUnattestedSha256: DIGEST
    })
    await installOfficialApp('org.example.player', '2.1.0', 'token', {
      confirmedUnattestedSha256: DIGEST
    })
    assert.equal(requests[0].body.confirmed_unattested_sha256, DIGEST)
    assert.equal(requests[1].body.confirmed_unattested_sha256, DIGEST)
  } finally {
    globalThis.fetch = previous
  }
})
