const assert = require('node:assert/strict');
const { execFileSync, spawn } = require('node:child_process');
const { randomBytes } = require('node:crypto');
const { once } = require('node:events');
const fs = require('node:fs');
const http = require('node:http');
const https = require('node:https');
const os = require('node:os');
const path = require('node:path');
const { setTimeout: delay } = require('node:timers/promises');

const host = '127.0.0.1';
const marker = 'nonexportcanary';
const core = {
  version: 'v2026.12.2', uptime_seconds: 900, open_sessions: 2, private: marker,
  memory: { used_bytes: 4096, active_bytes: 1024, budget_bytes: 8192, entries: 4 },
  swarm: { active: 2, peers: 40, seeders: null, rate_bps: 7280000, age_seconds: 3 },
};
const jobs = [
  { app: 'sonarr', protocol: 'usenet', title: 'Winter Atlas S01E02', stage: 'failed',
    reason: 'rejected', detail: 'archive_header.checksum', outcome: 'unknown', private: marker },
  { app: 'radarr', protocol: 'torrent', title: 'Paper Moons 2025', stage: 'staged',
    reason: 'none', detail: '', outcome: 'imported' },
  { app: 'sonarr', protocol: 'usenet', title: '/' + marker, stage: 'on_hold',
    reason: 'temporary', detail: '', outcome: 'unknown' },
];
const bridge = { version: '2026.12.1', total_jobs: jobs.length, truncated: false, jobs };

async function listen(server) {
  server.listen(0, host);
  await once(server, 'listening');
  return server.address().port;
}

function source(name, data, token, lab) {
  return http.createServer((req, res) => {
    if (req.method !== 'GET' || req.url !== '/api/dashboard/v1' || req.headers.authorization !== 'Bearer ' + token ||
        ['cookie', 'origin', 'referer', 'x-forwarded-for', 'sec-fetch-site'].some(h => h in req.headers)) {
      lab.errors.push('unexpected upstream request');
      res.writeHead(403).end();
      return;
    }
    lab.sources.push(name);
    const failed = name === 'core' && lab.failCore;
    res.writeHead(failed ? 503 : 200, { 'Content-Type': 'application/json', 'Set-Cookie': marker });
    res.end(JSON.stringify(failed ? { error: marker } : data));
  });
}

// Preserve the HTTPS Host and browser origin headers on the loopback hop.
function proxy(tls, port, lab) {
  return https.createServer(tls, (req, res) => {
    const hop = http.request({ host, port, path: req.url, method: req.method, headers: req.headers }, upstream => {
      const chunks = [];
      upstream.on('data', chunk => chunks.push(chunk));
      upstream.on('end', () => {
        const body = Buffer.concat(chunks);
        const headers = upstream.headers;
        const csp = headers['content-security-policy'] || '';
        const rules = ["default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'",
          "frame-ancestors 'none'", "base-uri 'none'", "form-action 'none'"];
        if (!lab.safe(body.toString()) || !lab.safe(JSON.stringify(headers))) lab.errors.push('private response marker');
        if (headers['cache-control'] !== 'no-store' || headers['set-cookie'] ||
            headers['x-content-type-options'] !== 'nosniff' || csp.includes('unsafe-') ||
            !rules.every(rule => csp.split('; ').includes(rule))) lab.errors.push('missing response policy');
        if (upstream.statusCode !== 401) lab.traffic.push({ path: req.url, status: upstream.statusCode });
        res.writeHead(upstream.statusCode, headers).end(body);
      });
    });
    hop.on('error', () => res.writeHead(503).end());
    req.pipe(hop);
  });
}

async function withDashboard(binary, run) {
  const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'dashboard-check-'));
  const servers = [];
  let child;
  try {
    const password = randomBytes(32).toString('hex');
    const basic = 'Basic ' + Buffer.from('viewer:' + password).toString('base64');
    const sensitive = [marker, password, basic.slice('Basic '.length)];
    const lab = {
      errors: [], sources: [], traffic: [], failCore: false,
      safe: text => sensitive.every(value => !text.includes(value)),
      expect(api, extra = []) {
        assert.deepEqual(this.errors, []);
        const expected = [...extra, ...api.map(s => '/api/' + s)];
        assert.deepEqual(this.traffic.map(r => r.path).sort(), expected.sort(), 'unexpected viewer traffic');
        assert.deepEqual(this.sources.slice().sort(), api.filter(s => s !== 'version').sort(), 'unexpected source traffic');
        assert.ok(this.traffic.every(r => r.status === (this.failCore && r.path === '/api/core' ? 502 : 200)));
        this.traffic.length = this.sources.length = 0;
      },
    };
    function file(name, value) {
      const filename = path.join(temp, name);
      fs.writeFileSync(filename, value, { mode: 0o600, flag: 'wx' });
      return filename;
    }
    execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-keyout', 'key', '-out', 'cert',
      '-days', '1', '-nodes', '-subj', '/CN=localhost', '-addext', 'subjectAltName=IP:127.0.0.1'],
    { cwd: temp, stdio: 'ignore' });
    const tls = { key: fs.readFileSync(path.join(temp, 'key')), cert: fs.readFileSync(path.join(temp, 'cert')) };
    const env = { DASHBOARD_PASSWORD_FILE: file('viewer', password) };
    for (const [name, data] of Object.entries({ core, bridge })) {
      const token = (name === 'core' ? 'fl_' : '') + randomBytes(32).toString('base64url');
      sensitive.push(token);
      const server = source(name, data, token, lab);
      servers.push(server);
      const prefix = 'DASHBOARD_' + name.toUpperCase();
      env[prefix + '_URL'] = 'http://' + host + ':' + await listen(server);
      env[prefix + '_TOKEN_FILE'] = file(name, token);
    }
    const reserve = http.createServer();
    const port = await listen(reserve);
    await new Promise(resolve => reserve.close(resolve));
    env.DASHBOARD_LISTEN = host + ':' + port;
    // Never inherit a developer's Dashboard configuration or credentials.
    child = spawn(path.resolve(binary), [], { env, cwd: temp, stdio: 'ignore' });
    await once(child, 'spawn');
    const server = proxy(tls, port, lab);
    servers.push(server);
    lab.origin = 'https://' + host + ':' + await listen(server);
    lab.credentials = { origin: lab.origin, username: 'viewer', password };
    const check = (route, headers = {}) => new Promise((resolve, reject) => {
      https.get(lab.origin + route, { ca: tls.cert, headers }, res => {
        res.resume();
        res.on('end', () => resolve(res.statusCode));
      }).on('error', reject);
    });
    lab.checkBoundary = async paths => {
      for (let i = 0; await check('/healthz') !== 200; i++) {
        assert.ok(i < 80 && child.exitCode === null, 'Dashboard failed to start');
        await delay(50);
      }
      for (const route of paths) assert.equal(await check(route), 401, 'unauthenticated asset or API');
      assert.equal(await check('/', { authorization: basic, 'Sec-Fetch-Site': 'cross-site' }), 403);
      assert.equal(await check('/api/core?extra', { authorization: basic }), 404);
      assert.equal(lab.sources.length, 0, 'source called before navigation');
      lab.traffic.length = 0;
    };
    await run(lab);
    lab.expect([]);
  } finally {
    if (child?.pid && child.exitCode === null && child.signalCode === null) {
      const stopped = once(child, 'exit');
      child.kill('SIGTERM');
      await stopped;
    }
    for (const server of servers) {
      server.closeAllConnections();
      await new Promise(resolve => server.close(resolve));
    }
    fs.rmSync(temp, { recursive: true, force: true });
  }
}

module.exports = { withDashboard };
