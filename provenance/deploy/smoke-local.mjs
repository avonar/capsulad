import { createHash, generateKeyPairSync } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { POSITIVE_FIXTURE_SHA256, runChecks } from './lib/smoke.mjs';
import { startLocalServer } from './serve-local.mjs';

function parseArgs(argv) {
  const options = {
    outputDir: null,
    claim: null,
    fixtureSha256: POSITIVE_FIXTURE_SHA256,
    attempts: 6,
    delayMs: 5_000,
    live: true,
  };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--dir') options.outputDir = args.shift();
    else if (arg === '--claim') options.claim = args.shift();
    else if (arg === '--fixture-sha') options.fixtureSha256 = args.shift();
    else if (arg === '--attempts') options.attempts = Number(args.shift());
    else if (arg === '--delay-ms') options.delayMs = Number(args.shift());
    else if (arg === '--contract-only') options.live = false;
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write(
        'usage: node smoke-local.mjs --dir <built-output-dir> [--claim <claim.json>] [--fixture-sha <hex>]\n',
      );
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!options.outputDir) throw new Error('--dir is required');
  options.outputDir = resolve(options.outputDir);
  options.claim = options.claim ?? join(options.outputDir, 'deployment-claim.json');
  return options;
}

async function main() {
  const options = parseArgs(process.argv.slice(2));
  const claimText = readFileSync(options.claim, 'utf8');
  const claim = JSON.parse(claimText);
  const { privateKey, publicKey } = generateKeyPairSync('ec', { namedCurve: 'P-384' });
  const signingKey = privateKey.export({ type: 'pkcs8', format: 'der' }).toString('base64');
  const publicKeyPem = publicKey.export({ type: 'spki', format: 'pem' });
  const local = await startLocalServer({ outputDir: options.outputDir, signingKey });
  try {
    const result = await runChecks({
      baseUrl: local.baseUrl,
      expected: {
        commitSha: claim.commit_sha,
        codeSha256: claim.code_sha256,
        claimSha256: createHash('sha256').update(claimText).digest('hex'),
        canonicalUrl: claim.canonical_url,
      },
      fixtureSha256: options.fixtureSha256,
      retry: { attempts: options.attempts, delayMs: options.delayMs },
      live: options.live,
      publicKey: publicKeyPem,
    });
    process.stdout.write(`${JSON.stringify({ ...result, mode: 'local' })}\n`);
  } finally {
    await local.close();
  }
}

main().catch((error) => {
  process.stderr.write(`local smoke failed: ${error.message}\n`);
  process.exit(1);
});
