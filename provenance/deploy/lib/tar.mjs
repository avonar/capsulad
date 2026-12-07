import {
  closeSync,
  lstatSync,
  mkdirSync,
  openSync,
  readFileSync,
  readdirSync,
  readlinkSync,
  symlinkSync,
  writeFileSync,
  writeSync,
} from 'node:fs';
import { dirname, join, posix } from 'node:path';

const BLOCK = 512;
const MAX_OCTAL_SIZE = 0o77777777777;

function byteCompare(a, b) {
  return Buffer.compare(Buffer.from(a), Buffer.from(b));
}

function writeOctal(buffer, offset, length, value) {
  if (!Number.isSafeInteger(value) || value < 0 || value > MAX_OCTAL_SIZE) {
    throw new Error(`tar field value out of range: ${value}`);
  }
  const text = value.toString(8).padStart(length - 1, '0');
  buffer.write(text, offset, length - 1, 'ascii');
  buffer[offset + length - 1] = 0;
}

function header({ name, mode, size, type, linkname = '' }) {
  const buf = Buffer.alloc(BLOCK, 0);
  const nameBytes = Buffer.from(name, 'utf8');
  if (nameBytes.length > 100) throw new Error(`tar header name too long: ${name}`);
  nameBytes.copy(buf, 0);
  writeOctal(buf, 100, 8, mode);
  writeOctal(buf, 108, 8, 0);
  writeOctal(buf, 116, 8, 0);
  writeOctal(buf, 124, 12, size);
  writeOctal(buf, 136, 12, 0);
  buf.write(type, 156, 1, 'ascii');
  const linkBytes = Buffer.from(linkname, 'utf8');
  if (linkBytes.length > 100) throw new Error(`tar link name too long: ${linkname}`);
  linkBytes.copy(buf, 157);
  buf.write('ustar', 257, 6, 'ascii');
  buf.write('00', 263, 2, 'ascii');
  buf.write('root', 265, 5, 'ascii');
  buf.write('root', 297, 5, 'ascii');
  buf.fill(32, 148, 156);
  let sum = 0;
  for (const byte of buf) sum += byte;
  const checksum = sum.toString(8).padStart(6, '0');
  buf.write(checksum, 148, 6, 'ascii');
  buf[154] = 0;
  buf[155] = 32;
  return buf;
}

function paxRecord(key, value) {
  const rest = ` ${key}=${value}\n`;
  const restBytes = Buffer.byteLength(rest, 'utf8');
  let length = restBytes + 1;
  while (String(length).length + restBytes !== length) length += 1;
  return `${length}${rest}`;
}

function paxHeader({ path, linkpath, index }) {
  const records = [];
  if (path !== undefined) records.push(paxRecord('path', path));
  if (linkpath !== undefined) records.push(paxRecord('linkpath', linkpath));
  const body = Buffer.from(records.join(''), 'utf8');
  const name = `PaxHeaders/${String(index).padStart(6, '0')}`;
  return { header: header({ name, mode: 0o644, size: body.length, type: 'x' }), body };
}

function needsPax(value) {
  return Buffer.byteLength(value, 'utf8') > 100 || /[^\x20-\x7e]/.test(value);
}

function safeRelative(value) {
  if (!value || value.startsWith('/') || value.includes('\\')) {
    throw new Error(`unsafe archive path: ${value}`);
  }
  const normalized = posix.normalize(value);
  const segments = normalized.split('/');
  if (segments.some((segment) => segment === '..' || segment === '.' || segment === '')) {
    throw new Error(`unsafe archive path: ${value}`);
  }
  return normalized;
}

function walk(parent, top) {
  const entries = [];
  const visit = (rel) => {
    const full = join(parent, rel);
    const info = lstatSync(full);
    if (info.isSymbolicLink()) {
      const target = readlinkSync(full);
      if (target.startsWith('/') || target.split('/').includes('..')) {
        throw new Error(`unsafe symlink target: ${rel} -> ${target}`);
      }
      entries.push({ rel, type: 'symlink', target });
      return;
    }
    if (info.isDirectory()) {
      entries.push({ rel, type: 'dir' });
      const children = readdirSync(full).sort(byteCompare);
      for (const child of children) visit(posix.join(rel, child));
      return;
    }
    if (info.isFile()) {
      entries.push({ rel, type: 'file', full, size: info.size });
      return;
    }
    throw new Error(`unsupported file type in archive: ${rel}`);
  };
  visit(safeRelative(top));
  return entries;
}

export function writeTar(parentDir, topName, archivePath) {
  const entries = walk(parentDir, topName);
  const fd = openSync(archivePath, 'w', 0o644);
  try {
    let paxIndex = 0;
    for (const entry of entries) {
      const rel = safeRelative(entry.rel);
      const isDir = entry.type === 'dir';
      const isLink = entry.type === 'symlink';
      const size = entry.type === 'file' ? entry.size : 0;
      const mode = isDir ? 0o755 : 0o644;
      const type = isDir ? '5' : isLink ? '2' : '0';
      const linkname = isLink ? entry.target : '';
      const paxPath = needsPax(rel) ? rel : undefined;
      const paxLink = isLink && needsPax(linkname) ? linkname : undefined;
      if (paxPath !== undefined || paxLink !== undefined) {
        const pax = paxHeader({ path: paxPath, linkpath: paxLink, index: paxIndex++ });
        writeSync(fd, pax.header);
        writeSync(fd, pax.body);
        writeSync(fd, Buffer.alloc((BLOCK - (pax.body.length % BLOCK)) % BLOCK, 0));
      }
      const fallbackName = Buffer.byteLength(rel, 'utf8') <= 100 ? rel : posix.basename(rel).slice(0, 100);
      const safeLink = Buffer.byteLength(linkname, 'utf8') <= 100 ? linkname : '';
      writeSync(fd, header({ name: fallbackName, mode, size, type, linkname: safeLink }));
      if (entry.type === 'file') {
        const data = readFileSync(entry.full);
        if (data.length !== size) throw new Error(`file changed while archiving: ${rel}`);
        writeSync(fd, data);
        writeSync(fd, Buffer.alloc((BLOCK - (size % BLOCK)) % BLOCK, 0));
      }
    }
    writeSync(fd, Buffer.alloc(BLOCK * 2, 0));
  } finally {
    closeSync(fd);
  }
}

function readOctal(buffer, offset, length) {
  if (buffer[offset] & 0x80) {
    let value = 0;
    for (let i = offset + 1; i < offset + length; i += 1) value = value * 256 + buffer[i];
    return value;
  }
  const text = buffer
    .subarray(offset, offset + length)
    .toString('ascii')
    .replace(/\0.*$/, '')
    .trim();
  if (text === '') return 0;
  if (!/^[0-7]+$/.test(text)) throw new Error('invalid tar octal field');
  return Number.parseInt(text, 8);
}

function parsePax(body) {
  const out = {};
  let offset = 0;
  const text = body.toString('utf8');
  while (offset < text.length) {
    const space = text.indexOf(' ', offset);
    if (space < 0) break;
    const length = Number.parseInt(text.slice(offset, space), 10);
    if (!Number.isFinite(length) || length <= 0) throw new Error('invalid PAX record length');
    const record = text.slice(space + 1, offset + length - 1);
    const equals = record.indexOf('=');
    if (equals < 0) throw new Error('invalid PAX record');
    out[record.slice(0, equals)] = record.slice(equals + 1);
    offset += length;
  }
  return out;
}

export function readTar(archivePath) {
  const buffer = readFileSync(archivePath);
  const entries = [];
  let offset = 0;
  let pending = {};
  while (offset + BLOCK <= buffer.length) {
    const block = buffer.subarray(offset, offset + BLOCK);
    if (block.every((byte) => byte === 0)) break;
    const expected = readOctal(block, 148, 8);
    const check = Buffer.from(block);
    check.fill(32, 148, 156);
    let sum = 0;
    for (const byte of check) sum += byte;
    if (sum !== expected) throw new Error('tar header checksum mismatch');
    const type = String.fromCharCode(block[156] || 48);
    const size = readOctal(block, 124, 12);
    const rawName = block.subarray(0, 100).toString('utf8').replace(/\0.*$/, '');
    const rawLink = block.subarray(157, 257).toString('utf8').replace(/\0.*$/, '');
    const dataStart = offset + BLOCK;
    const dataEnd = dataStart + size;
    if (dataEnd > buffer.length) throw new Error('truncated tar archive');
    const data = buffer.subarray(dataStart, dataEnd);
    offset = dataStart + Math.ceil(size / BLOCK) * BLOCK;
    if (type === 'x') {
      pending = { ...pending, ...parsePax(data) };
      continue;
    }
    if (type === 'g') continue;
    const path = pending.path ?? rawName;
    const linkname = pending.linkpath ?? rawLink;
    pending = {};
    entries.push({
      path: safeRelative(path),
      type: type === '5' ? 'dir' : type === '2' ? 'symlink' : type === '0' || type === '\0' ? 'file' : `type-${type}`,
      mode: readOctal(block, 100, 8),
      mtime: readOctal(block, 136, 12),
      uid: readOctal(block, 108, 8),
      gid: readOctal(block, 116, 8),
      size,
      linkname,
      data: type === '0' || type === '\0' ? data : undefined,
    });
  }
  return entries;
}

export function extractTar(archivePath, destination) {
  const entries = readTar(archivePath);
  mkdirSync(destination, { recursive: true });
  for (const entry of entries) {
    const target = join(destination, ...entry.path.split('/'));
    const parent = dirname(target);
    mkdirSync(parent, { recursive: true });
    if (entry.type === 'dir') {
      mkdirSync(target, { recursive: true });
    } else if (entry.type === 'symlink') {
      if (entry.linkname.startsWith('/') || entry.linkname.split('/').includes('..')) {
        throw new Error(`unsafe symlink target in archive: ${entry.path}`);
      }
      symlinkSync(entry.linkname, target);
    } else if (entry.type === 'file') {
      writeFileSync(target, entry.data, { mode: 0o644 });
    } else {
      throw new Error(`unsupported tar entry type: ${entry.type}`);
    }
  }
  return entries;
}
