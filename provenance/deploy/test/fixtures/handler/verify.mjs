export default async function handler(req, res) {
  if (req.method !== 'POST') {
    res.writeHead(405, { 'content-type': 'application/json' });
    res.end('{"status":"method_not_allowed"}');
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
    res.writeHead(400, { 'content-type': 'application/json' });
    res.end('{"status":"invalid_request"}');
    return;
  }
  res.writeHead(200, { 'content-type': 'application/json' });
  res.end(JSON.stringify({ status: 'not_found', sha256: body.sha256, detail: 'fixture' }));
}
