import assert from 'node:assert/strict';
import { generateKeyPairSync } from 'node:crypto';
import test from 'node:test';

import {
  NONCE_HEADER,
  SIGNING_KEY_ENV,
  SIGNATURE_HEADER,
  SigningConfigError,
  isValidNonce,
  loadPublicKey,
  loadResponseSigner,
  loadResponseSignerFromEnv,
  newNonce,
  signJsonBody,
  verifyResponseSignature,
} from '../signing.mjs';

function keyPair() {
  const { privateKey, publicKey } = generateKeyPairSync('ec', { namedCurve: 'P-384' });
  return {
    privateKey: privateKey.export({ type: 'pkcs8', format: 'der' }).toString('base64'),
    publicKeyPem: publicKey.export({ type: 'spki', format: 'pem' }),
  };
}

test('response signatures cover the exact body bytes', () => {
  const { privateKey, publicKeyPem } = keyPair();
  const signer = loadResponseSigner(privateKey);
  const publicKey = loadPublicKey(publicKeyPem);
  const body = Buffer.from('{"status":"verified","nonce":"abc"}', 'utf8');
  const signature = signer.sign(body);
  assert.match(signature, /^[A-Za-z0-9_-]+$/);
  assert.ok(verifyResponseSignature(publicKey, body, signature));
  assert.ok(!verifyResponseSignature(publicKey, Buffer.from(`${body} `), signature));
  assert.ok(!verifyResponseSignature(publicKey, body, `${signature.slice(0, -2)}AA`));
  assert.ok(!verifyResponseSignature(publicKey, body, `${signature}=`));
  assert.ok(!verifyResponseSignature(publicKey, body, ''));
});

test('nonce values are canonical 32-byte unpadded base64url', () => {
  const nonce = newNonce();
  assert.equal(nonce.length, 43);
  assert.ok(isValidNonce(nonce));
  assert.ok(!isValidNonce(`${nonce}=`));
  assert.ok(!isValidNonce(nonce.slice(0, -1)));
  assert.ok(!isValidNonce('a'.repeat(43)));
  assert.ok(!isValidNonce(`${nonce.slice(0, 42)}+`));
  assert.ok(!isValidNonce(`${nonce.slice(0, 42)}=`));
  assert.ok(!isValidNonce(42));
  assert.ok(!isValidNonce(undefined));
});

test('missing signing key is absent, invalid keys fail closed', () => {
  assert.equal(loadResponseSignerFromEnv({}), null);
  assert.equal(loadResponseSignerFromEnv({ [SIGNING_KEY_ENV]: '' }), null);
  assert.throws(() => loadResponseSigner(''), SigningConfigError);
  assert.throws(() => loadResponseSigner('not base64!'), SigningConfigError);
  assert.throws(() => loadResponseSigner('aGVsbG8='), SigningConfigError);
  const malformed = '-----BEGIN PRIVATE KEY-----';
  assert.throws(
    () => loadResponseSigner(malformed),
    (error) => error instanceof SigningConfigError && !error.message.includes(malformed),
  );
});

test('only EC P-384 keys are accepted', () => {
  const p256 = generateKeyPairSync('ec', { namedCurve: 'P-256' });
  const p256Der = p256.privateKey.export({ type: 'pkcs8', format: 'der' }).toString('base64');
  assert.throws(() => loadResponseSigner(p256Der), /P-384/);
  const rsa = generateKeyPairSync('rsa', { modulusLength: 2048 });
  const rsaDer = rsa.privateKey.export({ type: 'pkcs8', format: 'der' }).toString('base64');
  assert.throws(() => loadResponseSigner(rsaDer), /EC key/);
  assert.throws(
    () => loadPublicKey(rsa.publicKey.export({ type: 'spki', format: 'pem' })),
    /EC key/,
  );
});

test('signJsonBody signs the exact serialized JSON bytes', () => {
  const { privateKey, publicKeyPem } = keyPair();
  const signer = loadResponseSigner(privateKey);
  const publicKey = loadPublicKey(publicKeyPem);
  const { payload, signature } = signJsonBody(signer, { status: 'unavailable' });
  assert.equal(payload.toString('utf8'), '{"status":"unavailable"}');
  assert.ok(verifyResponseSignature(publicKey, payload, signature));
  assert.ok(!verifyResponseSignature(publicKey, Buffer.from('{"status":"verified"}'), signature));
  const unsigned = signJsonBody(null, { status: 'unavailable' });
  assert.equal(unsigned.signature, null);
  assert.deepEqual(unsigned.payload, payload);
  assert.equal(NONCE_HEADER, 'x-capsulad-provenance-nonce');
  assert.equal(SIGNATURE_HEADER, 'x-capsulad-provenance-signature');
});
