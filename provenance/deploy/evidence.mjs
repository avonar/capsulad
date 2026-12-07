import { createHash } from 'node:crypto';
import {
  cpSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { sha256File, validateClaim } from './lib/claim.mjs';

const deployDir = dirname(fileURLToPath(import.meta.url));

const ASSETS = [
  'deployment.tar',
  'deployment-claim.json',
  'deployment.sha256',
  'code.sha256',
  'build-summary.json',
  'receipt.json',
  'release.md',
];

function parseArgs(argv) {
  const options = { dist: join(deployDir, 'dist'), out: null };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--dist') options.dist = args.shift();
    else if (arg === '--out') options.out = args.shift();
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write('usage: node evidence.mjs --dist <dir> [--out <dir>]\n');
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  options.dist = resolve(options.dist);
  options.out = resolve(options.out ?? join(options.dist, 'evidence'));
  return options;
}

function shortSha(sha) {
  return sha.slice(0, 12);
}

function observation(smoke) {
  return {
    base_url: smoke.base_url,
    metadata: smoke.metadata,
    checks: smoke.checks,
    responses: smoke.responses,
  };
}

function releaseNotes(receipt) {
  const deployment = receipt.deployment;
  return `# capsulad provenance deployment ${shortSha(receipt.source.commit_sha)}

Public evidence for the capsulad provenance verifier deployment.

- Repository: https://github.com/${receipt.source.repository}
- Commit: \`${receipt.source.commit_sha}\` (${receipt.source.commit_ref})
- Workflow run: ${receipt.source.workflow_run_url}
- Vercel deployment: ${deployment.id ?? 'unavailable in CLI output'}
- Immutable deployment URL: ${deployment.immutable_url}
- Production URL: ${deployment.canonical_url}
- Archive: \`deployment.tar\`
- Archive SHA-256: \`${receipt.subject.sha256}\`
- Code SHA-256: \`${receipt.code_sha256}\`
- Build node: \`${receipt.toolchain.node}\`; Vercel CLI: \`${receipt.toolchain.vercel_cli}\`; runtime: \`${receipt.toolchain.target}\`

## Verify

\`\`\`sh
curl -fsSLLO https://github.com/${receipt.source.repository}/releases/download/${receipt.release_tag}/deployment.tar
curl -fsSLLO https://github.com/${receipt.source.repository}/releases/download/${receipt.release_tag}/SHA256SUMS
curl -fsSLLO https://github.com/${receipt.source.repository}/releases/download/${receipt.release_tag}/receipt.json
sha256sum --ignore-missing -c SHA256SUMS
gh attestation verify deployment.tar --repo ${receipt.source.repository} \
  --signer-workflow ${receipt.source.repository}/${receipt.source.workflow} \
  --source-digest ${receipt.source.commit_sha} \
  --deny-self-hosted-runners
gh attestation verify receipt.json --repo ${receipt.source.repository} \
  --signer-workflow ${receipt.source.repository}/${receipt.source.workflow} \
  --source-digest ${receipt.source.commit_sha} \
  --deny-self-hosted-runners
curl -fsS https://${new URL(deployment.canonical_url).host}/api/v1/deployment
\`\`\`

Compare these commands, the workflow path and the commit with the workflow checked into the repository before executing them. Do not run commands supplied by this evidence host without checking them against the source repository.

## Scope

The receipt links the GitHub commit and workflow run to the Vercel deployment ID and to responses observed from the immutable deployment URL and the production URL before this release was published. It is build and deployment provenance only. It does not attest remote runtime behavior, Vercel platform or CDN integrity, TLS termination, GitHub account identity beyond the published Sigstore attestation, or GitHub availability during a verification request.
`;
}

function main() {
  const options = parseArgs(process.argv.slice(2));
  const summary = JSON.parse(readFileSync(join(options.dist, 'build-summary.json'), 'utf8'));
  const record = JSON.parse(readFileSync(join(options.dist, 'deployment-record.json'), 'utf8'));
  const claimText = readFileSync(join(options.dist, 'deployment-claim.json'), 'utf8');
  const claim = validateClaim(JSON.parse(claimText), claimText);
  const archivePath = join(options.dist, 'deployment.tar');
  const archiveSha256 = sha256File(archivePath);
  if (archiveSha256 !== summary.archive_sha256) {
    throw new Error('archive digest does not match build summary');
  }
  if (record.claim.code_sha256 !== claim.code_sha256) {
    throw new Error('record and claim code digests differ');
  }
  if (record.deployment.canonical_url !== claim.canonical_url) {
    throw new Error('record and claim canonical origins differ');
  }
  const pre = record.smoke.pre_promotion;
  const post = record.smoke.post_promotion;
  const claimSha256 = createHash('sha256').update(claimText).digest('hex');
  if (post.metadata.source.commit_sha !== claim.commit_sha ||
      post.metadata.build.code_sha256 !== claim.code_sha256) {
    throw new Error('production observation does not match the claimed source and code');
  }
  if (pre.metadata.build.code_sha256 !== claim.code_sha256) {
    throw new Error('immutable observation does not match the claimed code');
  }
  if (pre.metadata.build.claim_sha256 !== claimSha256 ||
      post.metadata.build.claim_sha256 !== claimSha256) {
    throw new Error('observed claim digest does not match the exact claim being published');
  }
  if (pre.metadata.deployment?.observed_host !== new URL(pre.base_url).host) {
    throw new Error('immutable observation came from an unexpected host');
  }
  if (post.metadata.deployment?.observed_host !== new URL(post.base_url).host) {
    throw new Error('production observation came from an unexpected host');
  }

  const receipt = {
    schema: 1,
    subject: {
      name: 'deployment.tar',
      sha256: archiveSha256,
      size: statSync(archivePath).size,
    },
    release_tag: claim.release_tag,
    claim_sha256: claimSha256,
    code_sha256: claim.code_sha256,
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
    deployment: {
      ...record.deployment,
      project: claim.project,
      command: 'vercel deploy --prebuilt --prod --skip-domain; vercel promote',
      id_available: Boolean(record.deployment.id),
      id_source: record.deployment.id ? 'vercel_cli_json' : 'unavailable',
    },
    toolchain: claim.toolchain,
    observations: {
      pre_promotion: observation(pre),
      post_promotion: observation(post),
    },
    scope: {
      runtime_attestation: false,
      attests: [
        'the deployable archive digest and the code and Build Output configuration it contains',
        'the GitHub commit, repository and workflow run that produced the archive',
        'the Vercel deployment URL and ID reported by the Vercel CLI, and the response bodies observed from the immutable URL and the production URL',
      ],
      does_not_attest: [
        'runtime execution, behavior or isolation of the deployed function',
        'Vercel platform, CDN or TLS integrity',
        'GitHub account identity beyond the published Sigstore attestation',
        'GitHub availability during verification requests',
      ],
    },
    generated_at_unix_ms: Date.now(),
  };

  rmSync(options.out, { recursive: true, force: true });
  mkdirSync(options.out, { recursive: true });
  for (const name of [
    'deployment.tar',
    'deployment-claim.json',
    'deployment.sha256',
    'code.sha256',
    'build-summary.json',
  ]) {
    cpSync(join(options.dist, name), join(options.out, name));
  }
  writeFileSync(join(options.out, 'receipt.json'), `${JSON.stringify(receipt, null, 2)}\n`);
  writeFileSync(
    join(options.out, 'receipt.sha256'),
    `${sha256File(join(options.out, 'receipt.json'))}  receipt.json\n`,
  );
  writeFileSync(join(options.out, 'release.md'), releaseNotes(receipt));
  const sums = ASSETS.filter((name) => readdirSync(options.out).includes(name))
    .sort()
    .map((name) => `${sha256File(join(options.out, name))}  ${name}`)
    .join('\n');
  writeFileSync(join(options.out, 'SHA256SUMS'), `${sums}\n`);
  process.stdout.write(
    `${JSON.stringify({
      out: options.out,
      release_tag: claim.release_tag,
      receipt_sha256: sha256File(join(options.out, 'receipt.json')),
      archive_sha256: archiveSha256,
    })}\n`,
  );
}

try {
  main();
} catch (error) {
  process.stderr.write(`evidence generation failed: ${error.message}\n`);
  process.exit(1);
}
