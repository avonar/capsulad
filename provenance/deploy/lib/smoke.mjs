import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  NONCE_HEADER,
  SIGNATURE_HEADER,
  loadPublicKey,
  newNonce,
  verifyResponseSignature,
} from '../../signing.mjs';

export const POSITIVE_FIXTURE_SHA256 =
  'b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a';
export const NEGATIVE_FIXTURE_SHA256 = '0'.repeat(64);

const PIN_PATH = join(
  dirname(fileURLToPath(import.meta.url)),
  '..',
  '..',
  '..',
  'internal',
  'provenance',
  'response-signing.pub.pem',
);

const JSON_HEADERS = { 'content-type': 'application/json' };

export function loadPinnedPublicKey() {
  return loadPublicKey(readFileSync(PIN_PATH, 'utf8'));
}

export function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function fetchJson(url, { method = 'GET', body, timeoutMs = 20_000, nonce = false } = {}) {
  const requestNonce = nonce ? newNonce() : null;
  const headers = { accept: 'application/json', ...JSON_HEADERS };
  if (requestNonce) headers[NONCE_HEADER] = requestNonce;
  const init = {
    method,
    redirect: 'follow',
    headers,
    signal: AbortSignal.timeout(timeoutMs),
  };
  if (body !== undefined) init.body = JSON.stringify(body);
  let response;
  try {
    response = await fetch(url, init);
  } catch (error) {
    return {
      status: 0,
      networkError: String(error?.message ?? error),
      text: '',
      json: null,
      bytes: null,
      signature: null,
      nonce: requestNonce,
    };
  }
  const bytes = Buffer.from(await response.arrayBuffer());
  const text = bytes.toString('utf8');
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {
    json = null;
  }
  return {
    status: response.status,
    finalUrl: response.url,
    contentType: response.headers.get('content-type'),
    signature: response.headers.get(SIGNATURE_HEADER),
    nonce: requestNonce,
    text,
    json,
    bytes,
  };
}

async function withRetry(label, operation, { attempts = 6, delayMs = 5_000 } = {}) {
  let last;
  for (let attempt = 1; attempt <= attempts; attempt += 1) {
    last = await operation();
    if (last.status !== 0 && last.status !== 502 && last.status !== 503 && last.status !== 504) {
      return last;
    }
    if (attempt < attempts) await sleep(delayMs);
  }
  return { ...last, label };
}

function assert(condition, message) {
  if (!condition) throw new Error(message);
}

function hostOf(url) {
  return new URL(url).host;
}

// Every response used by a deployment decision must carry a valid signature
// over the exact transmitted bytes. A missing or malformed signature is
// treated like any other unavailable transport: the smoke fails.
function assertSigned(label, response, publicKey) {
  assert(response.signature,
    `${label} is missing ${SIGNATURE_HEADER}`);
  assert(verifyResponseSignature(publicKey, response.bytes, response.signature),
    `${label} ${SIGNATURE_HEADER} is not valid for the exact response body`);
  if (response.nonce !== null) {
    assert(response.json && response.json.nonce === response.nonce,
      `${label} did not echo the request nonce`);
  }
}

export async function runChecks({
  baseUrl,
  expected,
  fixtureSha256 = POSITIVE_FIXTURE_SHA256,
  retry = { attempts: 6, delayMs: 5_000 },
  live = true,
  publicKey,
}) {
  const verifierKey = publicKey === undefined
    ? loadPinnedPublicKey()
    : loadPublicKey(publicKey);
  const base = baseUrl.replace(/\/+$/, '');
  const checks = [];
  const record = (name, detail) => checks.push({ name, ok: true, detail });

  const metadata = await withRetry('deployment metadata', () =>
    fetchJson(`${base}/api/v1/deployment`), retry);
  assert(metadata.status === 200, `deployment metadata returned HTTP ${metadata.status}`);
  assert(metadata.json && typeof metadata.json === 'object', 'deployment metadata is not JSON');
  assertSigned('deployment metadata', metadata, verifierKey);
  assert(metadata.json.nonce === undefined, 'deployment metadata must not carry a nonce');
  const meta = metadata.json;
  assert(meta.schema === 1, 'deployment metadata schema is not 1');
  assert(meta.service === 'capsulad-provenance', 'deployment service name mismatch');
  assert(meta.canonical_url === expected.canonicalUrl,
    `deployment canonical_url ${meta.canonical_url} != ${expected.canonicalUrl}`);
  assert(meta.source?.commit_sha === expected.commitSha,
    `deployment commit ${meta.source?.commit_sha} != ${expected.commitSha}`);
  assert(meta.build?.code_sha256 === expected.codeSha256,
    `deployment code digest ${meta.build?.code_sha256} != ${expected.codeSha256}`);
  assert(typeof expected.claimSha256 === 'string' && /^[0-9a-f]{64}$/.test(expected.claimSha256),
    'expected claim digest is required');
  assert(meta.build?.claim_sha256 === expected.claimSha256,
    `deployment claim digest ${meta.build?.claim_sha256} != ${expected.claimSha256}`);
  if (expected.deploymentId && meta.deployment?.id) {
    assert(meta.deployment.id === expected.deploymentId,
      `deployment id ${meta.deployment.id} != ${expected.deploymentId}`);
  }
  if (expected.deploymentUrl && meta.deployment?.url) {
    assert(hostOf(meta.deployment.url) === hostOf(expected.deploymentUrl),
      `deployment host ${hostOf(meta.deployment.url)} != ${hostOf(expected.deploymentUrl)}`);
  }
  assert(meta.trust?.runtime_attestation === false,
    'deployment metadata must not claim runtime attestation');
  assert(Array.isArray(meta.trust?.does_not_attest) && meta.trust.does_not_attest.length > 0,
    'deployment metadata must state what it does not attest');
  assert(meta.evidence?.archive_url?.startsWith(
    `https://github.com/${meta.source?.repository}/releases/download/${meta.build?.release_tag}/`,
  ), 'evidence archive URL is not derived from repository and release tag');
  const expectedHost = hostOf(base);
  assert(meta.deployment?.observed_host === expectedHost,
    `observed_host ${meta.deployment?.observed_host} != ${expectedHost}`);
  assert(metadata.finalUrl === `${base}/api/v1/deployment`,
    `unexpected redirect to ${metadata.finalUrl}`);
  record('deployment metadata signature verified', {
    commit_sha: meta.source?.commit_sha,
    code_sha256: meta.build?.code_sha256,
    claim_sha256: meta.build?.claim_sha256,
    deployment_id: meta.deployment?.id ?? null,
    observed_host: meta.deployment?.observed_host,
    signature: SIGNATURE_HEADER,
  });

  const invalid = await fetchJson(`${base}/api/v1/verify`, {
    method: 'POST',
    body: {},
    nonce: true,
  });
  assert(invalid.status === 400, `empty verify request returned HTTP ${invalid.status}`);
  assert(invalid.json && typeof invalid.json === 'object', '400 response is not JSON');
  assertSigned('invalid request response', invalid, verifierKey);
  record('invalid request rejected', { status: invalid.status, nonce: true });

  const missingBundle = await fetchJson(`${base}/api/v1/verify`, {
    method: 'POST',
    body: { kind: 'github_attestation', sha256: fixtureSha256 },
    nonce: true,
  });
  assert(missingBundle.status === 400,
    `github_attestation without bundle returned HTTP ${missingBundle.status}`);
  assertSigned('missing bundle response', missingBundle, verifierKey);
  record('missing attestation bundle rejected', { status: missingBundle.status, nonce: true });

  let positive = null;
  let negative = null;
  if (live) {
    positive = await withRetry('positive fixture', () =>
      fetchJson(`${base}/api/v1/verify`, {
        method: 'POST',
        body: { kind: 'first_party_app', sha256: fixtureSha256 },
        nonce: true,
      }), retry);
    assert(positive.status === 200,
      `positive fixture returned HTTP ${positive.status} (${positive.json?.status ?? positive.networkError})`);
    assertSigned('positive fixture response', positive, verifierKey);
    assert(positive.json?.status === 'verified',
      `positive fixture status ${positive.json?.status} is not verified`);
    assert(positive.json?.sha256 === fixtureSha256, 'positive fixture digest mismatch');
    record('positive fixture verified, signature checked', {
      sha256: fixtureSha256,
      workflow: positive.json?.workflow ?? null,
      repository: positive.json?.repository ?? null,
      nonce: true,
    });

    negative = await withRetry('negative fixture', () =>
      fetchJson(`${base}/api/v1/verify`, {
        method: 'POST',
        body: { kind: 'first_party_core', sha256: NEGATIVE_FIXTURE_SHA256 },
        nonce: true,
      }), retry);
    assert(negative.status === 200,
      `negative fixture returned HTTP ${negative.status} (${negative.json?.status ?? negative.networkError})`);
    assertSigned('negative fixture response', negative, verifierKey);
    assert(negative.json?.status === 'not_found',
      `negative fixture status ${negative.json?.status} is not not_found`);
    record('negative fixture not_found, signature checked', { sha256: NEGATIVE_FIXTURE_SHA256, nonce: true });
  }

  return {
    base_url: base,
    checks,
    metadata: meta,
    responses: {
      metadata: { status: metadata.status, body: meta, signature_verified: true },
      invalid: { status: invalid.status, body: invalid.json, signature_verified: true },
      positive: positive ? { status: positive.status, body: positive.json, signature_verified: true } : null,
      negative: negative ? { status: negative.status, body: negative.json, signature_verified: true } : null,
    },
  };
}
