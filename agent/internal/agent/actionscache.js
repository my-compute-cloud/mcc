'use strict';
// GitHub Actions' cache service, version 2, kept in the job's cache directory (actionscache.go
// says how jobs come to use it). Run by the runner's own Node:
//
//   node actionscache.js <state directory> <store directory>
//
// It listens on 127.0.0.1, writes its address to <state>/url, and serves:
//
//   - the three calls of the cache service that actions/cache and sccache make (CreateCacheEntry, FinalizeCacheEntryUpload, GetCacheEntryDownloadURL), from the
//     store. A lookup the store cannot answer is asked of GitHub, as it would have been, so a
//     cache GitHub holds and this host does not yet is still found there;
//   - the "signed URLs" those calls hand out, which here are its own: enough of Azure Blob
//     Storage's protocol for the clients' uploads (a whole blob, or blocks and a block list)
//     and downloads (whole or by range);
//   - everything else, artifacts among it, passed through to the results service the job was
//     given, whose address the node wrapper wrote to <state>/upstream.
//
// Entries are scoped as GitHub scopes them, by the "ac" claim of the job's token: a job reads
// the entries of each scope it may read, its own branch's first, and writes to the one it may
// write. An entry not read for a week is removed, as GitHub removes one.
const http = require('http');
const https = require('https');
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

const [state, store] = process.argv.slice(2);
if (!state || !store) {
  console.error('usage: actionscache.js <state directory> <store directory>');
  process.exit(2);
}
const entriesDir = path.join(store, 'entries');
const uploadsDir = path.join(store, 'uploads');
fs.mkdirSync(entriesDir, { recursive: true });
fs.mkdirSync(uploadsDir, { recursive: true });

const service = '/twirp/github.actions.results.api.v1.CacheService/';
const week = 7 * 24 * 3600 * 1000;
let base = '';
// Clients take a signed URL for Azure's and look for its signature (a SAS), which is the query.
const sas = '?sv=2024-08-04&sr=b&sp=rcw&sig=mcc';

function log(...args) {
  console.log(new Date().toISOString(), ...args);
}

// The scopes the job's token gives, in order, each readable, writable or both.
function scopesOf(req) {
  try {
    const token = String(req.headers.authorization || '').replace(/^Bearer\s+/i, '');
    const claims = JSON.parse(Buffer.from(token.split('.')[1], 'base64url').toString());
    const ac = typeof claims.ac === 'string' ? JSON.parse(claims.ac) : claims.ac;
    const scopes = ac.map((s) => ({
      scope: String(s.Scope),
      read: (s.Permission & 1) !== 0,
      write: (s.Permission & 2) !== 0,
    }));
    if (scopes.length > 0) return scopes;
  } catch (_) {
    // Not a token with scopes: one scope for everything.
  }
  return [{ scope: '', read: true, write: true }];
}

function entryId(scope, key, version) {
  return crypto.createHash('sha256').update(scope + '\0' + version + '\0' + key).digest('hex');
}

// Entries' metadata never changes once written, so each is read once.
const metas = new Map();
function metaOf(id) {
  if (metas.has(id)) return metas.get(id);
  try {
    const m = JSON.parse(fs.readFileSync(path.join(entriesDir, id, 'meta.json'), 'utf8'));
    metas.set(id, m);
    return m;
  } catch (_) {
    return null;
  }
}

function exists(id) {
  return fs.existsSync(path.join(entriesDir, id, 'data'));
}

// The entry a restore finds: in each readable scope, the key itself, then the newest entry
// whose key starts with each restore key in turn.
function find(scopes, key, restoreKeys, version) {
  let listed = null;
  for (const s of scopes.filter((s) => s.read)) {
    const id = entryId(s.scope, key, version);
    if (exists(id)) return { id, key };
    for (const prefix of restoreKeys) {
      if (listed === null) {
        try {
          listed = fs.readdirSync(entriesDir).filter((n) => /^[0-9a-f]{64}$/.test(n));
        } catch (_) {
          listed = [];
        }
      }
      let best = null;
      for (const n of listed) {
        const m = metaOf(n);
        if (!m || m.scope !== s.scope || m.version !== version || !m.key.startsWith(prefix)) continue;
        if (!exists(n)) continue;
        if (!best || m.created > best.m.created) best = { id: n, m };
      }
      if (best) return { id: best.id, key: best.m.key };
    }
  }
  return null;
}

function touch(id) {
  const now = new Date();
  try {
    fs.utimesSync(path.join(entriesDir, id, 'data'), now, now);
  } catch (_) {
    // Gone since: the next restore misses.
  }
}

function prune() {
  const now = Date.now();
  for (const [dir, age] of [[entriesDir, week], [uploadsDir, 24 * 3600 * 1000]]) {
    let names = [];
    try {
      names = fs.readdirSync(dir);
    } catch (_) {
      continue;
    }
    for (const n of names) {
      const p = path.join(dir, n);
      try {
        const st = fs.statSync(dir === entriesDir ? path.join(p, 'data') : p);
        if (now - st.mtimeMs > age) fs.rmSync(p, { recursive: true, force: true });
      } catch (_) {
        if (dir === entriesDir) fs.rmSync(p, { recursive: true, force: true });
      }
    }
  }
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', () => resolve(Buffer.concat(chunks)));
    req.on('error', reject);
  });
}

// Twirp speaks JSON (actions/cache) or protobuf (sccache, Docker). The fields of the three
// calls' messages, by number; field 1 of each request, its metadata, is not needed.
const requests = {
  CreateCacheEntry: { 2: ['key', 'string'], 3: ['version', 'string'] },
  FinalizeCacheEntryUpload: { 2: ['key', 'string'], 3: ['size_bytes', 'int'], 4: ['version', 'string'] },
  GetCacheEntryDownloadURL: { 2: ['key', 'string'], 3: ['restore_keys', 'strings'], 4: ['version', 'string'] },
};
const responses = {
  CreateCacheEntry: [['ok', 'bool'], ['signed_upload_url', 'string'], ['message', 'string']],
  FinalizeCacheEntryUpload: [['ok', 'bool'], ['entry_id', 'int'], ['message', 'string']],
  GetCacheEntryDownloadURL: [['ok', 'bool'], ['signed_download_url', 'string'], ['matched_key', 'string']],
};

function varint(buf, at) {
  let n = 0n;
  let shift = 0n;
  for (;;) {
    const b = buf[at.i++];
    if (b === undefined) throw new Error('truncated');
    n |= BigInt(b & 0x7f) << shift;
    if ((b & 0x80) === 0) return n;
    shift += 7n;
  }
}

function decode(buf, fields) {
  const out = {};
  const at = { i: 0 };
  while (at.i < buf.length) {
    const tag = Number(varint(buf, at));
    const no = tag >> 3;
    const wire = tag & 7;
    let value;
    if (wire === 0) value = varint(buf, at);
    else if (wire === 2) {
      const len = Number(varint(buf, at));
      value = buf.subarray(at.i, at.i + len);
      at.i += len;
    } else if (wire === 1) at.i += 8;
    else if (wire === 5) at.i += 4;
    else throw new Error('wire type ' + wire);
    const f = fields[no];
    if (!f || value === undefined) continue;
    if (f[1] === 'string') out[f[0]] = value.toString();
    else if (f[1] === 'strings') (out[f[0]] = out[f[0]] || []).push(value.toString());
    else if (f[1] === 'int') out[f[0]] = String(value);
  }
  return out;
}

function putVarint(parts, n) {
  n = BigInt(n);
  const bytes = [];
  do {
    let b = Number(n & 0x7fn);
    n >>= 7n;
    if (n > 0n) b |= 0x80;
    bytes.push(b);
  } while (n > 0n);
  parts.push(Buffer.from(bytes));
}

function encode(body, fields) {
  const parts = [];
  fields.forEach(([name, kind], i) => {
    const v = body[name];
    const no = i + 1;
    if (kind === 'bool' && v) {
      putVarint(parts, no << 3);
      putVarint(parts, 1);
    } else if (kind === 'int' && v && v !== '0') {
      putVarint(parts, no << 3);
      putVarint(parts, v);
    } else if (kind === 'string' && v) {
      const b = Buffer.from(String(v));
      putVarint(parts, (no << 3) | 2);
      putVarint(parts, b.length);
      parts.push(b);
    }
  });
  return Buffer.concat(parts);
}

function json(res, status, body) {
  const b = Buffer.from(JSON.stringify(body));
  res.writeHead(status, { 'Content-Type': 'application/json', 'Content-Length': b.length });
  res.end(b);
}

// The results service the job was given.
function upstream() {
  try {
    const u = new URL(fs.readFileSync(path.join(state, 'upstream'), 'utf8').trim());
    if (u.protocol === 'https:' || u.protocol === 'http:') return u;
  } catch (_) {
    // None recorded.
  }
  return null;
}

// Passes a request through to the results service, its body as given (body: a Buffer, or
// null to stream it from req).
function pass(req, res, body) {
  const up = upstream();
  if (!up) {
    json(res, 502, { code: 'unavailable', msg: 'no results service recorded' });
    return;
  }
  const target = new URL(req.url, up);
  const headers = { ...req.headers, host: target.host };
  delete headers.connection;
  if (body) headers['content-length'] = String(body.length);
  const out = (target.protocol === 'https:' ? https : http).request(
    target,
    { method: req.method, headers },
    (r) => {
      res.writeHead(r.statusCode, r.headers);
      r.pipe(res);
    },
  );
  out.on('error', (e) => {
    log('passing', req.method, target.pathname, 'failed:', e.message);
    if (!res.headersSent) json(res, 502, { code: 'unavailable', msg: e.message });
    else res.destroy();
  });
  if (body) out.end(body);
  else req.pipe(out);
}

// Uploads in progress, by id.
const uploads = new Map();

async function twirp(req, res, method) {
  const raw = await readBody(req);
  if (!requests[method]) {
    pass(req, res, raw);
    return;
  }
  const proto = /protobuf/.test(String(req.headers['content-type'] || ''));
  let body;
  try {
    body = proto ? decode(raw, requests[method]) : JSON.parse(raw.toString() || '{}');
  } catch (e) {
    json(res, 400, { code: 'malformed', msg: String(e.message) });
    return;
  }
  const reply = (_, status, b) => {
    if (!proto) return json(res, status, b);
    const out = encode(b, responses[method]);
    res.writeHead(status, { 'Content-Type': 'application/protobuf', 'Content-Length': out.length });
    res.end(out);
  };
  const key = String(body.key || '');
  const version = String(body.version || '');
  const scopes = scopesOf(req);
  if (method === 'GetCacheEntryDownloadURL') {
    const restoreKeys = body.restore_keys || body.restoreKeys || [];
    const hit = find(scopes, key, restoreKeys, version);
    if (hit) {
      touch(hit.id);
      log('hit', hit.key);
      reply(res, 200, { ok: true, signed_download_url: base + 'mcc/cache/e/' + hit.id + sas, matched_key: hit.key });
      return;
    }
    log('miss', key);
    if (upstream()) pass(req, res, raw);
    else reply(res, 200, { ok: false, signed_download_url: '', matched_key: '' });
    return;
  }
  const writable = scopes.find((s) => s.write);
  if (method === 'CreateCacheEntry') {
    if (!writable) {
      reply(res, 200, { ok: false, signed_upload_url: '', message: 'the job may not write to the cache' });
      return;
    }
    if (exists(entryId(writable.scope, key, version))) {
      // As GitHub answers: a Twirp error, which sccache takes to mean the entry is there.
      json(res, 409, { code: 'already_exists', msg: 'cache entry with the same key, version, and scope already exists' });
      return;
    }
    const id = crypto.randomBytes(16).toString('hex');
    fs.mkdirSync(path.join(uploadsDir, id, 'blocks'), { recursive: true });
    uploads.set(id, { key, version, scope: writable.scope });
    reply(res, 200, { ok: true, signed_upload_url: base + 'mcc/cache/u/' + id + sas });
    return;
  }
  if (method === 'FinalizeCacheEntryUpload') {
    let found = null;
    for (const [id, u] of uploads) {
      if (writable && u.key === key && u.version === version && u.scope === writable.scope) found = id;
    }
    const data = found && path.join(uploadsDir, found, 'data');
    if (!found || !fs.existsSync(data)) {
      reply(res, 200, { ok: false, entry_id: '0', message: 'no upload for this key' });
      return;
    }
    uploads.delete(found);
    const eid = entryId(writable.scope, key, version);
    const dir = path.join(uploadsDir, found);
    fs.rmSync(path.join(dir, 'blocks'), { recursive: true, force: true });
    const size = fs.statSync(data).size;
    fs.writeFileSync(path.join(dir, 'meta.json'), JSON.stringify({ key, version, scope: writable.scope, size, created: Date.now() }));
    try {
      fs.renameSync(dir, path.join(entriesDir, eid));
    } catch (_) {
      // Another job saved the same entry first.
      fs.rmSync(dir, { recursive: true, force: true });
    }
    log('saved', key, size, 'bytes');
    reply(res, 200, { ok: true, entry_id: String(parseInt(eid.slice(0, 12), 16)) });
    return;
  }
}

function blobHeaders(extra) {
  return {
    'x-ms-request-id': crypto.randomUUID(),
    'x-ms-version': '2024-08-04',
    'x-ms-request-server-encrypted': 'true',
    ETag: '"' + crypto.randomBytes(8).toString('hex') + '"',
    'Last-Modified': new Date().toUTCString(),
    'Content-Length': '0',
    ...extra,
  };
}

function save(req, file, flags) {
  return new Promise((resolve, reject) => {
    const w = fs.createWriteStream(file, { flags });
    req.pipe(w);
    w.on('finish', resolve);
    w.on('error', reject);
    req.on('error', reject);
  });
}

async function upload(req, res, id) {
  const dir = path.join(uploadsDir, id);
  if (!/^[0-9a-f]{32}$/.test(id) || !fs.existsSync(dir)) {
    res.writeHead(404, blobHeaders({ 'x-ms-error-code': 'BlobNotFound' }));
    res.end();
    return;
  }
  const q = new URL(req.url, 'http://x').searchParams;
  const comp = q.get('comp');
  const data = path.join(dir, 'data');
  if (comp === 'block') {
    const blockId = Buffer.from(q.get('blockid') || '', 'base64').toString('hex');
    await save(req, path.join(dir, 'blocks', blockId || 'empty'), 'w');
  } else if (comp === 'blocklist') {
    const xml = (await readBody(req)).toString();
    const ids = [...xml.matchAll(/<(?:Latest|Uncommitted|Committed)>([^<]*)<\//g)].map((m) => m[1].trim());
    const tmp = data + '.tmp';
    const fd = fs.openSync(tmp, 'w');
    try {
      for (const b of ids) {
        const hex = Buffer.from(b, 'base64').toString('hex');
        const f = path.join(dir, 'blocks', hex || 'empty');
        const r = fs.openSync(f, 'r');
        try {
          const buf = Buffer.allocUnsafe(1 << 20);
          let n;
          while ((n = fs.readSync(r, buf, 0, buf.length, null)) > 0) fs.writeSync(fd, buf, 0, n);
        } finally {
          fs.closeSync(r);
        }
      }
    } finally {
      fs.closeSync(fd);
    }
    fs.renameSync(tmp, data);
  } else if (comp === 'appendblock') {
    await save(req, data, 'a');
  } else if (!comp) {
    // A whole blob, or an empty append blob to add blocks to.
    await save(req, data, 'w');
  } else {
    await readBody(req);
  }
  res.writeHead(201, blobHeaders());
  res.end();
}

function download(req, res, id) {
  const file = path.join(entriesDir, id, 'data');
  let size;
  try {
    size = fs.statSync(file).size;
  } catch (_) {
    res.writeHead(404, blobHeaders({ 'x-ms-error-code': 'BlobNotFound' }));
    res.end();
    return;
  }
  const headers = {
    'Content-Type': 'application/octet-stream',
    'Accept-Ranges': 'bytes',
    'x-ms-blob-type': 'BlockBlob',
  };
  let start = 0;
  let end = size - 1;
  let status = 200;
  const range = /^bytes=(\d*)-(\d*)$/.exec(String(req.headers['x-ms-range'] || req.headers.range || ''));
  if (range && (range[1] !== '' || range[2] !== '')) {
    if (range[1] === '') {
      start = Math.max(0, size - Number(range[2]));
    } else {
      start = Number(range[1]);
      if (range[2] !== '') end = Math.min(end, Number(range[2]));
    }
    if (start >= size || start > end) {
      res.writeHead(416, blobHeaders({ 'Content-Range': 'bytes */' + size, 'x-ms-error-code': 'InvalidRange' }));
      res.end();
      return;
    }
    status = 206;
    headers['Content-Range'] = 'bytes ' + start + '-' + end + '/' + size;
  }
  res.writeHead(status, blobHeaders({ ...headers, 'Content-Length': String(end - start + 1) }));
  if (req.method === 'HEAD' || size === 0) {
    res.end();
    return;
  }
  fs.createReadStream(file, { start, end }).pipe(res);
}

const server = http.createServer((req, res) => {
  const p = new URL(req.url, 'http://x').pathname;
  let m;
  Promise.resolve()
    .then(() => {
      if (req.method === 'POST' && p.startsWith(service)) return twirp(req, res, p.slice(service.length));
      if (req.method === 'PUT' && (m = /^\/mcc\/cache\/u\/([^/]+)$/.exec(p))) return upload(req, res, m[1]);
      if ((req.method === 'GET' || req.method === 'HEAD') && (m = /^\/mcc\/cache\/e\/([0-9a-f]{64})$/.exec(p))) {
        return download(req, res, m[1]);
      }
      return pass(req, res, null);
    })
    .catch((e) => {
      log(req.method, p, 'failed:', e && e.stack ? e.stack : e);
      if (!res.headersSent) json(res, 500, { code: 'internal', msg: String(e && e.message) });
      else res.destroy();
    });
});
server.keepAliveTimeout = 60000;

prune();
server.listen(0, '127.0.0.1', () => {
  base = 'http://127.0.0.1:' + server.address().port + '/';
  const tmp = path.join(state, 'url.' + process.pid);
  fs.writeFileSync(tmp, base);
  fs.renameSync(tmp, path.join(state, 'url'));
  log('serving the Actions cache from', store, 'at', base);
});
