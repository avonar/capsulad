import { createPublicKey } from 'node:crypto';
import { readFileSync, readdirSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const deployDir = dirname(fileURLToPath(import.meta.url));
const repoRoot = dirname(dirname(deployDir));
const workflowsDir = join(repoRoot, '.github', 'workflows');

function fail(message) {
  throw new Error(message);
}

const packageJson = JSON.parse(readFileSync(join(deployDir, 'package.json'), 'utf8'));
const lock = JSON.parse(readFileSync(join(deployDir, 'package-lock.json'), 'utf8'));
const pinnedVercel = packageJson.devDependencies?.vercel;
if (!pinnedVercel || !/^[0-9]+\.[0-9]+\.[0-9]+$/.test(pinnedVercel)) {
  fail('deploy package must pin an exact vercel version');
}
const lockedVercel = lock.packages?.['node_modules/vercel']?.version;
if (lockedVercel !== pinnedVercel) {
  fail(`package-lock vercel ${lockedVercel} does not match package.json ${pinnedVercel}`);
}

const workflowFiles = readdirSync(workflowsDir)
  .filter((name) => /^provenance.*\.ya?ml$/.test(name))
  .sort();
if (workflowFiles.length === 0) fail('no provenance workflows found');

for (const name of workflowFiles) {
  const text = readFileSync(join(workflowsDir, name), 'utf8');
  if (text.includes('pull_request_target')) fail(`${name} must not use pull_request_target`);
  if (text.includes('PROVENANCE_RESPONSE_SIGNING_KEY')) {
    fail(`${name} must not reference the production response signing secret`);
  }
  if (!/^permissions:/m.test(text)) fail(`${name} must declare permissions`);
  for (const line of text.split('\n')) {
    const match = line.match(/^\s*uses:\s*(\S+)/);
    if (!match) continue;
    const ref = match[1];
    if (ref.startsWith('./')) continue;
    if (!/@[0-9a-f]{40}$/.test(ref)) {
      fail(`${name}: action is not pinned to a commit SHA: ${ref}`);
    }
  }
}

const vercelConfig = JSON.parse(readFileSync(join(repoRoot, 'provenance', 'vercel.json'), 'utf8'));
if (vercelConfig.framework !== null || vercelConfig.git?.deploymentEnabled !== false) {
  fail('provenance/vercel.json must disable framework builds and Git deployments');
}

const PIN_RELATIVE = 'internal/provenance/response-signing.pub.pem';
const pinPath = join(repoRoot, PIN_RELATIVE);
let pinText;
try {
  pinText = readFileSync(pinPath, 'utf8');
} catch {
  fail(`missing committed response signing pin: ${PIN_RELATIVE}`);
}
let pinKey;
try {
  pinKey = createPublicKey(pinText);
} catch {
  fail(`${PIN_RELATIVE} is not a valid SPKI PEM public key`);
}
if (pinKey.asymmetricKeyType !== 'ec' ||
    !['secp384r1', '1.3.132.0.34'].includes(pinKey.asymmetricKeyDetails?.namedCurve)) {
  fail(`${PIN_RELATIVE} must be an EC P-384 public key`);
}

const ci = readFileSync(join(workflowsDir, 'provenance-ci.yml'), 'utf8');
if (!ci.includes(`"${PIN_RELATIVE}"`)) {
  fail('provenance-ci.yml must run when the response signing pin changes');
}
if (/secrets\./.test(ci)) fail('provenance-ci.yml must not use secrets');
if (!ci.includes('pull_request:')) fail('provenance-ci.yml must verify pull requests');
if (!ci.includes('node-version: "22.23.5"')) fail('provenance-ci.yml must pin Node 22.23.5');
const ciConcurrency = ci.match(/^concurrency:\n((?: {2}.*\n)+)/m)?.[1] ?? '';
if (!ciConcurrency) fail('provenance-ci.yml must declare workflow-level concurrency');
if (!/\$\{\{\s*github\.workflow\s*\}\}/.test(ciConcurrency)) {
  fail('provenance-ci.yml concurrency group must isolate workflow_call from standalone runs');
}
if (!/cancel-in-progress:\s*true/.test(ciConcurrency)) {
  fail('provenance-ci.yml concurrency must cancel superseded runs in its own group');
}

const deploy = readFileSync(join(workflowsDir, 'provenance-deploy.yml'), 'utf8');
if (!deploy.includes(`"${PIN_RELATIVE}"`)) {
  fail('provenance-deploy.yml must deploy when the response signing pin changes');
}
if (/\npull_request:|^\s+pull_request:/m.test(deploy)) {
  fail('provenance-deploy.yml must not deploy on pull_request');
}
const deployScript = readFileSync(join(deployDir, 'deploy.mjs'), 'utf8');
if (!deploy.includes('deploy.mjs')) fail('deploy workflow must run deploy.mjs');
if (!deploy.includes('gh attestation verify')) {
  fail('deployment must verify the downloaded archive attestation before deploying');
}
if (/vercel\s+build/.test(deploy)) fail('deployment must not run a Vercel rebuild');
if (!deployScript.includes('--prebuilt')) fail('deployment must use vercel --prebuilt');
if (!deployScript.includes('--skip-domain')) fail('deployment must use --skip-domain before promotion');
if (!deploy.includes('github.event.repository.default_branch')) {
  fail('deployment must gate on the repository default branch');
}
if (!deploy.includes('node-version: "22.23.5"')) fail('deploy workflow must pin Node 22.23.5');
process.stdout.write(
  `${JSON.stringify({ workflows: workflowFiles, vercel: pinnedVercel, node: '22.23.5' })}\n`,
);
