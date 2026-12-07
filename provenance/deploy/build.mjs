import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import {
  cpSync,
  existsSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  readlinkSync,
  realpathSync,
  renameSync,
  rmSync,
  statSync,
  symlinkSync,
  writeFileSync,
} from 'node:fs';
import { homedir, tmpdir } from 'node:os';
import { basename, dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  CLAIM_NAME,
  MAX_CLAIM_BYTES,
  computeCodeSha256,
  sha256File,
  sha256Hex,
  validateClaim,
} from './lib/claim.mjs';
import { readTar, writeTar } from './lib/tar.mjs';

const deployDir = dirname(fileURLToPath(import.meta.url));
const provenanceDir = dirname(deployDir);
const repoRoot = dirname(provenanceDir);

const EXCLUDED_DIRS = new Set([
  '.git',
  '.github',
  '.vercel',
  'coverage',
  'deploy',
  'dist',
  'docs',
  'fixtures',
  'node_modules',
  'test',
  'tests',
  '__tests__',
]);

const EXCLUDED_FILES = [
  /^\.env(?:\.|$)/,
  /^\.gitignore$/,
  /^\.npmrc$/,
  /^vercel\.json$/,
  /^npm-shrinkwrap\.json$/,
  /\.(?:log|md|tar|tgz)$/,
  /\.test\.[cm]?js$/,
  /\.spec\.[cm]?js$/,
  new RegExp(`^${CLAIM_NAME}$`),
];

function parseArgs(argv) {
  const options = {
    handler: join(provenanceDir, 'verify.mjs'),
    claim: null,
    out: join(deployDir, 'dist'),
  };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--handler') options.handler = args.shift();
    else if (arg === '--claim') options.claim = args.shift();
    else if (arg === '--out') options.out = args.shift();
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write(
        'usage: node build.mjs --claim <claim.json> [--handler <verify.mjs>] [--out <dir>]\n',
      );
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!options.handler || !options.claim || !options.out) {
    throw new Error('--handler, --claim and --out require values');
  }
  return options;
}

function canonicalPath(path) {
  let current = resolve(path);
  const tail = [];
  while (!existsSync(current)) {
    tail.unshift(basename(current));
    const parent = dirname(current);
    if (parent === current) break;
    current = parent;
  }
  return join(realpathSync(current), ...tail);
}

function assertSafeOutput(out) {
  const resolved = canonicalPath(out);
  if (resolved === resolve('/') || resolved === canonicalPath(repoRoot) ||
      resolved === canonicalPath(provenanceDir) || resolved === canonicalPath(deployDir)) {
    throw new Error(`refusing to replace unsafe output directory: ${resolved}`);
  }
  const insideRepo = !relative(canonicalPath(repoRoot), resolved).startsWith('..');
  const insideTmp = !relative(canonicalPath(tmpdir()), resolved).startsWith('..') ||
    !relative(canonicalPath('/tmp'), resolved).startsWith('..');
  if (!insideRepo && !insideTmp) {
    throw new Error('output directory must stay inside the repository or the system temp directory');
  }
}

function excludedFile(name) {
  return EXCLUDED_FILES.some((pattern) => pattern.test(name));
}

function copyRuntimeTree(sourceRoot, destination, top = '') {
  mkdirSync(destination, { recursive: true });
  const entries = readdirSync(join(sourceRoot, top), { withFileTypes: true }).sort((a, b) =>
    a.name < b.name ? -1 : a.name > b.name ? 1 : 0,
  );
  for (const entry of entries) {
    const rel = top ? join(top, entry.name) : entry.name;
    if (entry.isDirectory() && EXCLUDED_DIRS.has(entry.name)) continue;
    if (entry.isFile() && excludedFile(entry.name)) continue;
    const from = join(sourceRoot, rel);
    const to = join(destination, rel);
    if (entry.isSymbolicLink()) {
      const target = readlinkSync(from);
      if (target.startsWith('/') || target.split('/').includes('..')) {
        throw new Error(`unsafe symlink in runtime source: ${rel}`);
      }
      mkdirSync(dirname(to), { recursive: true });
      symlinkSync(target, to);
    } else if (entry.isDirectory()) {
      copyRuntimeTree(sourceRoot, destination, rel);
    } else if (entry.isFile()) {
      mkdirSync(dirname(to), { recursive: true });
      cpSync(from, to);
    } else {
      throw new Error(`unsupported runtime source entry: ${rel}`);
    }
  }
}

function readPackageJson(root) {
  const path = join(root, 'package.json');
  if (!existsSync(path)) return null;
  return JSON.parse(readFileSync(path, 'utf8'));
}

function installProductionDependencies(functionDir, packageJson) {
  const names = [
    ...Object.keys(packageJson?.dependencies ?? {}),
    ...Object.keys(packageJson?.optionalDependencies ?? {}),
  ];
  const lock = join(functionDir, 'package-lock.json');
  if (names.length === 0) {
    rmSync(lock, { force: true });
    return;
  }
  if (!existsSync(lock)) {
    throw new Error('production dependencies require provenance/package-lock.json');
  }
  const cache = join(homedir(), '.npm');
  const npmCli = process.env.npm_execpath;
  const command = npmCli ? process.execPath : 'npm';
  const commandArgs = npmCli ? [npmCli] : [];
  commandArgs.push('ci', '--omit=dev', '--ignore-scripts', '--no-audit', '--no-fund');
  const result = spawnSync(command, commandArgs, {
      cwd: functionDir,
      encoding: 'utf8',
      timeout: 10 * 60 * 1000,
      env: {
        PATH: process.env.PATH,
        HOME: homedir(),
        CI: '1',
        NODE_ENV: 'production',
        npm_config_cache: cache,
        npm_config_update_notifier: 'false',
        npm_config_fund: 'false',
        npm_config_audit: 'false',
      },
    },
  );
  if (result.status !== 0) {
    const detail = (result.stderr || result.stdout || '').slice(-4000);
    throw new Error(`npm ci failed for production dependencies\n${detail}`);
  }
  for (const path of [
    join(functionDir, 'node_modules', '.bin'),
    join(functionDir, 'node_modules', '.cache'),
    join(functionDir, 'node_modules', '.package-lock.json'),
  ]) {
    rmSync(path, { recursive: true, force: true });
  }
  rmSync(lock, { force: true });
  const natives = [];
  const walk = (dir) => {
    for (const entry of readdirSync(dir, { withFileTypes: true })) {
      const full = join(dir, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.isFile() && entry.name.endsWith('.node')) natives.push(relative(functionDir, full));
    }
  };
  if (existsSync(join(functionDir, 'node_modules'))) walk(join(functionDir, 'node_modules'));
  if (natives.length && !(process.platform === 'linux' && process.arch === 'x64')) {
    throw new Error(
      `native dependencies must be built on linux x64 for Vercel: ${natives.slice(0, 3).join(', ')}`,
    );
  }
}

function main() {
  const options = parseArgs(process.argv.slice(2));
  const handler = resolve(options.handler);
  const claimPath = resolve(options.claim);
  const out = resolve(options.out);
  assertSafeOutput(out);

  const rawClaim = readFileSync(claimPath, 'utf8');
  if (Buffer.byteLength(rawClaim, 'utf8') > MAX_CLAIM_BYTES) throw new Error('claim is too large');
  const claimInput = validateClaim(JSON.parse(rawClaim), rawClaim);

  const sourceRoot = dirname(handler);
  const temp = `${out}.tmp-${process.pid}-${randomBytes(6).toString('hex')}`;
  rmSync(out, { recursive: true, force: true });
  rmSync(temp, { recursive: true, force: true });
  if (!existsSync(handler) || !statSync(handler).isFile()) {
    throw new Error(`handler not found: ${handler}`);
  }
  mkdirSync(temp, { recursive: true });

  try {
    const outputDir = join(temp, '.vercel', 'output');
    const functionDir = join(outputDir, 'functions', 'api', 'v1', 'verify.func');
    mkdirSync(join(outputDir, 'static'), { recursive: true });
    copyRuntimeTree(sourceRoot, functionDir);
    cpSync(handler, join(functionDir, 'verify.mjs'));
    cpSync(join(provenanceDir, 'signing.mjs'), join(functionDir, 'signing.mjs'));
    cpSync(join(deployDir, 'runtime', 'server.mjs'), join(functionDir, 'server.mjs'));

    const packageJson = readPackageJson(functionDir);
    if (!packageJson) {
      writeFileSync(
        join(functionDir, 'package.json'),
        `${JSON.stringify(
          { name: 'capsulad-provenance-function', private: true, type: 'module' },
          null,
          2,
        )}\n`,
      );
    }
    installProductionDependencies(
      functionDir,
      packageJson ?? { dependencies: {} },
    );

    writeFileSync(
      join(functionDir, '.vc-config.json'),
      `${JSON.stringify(
        {
          runtime: 'nodejs22.x',
          handler: 'server.mjs',
          launcherType: 'Nodejs',
          shouldAddHelpers: true,
          supportsResponseStreaming: false,
          memory: 1024,
          maxDuration: 60,
        },
        null,
        2,
      )}\n`,
    );
    writeFileSync(
      join(outputDir, 'config.json'),
      `${JSON.stringify({ version: 3 }, null, 2)}\n`,
    );
    symlinkSync('verify.func', join(outputDir, 'functions', 'api', 'v1', 'deployment.func'), 'dir');

    const codeSha256 = computeCodeSha256(outputDir);
    const claim = validateClaim({ ...claimInput, code_sha256: codeSha256 });
    const claimText = `${JSON.stringify(claim, null, 2)}\n`;
    writeFileSync(join(functionDir, CLAIM_NAME), claimText);
    mkdirSync(join(outputDir, 'static', 'provenance'), { recursive: true });
    writeFileSync(join(outputDir, 'static', 'provenance', CLAIM_NAME), claimText);

    const archivePath = join(temp, 'deployment.tar');
    writeTar(temp, '.vercel', archivePath);
    const archived = readTar(archivePath);
    if (!archived.some((entry) => entry.path === '.vercel/output/config.json')) {
      throw new Error('archive is missing .vercel/output/config.json');
    }

    const archiveSha256 = sha256File(archivePath);
    const claimSha256 = sha256Hex(claimText);
    const archiveSize = statSync(archivePath).size;
    writeFileSync(join(temp, 'deployment-claim.json'), claimText);
    writeFileSync(
      join(temp, 'deployment.sha256'),
      `${archiveSha256}  deployment.tar\n`,
    );
    writeFileSync(join(temp, 'code.sha256'), `${codeSha256}  code_sha256\n`);
    writeFileSync(
      join(temp, 'build-summary.json'),
      `${JSON.stringify(
        {
          schema: 1,
          archive_name: 'deployment.tar',
          archive_sha256: archiveSha256,
          archive_size: archiveSize,
          code_sha256: codeSha256,
          claim_sha256: claimSha256,
          release_tag: claim.release_tag,
          canonical_url: claim.canonical_url,
          commit_sha: claim.commit_sha,
          toolchain: claim.toolchain,
          build_platform: `${process.platform}-${process.arch}`,
          entries: archived.length,
        },
        null,
        2,
      )}\n`,
    );

    rmSync(out, { recursive: true, force: true });
    renameSync(temp, out);
    process.stdout.write(
      `${JSON.stringify({
        out,
        archive_sha256: archiveSha256,
        code_sha256: codeSha256,
        claim_sha256: claimSha256,
      })}\n`,
    );
  } catch (error) {
    rmSync(temp, { recursive: true, force: true });
    throw error;
  }
}

try {
  main();
} catch (error) {
  process.stderr.write(`build failed: ${error.message}\n`);
  process.exit(1);
}
