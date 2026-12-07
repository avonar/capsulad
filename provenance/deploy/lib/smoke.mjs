export const POSITIVE_FIXTURE_SHA256 =
  'b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a';
export const NEGATIVE_FIXTURE_SHA256 = '0'.repeat(64);

const JSON_HEADERS = { 'content-type': 'application/json' };

export function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function fetchJson(url, { method = 'GET', body, timeoutMs = 20_000 } = {}) {
  const init = {
    method,
    redirect: 'follow',
    headers: { accept: 'application/json', ...JSON_HEADERS },
    signal: AbortSignal.timeout(timeoutMs),
  };
  if (body !== undefined) init.body = JSON.stringify(body);
  let response;
  try {
    response = await fetch(url, init);
  } catch (error) {
    return { status: 0, networkError: String(error?.message ?? error), text: '', json: null };
  }
  const text = await response.text();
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
    text,
    json,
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

export async function runChecks({
  baseUrl,
  expected,
  fixtureSha256 = POSITIVE_FIXTURE_SHA256,
  retry = { attempts: 6, delayMs: 5_000 },
  live = true,
}) {
  const base = baseUrl.replace(/\/+$/, '');
  const checks = [];
  const record = (name, detail) => checks.push({ name, ok: true, detail });

  const metadata = await withRetry('deployment metadata', () =>
    fetchJson(`${base}/api/v1/deployment`), retry);
  assert(metadata.status === 200, `deployment metadata returned HTTP ${metadata.status}`);
  assert(metadata.json && typeof metadata.json === 'object', 'deployment metadata is not JSON');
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
  record('deployment metadata', {
    commit_sha: meta.source?.commit_sha,
    code_sha256: meta.build?.code_sha256,
    claim_sha256: meta.build?.claim_sha256,
    deployment_id: meta.deployment?.id ?? null,
    observed_host: meta.deployment?.observed_host,
  });

  const invalid = await fetchJson(`${base}/api/v1/verify`, { method: 'POST', body: {} });
  assert(invalid.status === 400, `empty verify request returned HTTP ${invalid.status}`);
  assert(invalid.json && typeof invalid.json === 'object', '400 response is not JSON');
  record('invalid request rejected', { status: invalid.status });

  const missingBundle = await fetchJson(`${base}/api/v1/verify`, {
    method: 'POST',
    body: { kind: 'github_attestation', sha256: fixtureSha256 },
  });
  assert(missingBundle.status === 400,
    `github_attestation without bundle returned HTTP ${missingBundle.status}`);
  record('missing attestation bundle rejected', { status: missingBundle.status });

  let positive = null;
  let negative = null;
  if (live) {
    positive = await withRetry('positive fixture', () =>
      fetchJson(`${base}/api/v1/verify`, {
        method: 'POST',
        body: { kind: 'first_party_app', sha256: fixtureSha256 },
      }), retry);
    assert(positive.status === 200,
      `positive fixture returned HTTP ${positive.status} (${positive.json?.status ?? positive.networkError})`);
    assert(positive.json?.status === 'verified',
      `positive fixture status ${positive.json?.status} is not verified`);
    assert(positive.json?.sha256 === fixtureSha256, 'positive fixture digest mismatch');
    record('positive fixture verified', {
      sha256: fixtureSha256,
      workflow: positive.json?.workflow ?? null,
      repository: positive.json?.repository ?? null,
    });

    negative = await withRetry('negative fixture', () =>
      fetchJson(`${base}/api/v1/verify`, {
        method: 'POST',
        body: { kind: 'first_party_core', sha256: NEGATIVE_FIXTURE_SHA256 },
      }), retry);
    assert(negative.status === 200,
      `negative fixture returned HTTP ${negative.status} (${negative.json?.status ?? negative.networkError})`);
    assert(negative.json?.status === 'not_found',
      `negative fixture status ${negative.json?.status} is not not_found`);
    record('negative fixture not_found', { sha256: NEGATIVE_FIXTURE_SHA256 });
  }

  return {
    base_url: base,
    checks,
    metadata: meta,
    responses: {
      metadata: { status: metadata.status, body: meta },
      invalid: { status: invalid.status, body: invalid.json },
      positive: positive ? { status: positive.status, body: positive.json } : null,
      negative: negative ? { status: negative.status, body: negative.json } : null,
    },
  };
}
