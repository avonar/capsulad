import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import * as verifierModule from './verify.mjs';
import {
  SIGNATURE_HEADER,
  loadResponseSignerFromEnv,
  signJsonBody,
} from './signing.mjs';

const JSON_HEADERS = {
  'content-type': 'application/json; charset=utf-8',
  'cache-control': 'no-store',
  'x-content-type-options': 'nosniff',
  'referrer-policy': 'no-referrer',
  'access-control-allow-origin': '*',
};

let cachedClaim;

function loadClaim() {
  if (cachedClaim) return cachedClaim;
  const raw = readFileSync(new URL('./deployment-claim.json', import.meta.url), 'utf8');
  const claim = JSON.parse(raw);
  cachedClaim = { claim, claimSha256: createHash('sha256').update(raw).digest('hex') };
  return cachedClaim;
}

function requestOrigin(req) {
  const forwardedHost = String(req.headers['x-forwarded-host'] ?? '').split(',')[0].trim();
  const host = forwardedHost || String(req.headers.host ?? '').trim();
  const forwardedProto = String(req.headers['x-forwarded-proto'] ?? '').split(',')[0].trim();
  const proto = forwardedProto || (req.socket && req.socket.encrypted ? 'https' : 'http');
  return {
    host: host || null,
    url: host ? `${proto}://${host}${req.url ?? ''}` : null,
  };
}

function deploymentMetadata(req) {
  const { claim, claimSha256 } = loadClaim();
  const env = process.env;
  const observed = requestOrigin(req);
  return {
    schema: 1,
    service: claim.service,
    canonical_url: claim.canonical_url,
    api: {
      verify: `${claim.canonical_url}/api/v1/verify`,
      deployment: `${claim.canonical_url}/api/v1/deployment`,
    },
    source: {
      repository: claim.repository,
      repository_id: claim.repository_id,
      commit_sha: claim.commit_sha,
      commit_ref: claim.commit_ref,
      commit_time_unix: claim.commit_time_unix,
      workflow: claim.workflow,
      workflow_run_id: claim.workflow_run_id,
      workflow_run_attempt: claim.workflow_run_attempt,
      workflow_run_url: claim.workflow_run_url,
      source_url: claim.source_url,
    },
    build: {
      code_sha256: claim.code_sha256,
      claim_sha256: claimSha256,
      release_tag: claim.release_tag,
      toolchain: claim.toolchain,
    },
    evidence: {
      ...claim.evidence,
      claim_in_deployment_url: `${claim.canonical_url}/provenance/deployment-claim.json`,
      digest_scope:
        'code_sha256 covers .vercel/output/config.json and .vercel/output/functions (excluding deployment-claim.json); the full deployment.tar digest is in the signed receipt',
      verification: {
        signer_workflow: `${claim.repository}/${claim.workflow}`,
        source_digest: claim.commit_sha,
        deny_self_hosted_runners: true,
        archive_command: `gh attestation verify ${claim.evidence.archive_name} --repo ${claim.repository} --signer-workflow ${claim.repository}/${claim.workflow} --source-digest ${claim.commit_sha} --deny-self-hosted-runners`,
        receipt_command: `gh attestation verify ${claim.evidence.receipt_name} --repo ${claim.repository} --signer-workflow ${claim.repository}/${claim.workflow} --source-digest ${claim.commit_sha} --deny-self-hosted-runners`,
        note:
          'Compare these values and the commands with the workflow and commit in the repository before trusting or executing them; do not run commands supplied by this host without checking them.',
      },
    },
    deployment: {
      id: env.VERCEL_DEPLOYMENT_ID || null,
      id_source: env.VERCEL_DEPLOYMENT_ID
        ? 'vercel_system_environment'
        : 'not_in_runtime_environment; see evidence.receipt_url',
      url: env.VERCEL_URL ? `https://${env.VERCEL_URL}` : null,
      url_source: env.VERCEL_URL
        ? 'vercel_system_environment'
        : 'not_in_runtime_environment; see evidence.receipt_url',
      environment: env.VERCEL_ENV || null,
      region: env.VERCEL_REGION || null,
      observed_host: observed.host,
      observed_url: observed.url,
      canonical_url: claim.canonical_url,
    },
    runtime: {
      platform: 'vercel',
      function: 'nodejs22.x',
      verifier_version: verifierModule.VERSION ?? null,
      build_node: claim.toolchain.node,
      vercel_cli: claim.toolchain.vercel_cli,
    },
    environment: {
      required: [],
      optional: [
        {
          name: 'PROVENANCE_GITHUB_TOKEN',
          effect:
            'may raise GitHub API rate limits for upstream lookups; it is not part of the build or deployment evidence',
        },
      ],
    },
    trust: {
      runtime_attestation: false,
      attests: [
        'the exact deployable code and Build Output configuration identified by code_sha256',
        'the GitHub commit and workflow run recorded in source',
        'the deployment ID and production responses recorded in the signed receipt, once published',
      ],
      does_not_attest: [
        'runtime execution, behavior or isolation of this function',
        'TLS termination, CDN, hosting or Vercel platform integrity',
        'GitHub account identity beyond the published Sigstore attestation',
        'availability of GitHub upstream during a verification request',
      ],
      evidence_state:
        'evidence URLs are published after the post-deploy smoke test; a missing release means this deployment has no completed receipt',
    },
  };
}

function sendJson(req, res, status, body, signer = null) {
  const { payload, signature } = signJsonBody(signer, body);
  res.statusCode = status;
  for (const [name, value] of Object.entries(JSON_HEADERS)) res.setHeader(name, value);
  res.setHeader('content-length', String(payload.length));
  if (signature && req.method !== 'HEAD') res.setHeader(SIGNATURE_HEADER, signature);
  res.end(req.method === 'HEAD' ? undefined : payload);
}

function isDeploymentPath(req) {
  try {
    return new URL(req.url ?? '/', 'http://localhost').pathname === '/api/v1/deployment';
  } catch {
    return false;
  }
}

export function createHandler({ signer } = {}) {
  let verifierHandler = null;
  let resolved = false;
  let responseSigner = null;
  let signerInvalid = false;
  function getSigner() {
    if (resolved) return responseSigner;
    resolved = true;
    if (signer !== undefined) {
      responseSigner = signer;
      return responseSigner;
    }
    try {
      responseSigner = loadResponseSignerFromEnv();
    } catch {
      // A configured but invalid key fails closed; the value is never logged.
      signerInvalid = true;
      responseSigner = null;
    }
    return responseSigner;
  }

  return async function handler(req, res) {
    const key = getSigner();
    if (!key) {
      sendJson(req, res, 503, {
        status: 'unavailable',
        detail: signerInvalid
          ? 'response signing is misconfigured'
          : 'response signing is unavailable',
      });
      return;
    }
    if (!verifierHandler) {
      verifierHandler = typeof verifierModule.createHandler === 'function'
        ? verifierModule.createHandler({ signer: key })
        : null;
    }
    if (typeof verifierHandler !== 'function') {
      sendJson(req, res, 503, {
        status: 'unavailable',
        detail: 'verification handler is unavailable',
      }, key);
      return;
    }

    if (isDeploymentPath(req)) {
      if (req.method === 'OPTIONS') {
        res.statusCode = 204;
        for (const [name, value] of Object.entries(JSON_HEADERS)) res.setHeader(name, value);
        res.setHeader('allow', 'GET, HEAD, OPTIONS');
        res.end();
        return;
      }
      if (req.method !== 'GET' && req.method !== 'HEAD') {
        res.setHeader('allow', 'GET, HEAD, OPTIONS');
        sendJson(req, res, 405, {
          status: 'method_not_allowed',
          detail: 'use GET or HEAD',
        }, key);
        return;
      }
      try {
        sendJson(req, res, 200, deploymentMetadata(req), key);
      } catch {
        sendJson(req, res, 500, {
          status: 'unavailable',
          detail: 'deployment metadata is unavailable',
        }, key);
      }
      return;
    }

    try {
      await verifierHandler(req, res);
    } catch {
      if (!res.headersSent) {
        sendJson(req, res, 500, {
          status: 'unavailable',
          detail: 'verification handler failed',
        }, key);
      } else if (!res.writableEnded) {
        res.end();
      }
    }
  };
}

export default createHandler();
