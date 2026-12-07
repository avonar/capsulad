import { randomUUID } from 'node:crypto';
import { createServer } from 'node:http';
import { existsSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

export async function startLocalServer({ outputDir, host = '127.0.0.1', port = 0, signingKey } = {}) {
  const functionDir = join(
    resolve(outputDir),
    '.vercel',
    'output',
    'functions',
    'api',
    'v1',
    'verify.func',
  );
  const serverFile = join(functionDir, 'server.mjs');
  if (!existsSync(serverFile)) throw new Error(`missing packaged function: ${serverFile}`);
  const stamp = randomUUID();
  const module = await import(`${pathToFileURL(serverFile).href}?v=${stamp}`);
  let handler;
  if (signingKey !== undefined) {
    if (typeof module.createHandler !== 'function') {
      throw new Error('packaged function does not expose createHandler for an injected signer');
    }
    const signing = await import(
      `${pathToFileURL(join(functionDir, 'signing.mjs')).href}?v=${stamp}`
    );
    handler = module.createHandler({ signer: signing.loadResponseSigner(signingKey) });
  } else {
    handler = typeof module.createHandler === 'function'
      ? module.createHandler()
      : module.default;
  }
  if (typeof handler !== 'function') throw new Error('packaged function has no default handler');
  const server = createServer((req, res) => {
    Promise.resolve(handler(req, res)).catch(() => {
      if (!res.headersSent) {
        res.writeHead(500, { 'content-type': 'application/json' });
        res.end('{"status":"unavailable"}');
      } else if (!res.writableEnded) {
        res.end();
      }
    });
  });
  await new Promise((resolveListen, reject) => {
    server.once('error', reject);
    server.listen(port, host, resolveListen);
  });
  const address = server.address();
  return {
    server,
    baseUrl: `http://${host}:${address.port}`,
    close: () =>
      new Promise((resolveClose, reject) =>
        server.close((error) => (error ? reject(error) : resolveClose())),
      ),
  };
}

function parseArgs(argv) {
  const options = { outputDir: null, host: '127.0.0.1', port: 0 };
  const args = [...argv];
  while (args.length) {
    const arg = args.shift();
    if (arg === '--dir') options.outputDir = args.shift();
    else if (arg === '--host') options.host = args.shift();
    else if (arg === '--port') options.port = Number(args.shift());
    else if (arg === '--help' || arg === '-h') {
      process.stdout.write('usage: node serve-local.mjs --dir <built-output-dir>\n');
      process.exit(0);
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!options.outputDir) throw new Error('--dir is required');
  return options;
}

if (process.argv[1] && resolve(process.argv[1]) === resolve(fileURLToPath(import.meta.url))) {
  startLocalServer(parseArgs(process.argv.slice(2)))
    .then(({ baseUrl }) => {
      process.stdout.write(`${JSON.stringify({ base_url: baseUrl })}\n`);
    })
    .catch((error) => {
      process.stderr.write(`local server failed: ${error.message}\n`);
      process.exit(1);
    });
}
