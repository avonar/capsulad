// Live smoke test for the provenance verifier. This is not part of `npm test`
// because it uses the public network.
//
// Sources exercised:
// - GitHub REST attestations API:
//   https://api.github.com/repos/m4l3vich/capsulad/attestations/sha256:<digest>
// - Sigstore public-good TUF: https://tuf-repo-cdn.sigstore.dev (default)
// - GitHub private Sigstore TUF: https://tuf-repo.github.com
//   with the pinned bootstrap root in ../github-tuf-root.json
// - Fixtures: the published m4l3vich/capsulad app release and the GitHub CLI
//   test bundles under https://github.com/cli/cli/tree/trunk/pkg/cmd/attestation/test/data
//
// Run from provenance/: `node test/live-smoke.mjs` or
// `npm run smoke:live`. Set PROVENANCE_GITHUB_TOKEN to raise the GitHub REST
// rate limit; the token is never printed.

import { readFileSync } from 'node:fs';
import { PassThrough } from 'node:stream';

import handler from '../verify.mjs';

const APPS_DIGEST = 'b86a59f42d10d6fdb7d744e30ebc08e68259b61b5aa62bf716bc183eef1e390a';
const SHARED_APP_DIGEST = 'aba36192427c5838414699c775f25429d44933ebf36fc04490445cafd1131469';
const PRIVATE_DIGEST = 'ae57936def59bc4c75edd3a837d89bcefc6d3a5e31d55a6fa7a71624f92c3c3b';
const REUSABLE_DIGEST = '49a3aa6075e0f49f82843e74b5baa614ad2a588e6675612bf108a0a008c5ac25';

function fixture(name) {
  return JSON.parse(readFileSync(new URL(`../fixtures/${name}`, import.meta.url), 'utf8'));
}

const privateBundle = JSON.parse(
  readFileSync(new URL('../fixtures/github-private-bundle.jsonl', import.meta.url), 'utf8').trim(),
);
const reusableBundle = fixture('reusable-workflow-bundle.json');

async function call(body) {
  const req = new PassThrough();
  req.method = 'POST';
  req.url = '/api/v1/verify';
  req.headers = {};
  req.body = body;
  const res = {
    statusCode: 0,
    headers: {},
    setHeader(name, value) {
      this.headers[name] = value;
    },
    end(bytes) {
      this.body = bytes.toString();
    },
  };
  await handler(req, res);
  return { http: res.statusCode, body: JSON.parse(res.body) };
}

const checks = [
  {
    name: 'first_party_app published gnu app archive',
    request: { kind: 'first_party_app', sha256: APPS_DIGEST },
    expect: {
      http: 200,
      status: 'verified',
      repository_id: '1454367395',
      workflow_ref: 'refs/tags/apps-20261123',
    },
  },
  {
    name: 'first_party_app shared GNU/musl digest (Simon)',
    request: { kind: 'first_party_app', sha256: SHARED_APP_DIGEST },
    expect: {
      http: 200,
      status: 'verified',
      repository_id: '1454367395',
      workflow_ref: 'refs/tags/apps-20261123',
    },
  },
  {
    name: 'first_party_app unknown digest',
    request: { kind: 'first_party_app', sha256: '0'.repeat(64) },
    expect: { http: 200, status: 'not_found' },
  },
  {
    name: 'github_attestation private Sigstore instance',
    request: {
      kind: 'github_attestation',
      sha256: PRIVATE_DIGEST,
      repository: 'actions/attest-demo',
      workflow: '.github/workflows/build-python.yml@refs/heads/main',
      bundle: JSON.stringify(privateBundle),
    },
    expect: {
      http: 200,
      status: 'verified',
      repository: 'actions/attest-demo',
      repository_id: '763287532',
      workflow_ref: 'refs/heads/main',
    },
  },
  {
    name: 'github_attestation reusable workflow signer',
    request: {
      kind: 'github_attestation',
      sha256: REUSABLE_DIGEST,
      repository: 'malancas/attest-demo',
      workflow: '.github/workflows/shared.yml@refs/heads/main',
      bundle: JSON.stringify(reusableBundle),
    },
    expect: {
      http: 200,
      status: 'verified',
      repository: 'malancas/attest-demo',
      repository_id: '804070735',
      workflow_ref: 'refs/heads/main',
    },
  },
];

let failed = false;
for (const check of checks) {
  const result = await call(check.request);
  const mismatches = Object.entries(check.expect).filter(([key, value]) => {
    const actual = key === 'http' ? result.http : result.body[key];
    return actual !== value;
  });
  if (mismatches.length > 0) failed = true;
  process.stdout.write(
    `${mismatches.length === 0 ? 'PASS' : 'FAIL'} ${check.name}\n` +
      `  HTTP ${result.http} ${JSON.stringify(result.body)}\n`,
  );
}

if (failed) process.exitCode = 1;
