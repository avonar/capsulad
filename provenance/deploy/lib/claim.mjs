import { createHash } from 'node:crypto';
import { readFileSync, readdirSync, readlinkSync } from 'node:fs';
import { join, relative, sep } from 'node:path';

export const CANONICAL_URL = 'https://capsulad-provenance.vercel.app';
export const SERVICE = 'capsulad-provenance';
export const PROJECT = 'capsulad-provenance';
export const ARCHIVE_NAME = 'deployment.tar';
export const CHECKSUMS_NAME = 'SHA256SUMS';
export const RECEIPT_NAME = 'receipt.json';
export const CLAIM_NAME = 'deployment-claim.json';
export const MAX_CLAIM_BYTES = 64 * 1024;

const TOP_KEYS = [
  'schema',
  'service',
  'repository',
  'repository_id',
  'commit_sha',
  'commit_ref',
  'commit_time_unix',
  'workflow',
  'workflow_run_id',
  'workflow_run_attempt',
  'workflow_run_url',
  'canonical_url',
  'project',
  'release_tag',
  'source_url',
  'code_sha256',
  'evidence',
  'toolchain',
];

const EVIDENCE_KEYS = [
  'release_url',
  'archive_name',
  'archive_url',
  'checksums_name',
  'checksums_url',
  'receipt_name',
  'receipt_url',
  'claim_name',
  'claim_url',
  'attestations_url',
];

const TOOLCHAIN_KEYS = ['node', 'vercel_cli', 'target'];

const SECRET_KEY = /token|secret|password|passwd|credential|authorization|api[_-]?key/i;
const SECRET_VALUE =
  /(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|vercel_[A-Za-z0-9]{20,}|-----BEGIN [A-Z ]*PRIVATE KEY-----|AKIA[0-9A-Z]{16})/;
const CONTROL = /[\u0000-\u001f\u007f]/;

export function sha256Hex(value) {
  return createHash('sha256').update(value).digest('hex');
}

export function sha256File(path) {
  return sha256Hex(readFileSync(path));
}

export function listTree(root) {
  const out = [];
  const walk = (dir) => {
    const entries = readdirSync(dir, { withFileTypes: true }).sort((a, b) =>
      a.name < b.name ? -1 : a.name > b.name ? 1 : 0,
    );
    for (const entry of entries) {
      const full = join(dir, entry.name);
      const rel = relative(root, full).split(sep).join('/');
      if (entry.isSymbolicLink()) {
        out.push({ path: rel, type: 'symlink' });
      } else if (entry.isDirectory()) {
        out.push({ path: rel, type: 'dir' });
        walk(full);
      } else if (entry.isFile()) {
        out.push({ path: rel, type: 'file' });
      } else {
        throw new Error(`unsupported file type in deployable output: ${rel}`);
      }
    }
  };
  walk(root);
  return out;
}

export function computeCodeSha256(outputDir) {
  const records = [];
  const addTree = (base, prefix) => {
    for (const entry of listTree(base)) {
      if (entry.path.split('/').at(-1) === CLAIM_NAME) continue;
      const relName = `${prefix}/${entry.path}`;
      if (entry.type === 'file') {
        records.push(`F\u0000${relName}\u0000${sha256File(join(base, entry.path))}\n`);
      } else if (entry.type === 'symlink') {
        const target = readlinkSync(join(base, entry.path));
        records.push(`L\u0000${relName}\u0000${target}\n`);
      }
    }
  };
  const config = join(outputDir, 'config.json');
  if (!readdirSync(outputDir).includes('config.json')) {
    throw new Error('deployable output is missing config.json');
  }
  records.push(`F\u0000config.json\u0000${sha256File(config)}\n`);
  const functions = join(outputDir, 'functions');
  if (readdirSync(outputDir).includes('functions')) addTree(functions, 'functions');
  records.sort();
  return sha256Hex(Buffer.from(records.join(''), 'utf8'));
}

export function deriveEvidence(repository, releaseTag) {
  const base = `https://github.com/${repository}`;
  const download = `${base}/releases/download/${releaseTag}`;
  return {
    release_url: `${base}/releases/tag/${releaseTag}`,
    archive_name: ARCHIVE_NAME,
    archive_url: `${download}/${ARCHIVE_NAME}`,
    checksums_name: CHECKSUMS_NAME,
    checksums_url: `${download}/${CHECKSUMS_NAME}`,
    receipt_name: RECEIPT_NAME,
    receipt_url: `${download}/${RECEIPT_NAME}`,
    claim_name: CLAIM_NAME,
    claim_url: `${download}/${CLAIM_NAME}`,
    attestations_url: `${base}/attestations`,
  };
}

export function makeClaim(input) {
  const repository = input.repository;
  const commitSha = input.commitSha;
  const runId = String(input.runId);
  const attempt = String(input.attempt);
  const releaseTag =
    input.releaseTag ?? `provenance-${commitSha}-run${runId}-a${attempt}`;
  const claim = {
    schema: 1,
    service: SERVICE,
    repository,
    repository_id: String(input.repositoryId),
    commit_sha: commitSha,
    commit_ref: input.commitRef,
    commit_time_unix: Number(input.commitTimeUnix),
    workflow: input.workflow,
    workflow_run_id: runId,
    workflow_run_attempt: attempt,
    workflow_run_url: `https://github.com/${repository}/actions/runs/${runId}`,
    canonical_url: input.canonicalUrl ?? CANONICAL_URL,
    project: PROJECT,
    release_tag: releaseTag,
    source_url: `https://github.com/${repository}/tree/${commitSha}/provenance`,
    code_sha256: input.codeSha256 ?? '0'.repeat(64),
    evidence: deriveEvidence(repository, releaseTag),
    toolchain: {
      node: input.node,
      vercel_cli: input.vercelCli,
      target: 'nodejs22.x',
    },
  };
  return validateClaim(claim, JSON.stringify(claim));
}

function assertObject(value, keys, label) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw new Error(`${label} must be an object`);
  }
  const actual = Object.keys(value).sort();
  const expected = [...keys].sort();
  if (actual.length !== expected.length || actual.some((key, i) => key !== expected[i])) {
    throw new Error(`${label} has unexpected or missing fields`);
  }
}

export function validateClaim(claim, rawText = JSON.stringify(claim)) {
  if (typeof rawText !== 'string') throw new Error('claim text must be a string');
  if (Buffer.byteLength(rawText, 'utf8') > MAX_CLAIM_BYTES) {
    throw new Error(`claim exceeds ${MAX_CLAIM_BYTES} bytes`);
  }
  if (SECRET_VALUE.test(rawText)) throw new Error('claim contains a secret-like value');
  assertObject(claim, TOP_KEYS, 'claim');
  assertObject(claim.evidence, EVIDENCE_KEYS, 'claim.evidence');
  assertObject(claim.toolchain, TOOLCHAIN_KEYS, 'claim.toolchain');

  const scanKeys = (value) => {
    if (!value || typeof value !== 'object') return;
    for (const [key, child] of Object.entries(value)) {
      if (SECRET_KEY.test(key)) throw new Error(`claim contains secret-like field: ${key}`);
      scanKeys(child);
    }
  };
  scanKeys(claim);

  if (claim.schema !== 1) throw new Error('claim.schema must be 1');
  if (claim.service !== SERVICE) throw new Error(`claim.service must be ${SERVICE}`);
  if (claim.project !== PROJECT) throw new Error(`claim.project must be ${PROJECT}`);
  if (typeof claim.canonical_url !== 'string' ||
      !/^https:\/\/[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$/.test(claim.canonical_url)) {
    throw new Error('claim.canonical_url must be an https origin without a path');
  }
  if (typeof claim.repository !== 'string' ||
      !/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(claim.repository)) {
    throw new Error('claim.repository must be an owner/repo pair');
  }
  if (!/^[0-9]{1,20}$/.test(claim.repository_id)) {
    throw new Error('claim.repository_id must be numeric');
  }
  if (!/^[0-9a-f]{40}$/.test(claim.commit_sha)) {
    throw new Error('claim.commit_sha must be a 40 character lowercase hex SHA');
  }
  if (typeof claim.commit_ref !== 'string' ||
      !/^refs\/heads\/[A-Za-z0-9._\/-]+$/.test(claim.commit_ref)) {
    throw new Error('claim.commit_ref must be a branch ref');
  }
  if (!Number.isSafeInteger(claim.commit_time_unix) || claim.commit_time_unix <= 0) {
    throw new Error('claim.commit_time_unix must be a positive integer');
  }
  if (typeof claim.workflow !== 'string' ||
      !/^\.github\/workflows\/[A-Za-z0-9._-]+\.ya?ml$/.test(claim.workflow)) {
    throw new Error('claim.workflow must be a workflow path');
  }
  if (!/^[0-9]{1,20}$/.test(claim.workflow_run_id)) {
    throw new Error('claim.workflow_run_id must be numeric');
  }
  if (!/^[0-9]{1,3}$/.test(claim.workflow_run_attempt)) {
    throw new Error('claim.workflow_run_attempt must be numeric');
  }
  const expectedRun = `https://github.com/${claim.repository}/actions/runs/${claim.workflow_run_id}`;
  if (claim.workflow_run_url !== expectedRun) {
    throw new Error('claim.workflow_run_url does not match repository and run');
  }
  const expectedTag = `provenance-${claim.commit_sha}-run${claim.workflow_run_id}-a${claim.workflow_run_attempt}`;
  if (claim.release_tag !== expectedTag) {
    throw new Error('claim.release_tag does not match commit and workflow run');
  }
  const expectedSource = `https://github.com/${claim.repository}/tree/${claim.commit_sha}/provenance`;
  if (claim.source_url !== expectedSource) {
    throw new Error('claim.source_url does not match repository and commit');
  }
  if (!/^[0-9a-f]{64}$/.test(claim.code_sha256)) {
    throw new Error('claim.code_sha256 must be a lowercase sha256 hex digest');
  }
  const evidence = deriveEvidence(claim.repository, claim.release_tag);
  for (const key of EVIDENCE_KEYS) {
    if (claim.evidence[key] !== evidence[key]) {
      throw new Error(`claim.evidence.${key} is not derived from repository and release tag`);
    }
  }
  if (!/^[0-9]+\.[0-9]+\.[0-9]+$/.test(claim.toolchain.node)) {
    throw new Error('claim.toolchain.node must be an exact semver');
  }
  if (!/^[0-9]+\.[0-9]+\.[0-9]+$/.test(claim.toolchain.vercel_cli)) {
    throw new Error('claim.toolchain.vercel_cli must be an exact semver');
  }
  if (claim.toolchain.target !== 'nodejs22.x') {
    throw new Error('claim.toolchain.target must be nodejs22.x');
  }

  const walkStrings = (value) => {
    if (typeof value === 'string') {
      if (CONTROL.test(value)) throw new Error('claim contains control characters');
    } else if (value && typeof value === 'object') {
      for (const child of Object.values(value)) walkStrings(child);
    }
  };
  walkStrings(claim);

  return claim;
}
