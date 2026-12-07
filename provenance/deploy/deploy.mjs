import { spawnSync } from 'node:child_process';
import {
  existsSync,
  mkdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { computeCodeSha256, sha256File, sha256Hex, validateClaim } from './lib/claim.mjs';
import { loadPinnedPublicKey, runChecks, sleep } from './lib/smoke.mjs';
import { SIGNATURE_HEADER, verifyResponseSignature } from '../signing.mjs';

const deployDir = dirname(fileURLToPath(import.meta.url));

function parseArgs(argv) {
  const options = {
    dist: join(deployDir, 'dist'),
    productionUrl: null,
    fixtureSha256: undefined,
  };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--dist') options.dist = args.shift();
    else if (arg === '--production-url') options.productionUrl = args.shift();
    else if (arg === '--fixture-sha') options.fixtureSha256 = args.shift();
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write(
        'usage: node deploy.mjs --production-url <https-origin> [--dist <dir>] [--fixture-sha <hex>]\n',
      );
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!options.productionUrl || !/^https:\/\/[a-z0-9.-]+$/.test(options.productionUrl)) {
    throw new Error('--production-url must be an https origin without a path');
  }
  options.dist = resolve(options.dist);
  return options;
}

function parseJsonOutput(text) {
  const trimmed = text.trim();
  const candidates = [];
  const start = trimmed.indexOf('{');
  if (start >= 0) candidates.push(trimmed.slice(start));
  for (const line of trimmed.split('\n').reverse()) {
    if (line.trim().startsWith('{')) candidates.push(line.trim());
  }
  const parsed = [];
  for (const candidate of candidates) {
    try {
      parsed.push(JSON.parse(candidate));
    } catch {
      continue;
    }
  }
  return parsed.find((value) => value && typeof value === 'object');
}

function findDeployment(value, depth = 0) {
  if (!value || typeof value !== 'object' || depth > 6) return null;
  const url = value.url ?? value.deploymentUrl ?? value.deployment_url;
  const id = value.id ?? value.deploymentId ?? value.deployment_id;
  if (typeof url === 'string' && /^https?:\/\/[a-z0-9.-]+/i.test(
    url.startsWith('http') ? url : `https://${url}`,
  )) {
    return { url, id: typeof id === 'string' ? id : null };
  }
  for (const child of Object.values(value)) {
    const found = findDeployment(child, depth + 1);
    if (found) return found;
  }
  return null;
}

export function parseDeploymentOutput(text) {
  const parsed = parseJsonOutput(text);
  const deployment = findDeployment(parsed);
  if (!deployment) throw new Error('vercel deploy --json did not return a deployment URL');
  const url = deployment.url.startsWith('http') ? deployment.url : `https://${deployment.url}`;
  const normalized = new URL(url);
  if (normalized.protocol !== 'https:') throw new Error('deployment URL is not https');
  if (deployment.id && !/^dpl_[A-Za-z0-9]+$/.test(deployment.id)) {
    throw new Error('unexpected deployment ID format');
  }
  return { id: deployment.id, url: normalized.origin };
}

function vercelEnv(extra = {}) {
  const token = process.env.VERCEL_TOKEN;
  const orgId = process.env.VERCEL_ORG_ID;
  const projectId = process.env.VERCEL_PROJECT_ID;
  if (!token) throw new Error('VERCEL_TOKEN is required');
  if (!orgId || !/^(?:team|user)_[A-Za-z0-9]+$/.test(orgId)) {
    throw new Error('VERCEL_ORG_ID must be a Vercel team or user ID');
  }
  if (!projectId || !/^prj_[A-Za-z0-9]+$/.test(projectId)) {
    throw new Error('VERCEL_PROJECT_ID must be a Vercel project ID');
  }
  return {
    PATH: process.env.PATH,
    HOME: process.env.HOME,
    CI: '1',
    NO_COLOR: '1',
    VERCEL_TELEMETRY_DISABLED: '1',
    VERCEL_TOKEN: token,
    VERCEL_ORG_ID: orgId,
    VERCEL_PROJECT_ID: projectId,
    ...extra,
  };
}

function runVercel(args, cwd, extraEnv = {}) {
  const binary = join(deployDir, 'node_modules', '.bin', 'vercel');
  if (!existsSync(binary)) {
    throw new Error('pinned Vercel CLI is missing; run npm ci in provenance/deploy');
  }
  const result = spawnSync(binary, args, {
    cwd,
    encoding: 'utf8',
    timeout: 15 * 60 * 1000,
    env: vercelEnv(extraEnv),
  });
  if (result.status !== 0) {
    const detail = `${result.stdout ?? ''}\n${result.stderr ?? ''}`.trim().slice(-4000);
    const error = new Error(`vercel ${args[0]} failed\n${detail}`);
    error.timeout = result.error?.code === 'ETIMEDOUT' || result.signal !== null;
    throw error;
  }
  return result;
}

export function promotionFailureKind(error) {
  if (error?.timeout) return 'ambiguous';
  const message = String(error?.message ?? '');
  if (/(?:timed? ?out|timeout|ETIMEDOUT|ECONNRESET|ECONNREFUSED|EAI_AGAIN|socket hang up|in progress|retargeting|pending)/i.test(message)) {
    return 'ambiguous';
  }
  if (/(?:not found|forbidden|unauthorized|invalid|unknown option|requires?|malformed|no such)/i.test(message)) {
    return 'failed';
  }
  return 'ambiguous';
}

function isVercelUrl(url) {
  try {
    return new URL(url).hostname.endsWith('.vercel.app');
  } catch {
    return false;
  }
}

function cleanupCandidate(url, cwd, scope) {
  if (!isVercelUrl(url)) return;
  try {
    const args = ['remove', url, '--yes'];
    if (scope) args.push('--scope', scope);
    runVercel(args, cwd);
  } catch (error) {
    process.stderr.write(`candidate cleanup failed: ${error.message}\n`);
  }
}

function hostOfUrl(value) {
  try {
    return new URL(value).host;
  } catch {
    return null;
  }
}

async function waitForDeployment(productionUrl, expected, attempts = 12, delayMs = 5_000) {
  const publicKey = loadPinnedPublicKey();
  let lastError;
  for (let attempt = 1; attempt <= attempts; attempt += 1) {
    try {
      const response = await fetch(`${productionUrl}/api/v1/deployment`, {
        redirect: 'follow',
        signal: AbortSignal.timeout(15_000),
      });
      if (response.status === 200) {
        const bytes = Buffer.from(await response.arrayBuffer());
        const signature = response.headers.get(SIGNATURE_HEADER);
        if (!signature || !verifyResponseSignature(publicKey, bytes, signature)) {
          lastError = new Error('production metadata signature is missing or invalid');
          if (attempt < attempts) await sleep(delayMs);
          continue;
        }
        const metadata = JSON.parse(bytes.toString('utf8'));
        if (metadata?.source?.commit_sha === expected.commitSha &&
            metadata?.build?.code_sha256 === expected.codeSha256 &&
            metadata?.build?.claim_sha256 === expected.claimSha256 &&
            (!expected.deploymentId || !metadata?.deployment?.id ||
              metadata.deployment.id === expected.deploymentId) &&
            (!expected.deploymentUrl || !metadata?.deployment?.url ||
              hostOfUrl(metadata.deployment.url) === hostOfUrl(expected.deploymentUrl))) {
          return metadata;
        }
        lastError = new Error('production alias still serves a different deployment');
      } else {
        lastError = new Error(`production metadata returned HTTP ${response.status}`);
      }
    } catch (error) {
      lastError = error;
    }
    if (attempt < attempts) await sleep(delayMs);
  }
  throw lastError ?? new Error('production alias did not converge');
}

function extractArchive(archivePath, deployRoot, summary, claim) {
  rmSync(deployRoot, { recursive: true, force: true });
  mkdirSync(deployRoot, { recursive: true });
  const verify = spawnSync(
    process.execPath,
    [
      join(deployDir, 'verify-archive.mjs'),
      '--archive',
      archivePath,
      '--claim',
      join(dirname(archivePath), 'deployment-claim.json'),
      '--extract',
      deployRoot,
      '--expect-sha',
      summary.archive_sha256,
    ],
    { encoding: 'utf8', env: { PATH: process.env.PATH, HOME: process.env.HOME } },
  );
  if (verify.status !== 0) {
    throw new Error(`archive verification failed\n${(verify.stderr ?? '').trim()}`);
  }
  const codeSha256 = computeCodeSha256(join(deployRoot, '.vercel', 'output'));
  if (codeSha256 !== claim.code_sha256) throw new Error('extracted code digest mismatch');
}

function writeProjectLink(deployRoot) {
  const projectDir = join(deployRoot, '.vercel');
  mkdirSync(projectDir, { recursive: true });
  writeFileSync(
    join(projectDir, 'project.json'),
    `${JSON.stringify(
      {
        projectId: process.env.VERCEL_PROJECT_ID,
        orgId: process.env.VERCEL_ORG_ID,
      },
      null,
      2,
    )}\n`,
  );
}

async function main() {
  const options = parseArgs(process.argv.slice(2));
  if (process.env.PROVENANCE_RESPONSE_SIGNING_KEY) {
    throw new Error(
      'PROVENANCE_RESPONSE_SIGNING_KEY must not be present in deployment tooling; ' +
      'it is a Vercel Production runtime secret only',
    );
  }
  const summary = JSON.parse(readFileSync(join(options.dist, 'build-summary.json'), 'utf8'));
  const claimText = readFileSync(join(options.dist, 'deployment-claim.json'), 'utf8');
  const claim = validateClaim(JSON.parse(claimText), claimText);
  if (options.productionUrl !== claim.canonical_url) {
    throw new Error('--production-url must equal the claimed canonical origin');
  }
  const archivePath = join(options.dist, 'deployment.tar');
  if (!existsSync(archivePath)) throw new Error('missing deployment.tar');
  if (sha256File(archivePath) !== summary.archive_sha256) {
    throw new Error('deployment.tar digest does not match build-summary.json');
  }
  if (claim.code_sha256 !== summary.code_sha256) {
    throw new Error('claim code digest does not match build-summary.json');
  }

  const recordPath = join(options.dist, 'deployment-record.json');
  rmSync(recordPath, { force: true });
  const deployRoot = join(options.dist, 'deploy-root');
  extractArchive(archivePath, deployRoot, summary, claim);
  writeProjectLink(deployRoot);

  const expected = {
    commitSha: claim.commit_sha,
    codeSha256: claim.code_sha256,
    claimSha256: sha256Hex(claimText),
    canonicalUrl: claim.canonical_url,
  };
  const deployArgs = ['deploy', '--prebuilt', '--prod', '--skip-domain', '--yes', '--json'];
  const scope = process.env.VERCEL_SCOPE;
  if (scope) {
    if (!/^[A-Za-z0-9._-]+$/.test(scope)) throw new Error('invalid VERCEL_SCOPE');
    deployArgs.push('--scope', scope);
  }
  const deployed = parseDeploymentOutput(
    runVercel(deployArgs, deployRoot).stdout,
  );
  if (deployed.id) expected.deploymentId = deployed.id;
  expected.deploymentUrl = deployed.url;

  let pre;
  try {
    pre = await runChecks({
      baseUrl: deployed.url,
      expected,
      fixtureSha256: options.fixtureSha256,
    });
  } catch (error) {
    cleanupCandidate(deployed.url, deployRoot, scope);
    throw new Error(`pre-promotion smoke failed: ${error.message}`);
  }

  const promoteArgs = ['promote', deployed.url, '--yes', '--timeout=5m'];
  if (scope) promoteArgs.push('--scope', scope);
  try {
    runVercel(promoteArgs, deployRoot);
  } catch (error) {
    if (promotionFailureKind(error) === 'ambiguous') {
      throw new Error(
        `promotion outcome is ambiguous; candidate ${deployed.url} was left intact for manual verification: ${error.message}`,
      );
    }
    cleanupCandidate(deployed.url, deployRoot, scope);
    throw new Error(`promotion failed safely; candidate removed: ${error.message}`);
  }
  try {
    await waitForDeployment(options.productionUrl, expected);
  } catch (error) {
    let rolledBack = false;
    try {
      const rollbackArgs = ['rollback', '--yes', '--timeout=5m'];
      if (scope) rollbackArgs.push('--scope', scope);
      runVercel(rollbackArgs, deployRoot);
      rolledBack = true;
    } catch (rollbackError) {
      process.stderr.write(`production rollback failed: ${rollbackError.message}\n`);
    }
    if (rolledBack) cleanupCandidate(deployed.url, deployRoot, scope);
    throw new Error(`production alias did not converge: ${error.message}`);
  }

  let post;
  try {
    post = await runChecks({
      baseUrl: options.productionUrl,
      expected,
      fixtureSha256: options.fixtureSha256,
    });
  } catch (error) {
    let rolledBack = false;
    try {
      const rollbackArgs = ['rollback', '--yes', '--timeout=5m'];
      if (scope) rollbackArgs.push('--scope', scope);
      runVercel(rollbackArgs, deployRoot);
      rolledBack = true;
    } catch (rollbackError) {
      process.stderr.write(`production rollback failed: ${rollbackError.message}\n`);
    }
    if (rolledBack) cleanupCandidate(deployed.url, deployRoot, scope);
    throw new Error(`post-promotion smoke failed: ${error.message}`);
  }

  const record = {
    schema: 1,
    deployment: {
      id: deployed.id,
      url: deployed.url,
      immutable_url: deployed.url,
      canonical_url: options.productionUrl,
      environment: 'production',
      promoted: true,
    },
    claim,
    smoke: {
      pre_promotion: pre,
      post_promotion: post,
    },
    observed_at_unix_ms: Date.now(),
  };
  writeFileSync(recordPath, `${JSON.stringify(record, null, 2)}\n`);
  const evidenceOut = join(options.dist, 'evidence');
  const evidence = spawnSync(
    process.execPath,
    [join(deployDir, 'evidence.mjs'), '--dist', options.dist, '--out', evidenceOut],
    { encoding: 'utf8', env: { PATH: process.env.PATH, HOME: process.env.HOME } },
  );
  if (evidence.status !== 0) {
    let rolledBack = false;
    try {
      const rollbackArgs = ['rollback', '--yes', '--timeout=5m'];
      if (scope) rollbackArgs.push('--scope', scope);
      runVercel(rollbackArgs, deployRoot);
      rolledBack = true;
    } catch (rollbackError) {
      process.stderr.write(`production rollback failed: ${rollbackError.message}\n`);
    }
    if (rolledBack) cleanupCandidate(deployed.url, deployRoot, scope);
    throw new Error(`evidence generation failed\n${(evidence.stderr ?? '').trim()}`);
  }
  process.stdout.write(
    `${JSON.stringify({
      deployment_id: deployed.id,
      deployment_url: deployed.url,
      production_url: options.productionUrl,
      record: recordPath,
      evidence: evidenceOut,
    })}\n`,
  );
}

if (process.argv[1] && resolve(process.argv[1]) === resolve(fileURLToPath(import.meta.url))) {
  main().catch((error) => {
    process.stderr.write(`deployment failed: ${error.message}\n`);
    process.exit(1);
  });
}
