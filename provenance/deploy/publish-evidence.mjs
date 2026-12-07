import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { sleep } from './lib/smoke.mjs';

function parseArgs(argv) {
  const options = { evidence: null, repo: null, tag: null, sha: null, notes: null, title: null };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--evidence') options.evidence = args.shift();
    else if (arg === '--repo') options.repo = args.shift();
    else if (arg === '--tag') options.tag = args.shift();
    else if (arg === '--sha') options.sha = args.shift();
    else if (arg === '--notes') options.notes = args.shift();
    else if (arg === '--title') options.title = args.shift();
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write(
        'usage: node publish-evidence.mjs --evidence <dir> --repo <owner/repo> --tag <tag> --sha <sha> --notes <release.md>\n',
      );
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  for (const key of ['evidence', 'repo', 'tag', 'sha', 'notes']) {
    if (!options[key]) throw new Error(`--${key} is required`);
  }
  if (!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(options.repo)) throw new Error('invalid repo');
  if (!/^[0-9a-f]{40}$/.test(options.sha)) throw new Error('invalid commit SHA');
  if (!/^provenance-[0-9a-f]{40}-run[0-9]+-a[0-9]+$/.test(options.tag)) {
    throw new Error('invalid release tag');
  }
  options.evidence = resolve(options.evidence);
  options.notes = resolve(options.notes);
  options.title = options.title ?? `capsulad provenance ${options.sha.slice(0, 12)}`;
  return options;
}

function sha256File(path) {
  return createHash('sha256').update(readFileSync(path)).digest('hex');
}

function gh(args, { allowFailure = false } = {}) {
  const result = spawnSync('gh', args, {
    encoding: 'utf8',
    env: {
      PATH: process.env.PATH,
      HOME: process.env.HOME,
      GH_TOKEN: process.env.GH_TOKEN,
      GH_PROMPT_DISABLED: '1',
      NO_COLOR: '1',
    },
  });
  if (result.status !== 0 && !allowFailure) {
    throw new Error(`gh ${args[0]} failed: ${(result.stderr || result.stdout || '').trim()}`);
  }
  return result;
}

export function localAssets(evidence) {
  const names = readdirSync(evidence)
    .filter((name) => statSync(join(evidence, name)).isFile())
    .sort();
  const assets = new Map();
  for (const name of names) {
    assets.set(name, {
      name,
      path: join(evidence, name),
      size: statSync(join(evidence, name)).size,
      sha256: sha256File(join(evidence, name)),
    });
  }
  return assets;
}

function existingRelease(options) {
  const result = gh(
    ['release', 'view', options.tag, '--repo', options.repo, '--json', 'assets,isDraft,isPrerelease'],
    { allowFailure: true },
  );
  if (result.status !== 0) {
    if (/not found|Could not resolve/i.test(`${result.stderr}\n${result.stdout}`)) return null;
    throw new Error(`gh release view failed: ${result.stderr.trim()}`);
  }
  return JSON.parse(result.stdout);
}

function assertExistingRelease(options, release, assets) {
  if (release.isDraft) throw new Error('existing evidence release is a draft');
  const byName = new Map(release.assets.map((asset) => [asset.name, asset]));
  for (const [name, local] of assets) {
    const remote = byName.get(name);
    if (!remote) throw new Error(`existing release is missing ${name}`);
    if (remote.size !== local.size) throw new Error(`existing release size mismatch for ${name}`);
    if (!remote.digest || remote.digest !== `sha256:${local.sha256}`) {
      throw new Error(`existing release digest mismatch or unavailable for ${name}`);
    }
  }
  for (const name of byName.keys()) {
    if (!assets.has(name)) throw new Error(`existing release has unexpected asset ${name}`);
  }
}

async function publicDownload(url, attempts = 10) {
  let last;
  for (let attempt = 1; attempt <= attempts; attempt += 1) {
    try {
      const response = await fetch(url, {
        redirect: 'follow',
        signal: AbortSignal.timeout(30_000),
      });
      if (response.status === 200) return Buffer.from(await response.arrayBuffer());
      last = new Error(`HTTP ${response.status}`);
    } catch (error) {
      last = error;
    }
    if (attempt < attempts) await sleep(3_000);
  }
  throw new Error(`public download failed for ${url}: ${last?.message ?? last}`);
}

export function parseSums(text) {
  const map = new Map();
  for (const line of text.trim().split('\n')) {
    const match = line.match(/^([0-9a-f]{64}) {2}([^/]+)$/);
    if (!match) throw new Error(`invalid SHA256SUMS line: ${line}`);
    map.set(match[2], match[1]);
  }
  return map;
}

export async function verifyPublic(options, assets, { download = publicDownload } = {}) {
  const base = `https://github.com/${options.repo}/releases/download/${options.tag}`;
  const localSums = assets.get('SHA256SUMS');
  if (!localSums) throw new Error('evidence directory is missing SHA256SUMS');
  const sumsBytes = Buffer.from(await download(`${base}/SHA256SUMS`));
  if (!sumsBytes.equals(readFileSync(localSums.path))) {
    throw new Error('public SHA256SUMS differs from local bytes');
  }
  const sums = parseSums(sumsBytes.toString('utf8'));
  for (const [name, digest] of sums) {
    const local = assets.get(name);
    if (!local) throw new Error(`SHA256SUMS lists unknown asset ${name}`);
    if (digest !== local.sha256) throw new Error(`SHA256SUMS mismatch for ${name}`);
  }
  for (const name of assets.keys()) {
    if (name === 'SHA256SUMS' || name === 'receipt.sha256') continue;
    if (!sums.has(name)) throw new Error(`SHA256SUMS is missing ${name}`);
  }
  const downloaded = new Map();
  for (const name of ['deployment.tar', 'deployment-claim.json', 'receipt.json']) {
    downloaded.set(name, await download(`${base}/${name}`));
  }
  for (const [name, data] of downloaded) {
    const digest = createHash('sha256').update(data).digest('hex');
    if (digest !== assets.get(name).sha256) throw new Error(`public asset digest mismatch for ${name}`);
  }
  const receiptSums = (await download(`${base}/receipt.sha256`)).toString('utf8').trim();
  if (receiptSums !== `${assets.get('receipt.json').sha256}  receipt.json`) {
    throw new Error('public receipt.sha256 does not match receipt.json');
  }
  return {
    base_url: base,
    assets: [...assets.keys()],
    archive_sha256: assets.get('deployment.tar').sha256,
    receipt_sha256: assets.get('receipt.json').sha256,
  };
}

async function main() {
  const options = parseArgs(process.argv.slice(2));
  const assets = localAssets(options.evidence);
  for (const required of ['deployment.tar', 'deployment-claim.json', 'receipt.json', 'SHA256SUMS', 'release.md']) {
    if (!assets.has(required)) throw new Error(`evidence directory is missing ${required}`);
  }
  const claim = JSON.parse(readFileSync(join(options.evidence, 'deployment-claim.json'), 'utf8'));
  const receipt = JSON.parse(readFileSync(join(options.evidence, 'receipt.json'), 'utf8'));
  if (claim.commit_sha !== options.sha || receipt.source?.commit_sha !== options.sha) {
    throw new Error('evidence commit does not match --sha');
  }
  if (claim.release_tag !== options.tag || receipt.release_tag !== options.tag) {
    throw new Error('evidence release tag does not match --tag');
  }
  if (receipt.subject?.sha256 !== assets.get('deployment.tar').sha256) {
    throw new Error('receipt subject does not match deployment.tar');
  }
  if (receipt.code_sha256 !== claim.code_sha256) {
    throw new Error('receipt and claim code digests differ');
  }
  const existing = existingRelease(options);
  let state;
  if (existing) {
    assertExistingRelease(options, existing, assets);
    state = 'already_published';
  } else {
    const args = [
      'release',
      'create',
      options.tag,
      '--repo',
      options.repo,
      '--target',
      options.sha,
      '--title',
      options.title,
      '--notes-file',
      options.notes,
      '--prerelease',
    ];
    for (const asset of assets.values()) args.push(asset.path);
    gh(args);
    state = 'published';
  }
  const publicEvidence = await verifyPublic(options, assets);
  process.stdout.write(
    `${JSON.stringify({
      state,
      release_tag: options.tag,
      release_url: `https://github.com/${options.repo}/releases/tag/${options.tag}`,
      public: publicEvidence,
    })}\n`,
  );
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((error) => {
    process.stderr.write(`evidence publication failed: ${error.message}\n`);
    process.exit(1);
  });
}
