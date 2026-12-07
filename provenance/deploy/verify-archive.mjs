import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { CLAIM_NAME, computeCodeSha256, sha256File, validateClaim } from './lib/claim.mjs';
import { extractTar, readTar } from './lib/tar.mjs';

const REQUIRED = [
  '.vercel/output/config.json',
  '.vercel/output/functions/api/v1/verify.func/.vc-config.json',
  '.vercel/output/functions/api/v1/verify.func/server.mjs',
  '.vercel/output/functions/api/v1/verify.func/signing.mjs',
  '.vercel/output/functions/api/v1/verify.func/verify.mjs',
  `.vercel/output/functions/api/v1/verify.func/${CLAIM_NAME}`,
  '.vercel/output/static/provenance/deployment-claim.json',
];

const FORBIDDEN = /(^|\/)(?:\.env[^/]*|\.npmrc|\.git|id_rsa|id_ed25519|\.cache)(?:\/|$)|(?:\.pem|\.key|\.p12|\.pfx)$/;

function parseArgs(argv) {
  const options = { archive: null, claim: null, extract: null, expectSha: null };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--archive') options.archive = args.shift();
    else if (arg === '--claim') options.claim = args.shift();
    else if (arg === '--extract') options.extract = args.shift();
    else if (arg === '--expect-sha') options.expectSha = args.shift();
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write(
        'usage: node verify-archive.mjs --archive <deployment.tar> [--claim <claim.json>] [--extract <dir>] [--expect-sha <hex>]\n',
      );
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!options.archive) throw new Error('--archive is required');
  return options;
}

function main() {
  const options = parseArgs(process.argv.slice(2));
  const archiveSha256 = sha256File(options.archive);
  if (options.expectSha && options.expectSha !== archiveSha256) {
    throw new Error(`archive digest mismatch: expected ${options.expectSha}, got ${archiveSha256}`);
  }
  const entries = readTar(options.archive);
  const seen = new Set();
  for (const entry of entries) {
    if (seen.has(entry.path)) throw new Error(`duplicate archive path: ${entry.path}`);
    seen.add(entry.path);
    if (entry.path.includes('\\')) throw new Error(`backslash in archive path: ${entry.path}`);
    if (FORBIDDEN.test(entry.path)) throw new Error(`forbidden archive path: ${entry.path}`);
    if (entry.mtime !== 0 || entry.uid !== 0 || entry.gid !== 0) {
      throw new Error(`non-normalized tar metadata: ${entry.path}`);
    }
    if (entry.type === 'dir' && entry.mode !== 0o755) {
      throw new Error(`directory mode must be 0755: ${entry.path}`);
    }
    if (entry.type === 'file' && entry.mode !== 0o644) {
      throw new Error(`file mode must be 0644: ${entry.path}`);
    }
    if (entry.path !== '.vercel' && !entry.path.startsWith('.vercel/')) {
      throw new Error(`unexpected top-level archive path: ${entry.path}`);
    }
  }
  for (const path of REQUIRED) {
    if (!seen.has(path)) throw new Error(`archive is missing ${path}`);
  }
  const link = entries.find((entry) => entry.path.endsWith('/api/v1/deployment.func'));
  if (!link || link.type !== 'symlink' || link.linkname !== 'verify.func') {
    throw new Error('deployment.func must symlink to verify.func');
  }

  const extractDir = options.extract ?? mkdtempSync(join(tmpdir(), 'provenance-archive-'));
  const cleanup = options.extract ? false : true;
  try {
    extractTar(options.archive, extractDir);
    const outputDir = join(extractDir, '.vercel', 'output');
    const config = JSON.parse(readFileSync(join(outputDir, 'config.json'), 'utf8'));
    if (config.version !== 3) throw new Error('config.json must use Build Output version 3');
    const vc = JSON.parse(
      readFileSync(
        join(outputDir, 'functions', 'api', 'v1', 'verify.func', '.vc-config.json'),
        'utf8',
      ),
    );
    if (vc.runtime !== 'nodejs22.x' || vc.handler !== 'server.mjs' ||
        vc.launcherType !== 'Nodejs' || vc.shouldAddHelpers !== true) {
      throw new Error('unexpected function runtime configuration');
    }
    const codeSha256 = computeCodeSha256(outputDir);
    const claimPath = join(outputDir, 'functions', 'api', 'v1', 'verify.func', CLAIM_NAME);
    const claimText = readFileSync(claimPath, 'utf8');
    const claim = validateClaim(JSON.parse(claimText), claimText);
    if (claim.code_sha256 !== codeSha256) {
      throw new Error('claim code_sha256 does not match archived code and configuration');
    }
    if (options.claim) {
      const external = readFileSync(options.claim, 'utf8');
      if (external !== claimText) throw new Error('external claim differs from archived claim');
    }
    process.stdout.write(
      `${JSON.stringify({
        archive: options.archive,
        archive_sha256: archiveSha256,
        code_sha256: codeSha256,
        entries: entries.length,
        extracted: options.extract ?? null,
      })}\n`,
    );
  } finally {
    if (cleanup) rmSync(extractDir, { recursive: true, force: true });
  }
}

try {
  main();
} catch (error) {
  process.stderr.write(`archive verification failed: ${error.message}\n`);
  process.exit(1);
}
