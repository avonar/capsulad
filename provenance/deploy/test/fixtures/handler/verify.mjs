import { NONCE_HEADER, SIGNATURE_HEADER, signJsonBody } from './signing.mjs';

const NONCE_PATTERN = /^[A-Za-z0-9_-]{43}$/;

function requestNonce(req) {
  const raw = req.headers?.[NONCE_HEADER];
  if (raw === undefined) return { nonce: null };
  return { nonce: typeof raw === 'string' && NONCE_PATTERN.test(raw) ? raw : undefined };
}

function send(req, res, signer, status, body, nonce) {
  const { payload, signature } = signJsonBody(signer, nonce ? { ...body, nonce } : body);
  res.statusCode = status;
  res.setHeader('content-type', 'application/json');
  res.setHeader('content-length', String(payload.length));
  if (signature) res.setHeader(SIGNATURE_HEADER, signature);
  res.end(req.method === 'HEAD' ? undefined : payload);
}

export function createHandler({ signer = null } = {}) {
  return async function handler(req, res) {
    const { nonce } = requestNonce(req);
    if (nonce === undefined) {
      send(req, res, signer, 400, { status: 'invalid_request', detail: 'invalid nonce' }, null);
      return;
    }
    if (req.method !== 'POST') {
      send(req, res, signer, 405, { status: 'method_not_allowed' }, nonce);
      return;
    }
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    let body;
    try {
      body = JSON.parse(Buffer.concat(chunks).toString('utf8'));
    } catch {
      body = null;
    }
    if (!body || typeof body !== 'object' || typeof body.kind !== 'string' ||
        typeof body.sha256 !== 'string' || !/^[0-9a-f]{64}$/.test(body.sha256) ||
        (body.kind === 'github_attestation' && !body.bundle)) {
      send(req, res, signer, 400, { status: 'invalid_request' }, nonce);
      return;
    }
    send(req, res, signer, 200, {
      status: 'not_found',
      sha256: body.sha256,
      detail: 'fixture',
    }, nonce);
  };
}

export default createHandler();
