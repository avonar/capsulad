// Response signing shared by the production wrapper and the deploy tooling.
//
// Wire format, matched by the Go client and the smoke verifier:
// - X-Capsulad-Provenance-Signature: unpadded Base64url ECDSA ASN.1 DER
//   signature of SHA-384 over the exact UTF-8 response body bytes.
// - X-Capsulad-Provenance-Nonce: 32 random bytes as unpadded Base64url. A
//   valid request nonce is echoed as the `nonce` field in the signed JSON.
//
// The production private key is a Vercel Production runtime secret only. It is
// supplied as standard Base64 PKCS#8 DER (EC P-384). This module never reads a
// key from disk and never includes key material in an error message.

import { createPrivateKey, createPublicKey, randomBytes, sign, verify } from 'node:crypto';

export const SIGNATURE_HEADER = 'x-capsulad-provenance-signature';
export const NONCE_HEADER = 'x-capsulad-provenance-nonce';
export const SIGNING_ALGORITHM = 'ecdsa-p384-sha384';
export const SIGNING_KEY_ENV = 'PROVENANCE_RESPONSE_SIGNING_KEY';

const NONCE_BYTES = 32;
const NONCE_PATTERN = /^[A-Za-z0-9_-]{43}$/;
const BASE64_PATTERN = /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/;
const BASE64URL_PATTERN = /^[A-Za-z0-9_-]+$/;
const P384_CURVES = new Set(['secp384r1', '1.3.132.0.34']);

export class SigningConfigError extends Error {
  constructor(message) {
    super(message);
    this.name = 'SigningConfigError';
  }
}

function assertP384(key, label) {
  if (key.asymmetricKeyType !== 'ec') {
    throw new SigningConfigError(`${label} must be an EC key`);
  }
  const curve = key.asymmetricKeyDetails?.namedCurve;
  if (!P384_CURVES.has(curve)) {
    throw new SigningConfigError(`${label} must use the P-384 curve`);
  }
  return key;
}

function signerForKey(privateKey) {
  const publicKey = assertP384(createPublicKey(privateKey), 'signing public key');
  return {
    algorithm: SIGNING_ALGORITHM,
    publicKeyPem: publicKey.export({ type: 'spki', format: 'pem' }),
    sign(bytes) {
      return sign('sha384', toBytes(bytes), {
        key: privateKey,
        dsaEncoding: 'der',
      }).toString('base64url');
    },
  };
}

function toBytes(value) {
  if (Buffer.isBuffer(value)) return value;
  if (value instanceof Uint8Array) return Buffer.from(value);
  return Buffer.from(String(value), 'utf8');
}

export function loadResponseSigner(privateKeyBase64) {
  if (typeof privateKeyBase64 !== 'string' || privateKeyBase64.length === 0) {
    throw new SigningConfigError('response signing key is missing');
  }
  const value = privateKeyBase64.trim();
  if (value.length === 0 || /\s/.test(value) || !BASE64_PATTERN.test(value)) {
    throw new SigningConfigError('response signing key is not standard Base64');
  }
  const der = Buffer.from(value, 'base64');
  if (der.length === 0 || der.toString('base64') !== value) {
    throw new SigningConfigError('response signing key is not canonical Base64');
  }
  let privateKey;
  try {
    privateKey = createPrivateKey({ key: der, format: 'der', type: 'pkcs8' });
  } catch {
    throw new SigningConfigError('response signing key is not a PKCS#8 private key');
  }
  assertP384(privateKey, 'response signing key');
  return signerForKey(privateKey);
}

export function loadResponseSignerFromEnv(env = process.env) {
  const value = env?.[SIGNING_KEY_ENV];
  if (value === undefined || value === null || value === '') return null;
  if (typeof value !== 'string') {
    throw new SigningConfigError('response signing key is not a string');
  }
  return loadResponseSigner(value);
}

export function loadPublicKey(publicKeyPem) {
  if (typeof publicKeyPem !== 'string' || !publicKeyPem.includes('BEGIN PUBLIC KEY')) {
    throw new SigningConfigError('verification key must be an SPKI PEM public key');
  }
  let key;
  try {
    key = createPublicKey(publicKeyPem);
  } catch {
    throw new SigningConfigError('verification key is not a valid SPKI public key');
  }
  return assertP384(key, 'verification key');
}

export function verifyResponseSignature(publicKey, bodyBytes, encodedSignature) {
  if (typeof encodedSignature !== 'string' || !BASE64URL_PATTERN.test(encodedSignature)) {
    return false;
  }
  const signature = Buffer.from(encodedSignature, 'base64url');
  if (signature.length === 0 || signature.toString('base64url') !== encodedSignature) {
    return false;
  }
  try {
    return verify('sha384', toBytes(bodyBytes), {
      key: publicKey,
      dsaEncoding: 'der',
    }, signature);
  } catch {
    return false;
  }
}

export function newNonce() {
  return randomBytes(NONCE_BYTES).toString('base64url');
}

export function isValidNonce(value) {
  if (typeof value !== 'string' || !NONCE_PATTERN.test(value)) return false;
  const bytes = Buffer.from(value, 'base64url');
  return bytes.length === NONCE_BYTES && bytes.toString('base64url') === value;
}

// Sign a JSON response body once, at the writer that produces the exact bytes.
// The two non-streaming writers (verify.mjs send and the deployment wrapper
// sendJson) use this helper instead of patching Node response methods.
export function signJsonBody(signer, body) {
  const payload = Buffer.from(JSON.stringify(body), 'utf8');
  return {
    payload,
    signature: signer ? signer.sign(payload) : null,
  };
}
