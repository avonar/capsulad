import { readFileSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { makeClaim } from './lib/claim.mjs';

const deployDir = dirname(fileURLToPath(import.meta.url));

function parseArgs(argv) {
  let out = null;
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--out') out = args.shift();
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write('usage: node claim-from-env.mjs --out <claim.json>\n');
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!out) throw new Error('--out is required');
  return { out: resolve(out) };
}

function required(name) {
  const value = process.env[name];
  if (!value) throw new Error(`missing required environment variable: ${name}`);
  return value;
}

function main() {
  const { out } = parseArgs(process.argv.slice(2));
  const packageJson = JSON.parse(readFileSync(join(deployDir, 'package.json'), 'utf8'));
  const vercelCli = packageJson.devDependencies?.vercel ?? packageJson.dependencies?.vercel;
  if (!vercelCli) throw new Error('deploy package must pin the vercel CLI');
  const claim = makeClaim({
    repository: required('PROVENANCE_REPOSITORY'),
    repositoryId: required('PROVENANCE_REPOSITORY_ID'),
    commitSha: required('PROVENANCE_COMMIT_SHA'),
    commitRef: required('PROVENANCE_COMMIT_REF'),
    commitTimeUnix: required('PROVENANCE_COMMIT_TIME'),
    workflow: required('PROVENANCE_WORKFLOW'),
    runId: required('PROVENANCE_RUN_ID'),
    attempt: required('PROVENANCE_RUN_ATTEMPT'),
    canonicalUrl: required('PROVENANCE_CANONICAL_URL'),
    releaseTag: required('PROVENANCE_RELEASE_TAG'),
    node: process.versions.node,
    vercelCli,
  });
  writeFileSync(out, `${JSON.stringify(claim, null, 2)}\n`);
  process.stdout.write(`${out}\n`);
}

try {
  main();
} catch (error) {
  process.stderr.write(`claim generation failed: ${error.message}\n`);
  process.exit(1);
}
