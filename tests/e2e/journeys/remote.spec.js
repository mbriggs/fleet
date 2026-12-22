import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { writeFile } from 'node:fs/promises';
import { request } from 'node:http';
import { createServer } from 'node:https';
import path from 'node:path';
import { test, expect } from '../support/fleet.js';

const host = 'mac.example.ts.net';
test.use({ launchOptions: { args: [`--host-resolver-rules=MAP ${host} 127.0.0.1`] } });

// Forwards like `tailscale serve`: HTTPS outside, plain HTTP to loopback, Host unchanged.
async function httpsProxy(fleet) {
  const { home, port } = fleet.daemon;
  const [key, cert] = [path.join(home, 'proxy.key'), path.join(home, 'proxy.crt')];
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
    '-subj', `/CN=${host}`, '-keyout', key, '-out', cert], { stdio: 'ignore' });
  const forward = (req) => request({ host: '127.0.0.1', port, method: req.method, path: req.url, headers: req.headers });
  const server = createServer({ key: readFileSync(key), cert: readFileSync(cert) }, (req, res) => {
    const up = forward(req);
    up.on('response', (r) => { res.writeHead(r.statusCode, r.headers); r.pipe(res); });
    up.on('error', () => res.destroy());
    req.pipe(up);
  });
  server.on('upgrade', (req, socket) => {
    const up = forward(req);
    up.on('upgrade', (r, upstream) => {
      const headers = Object.entries(r.headers).map(([k, v]) => `${k}: ${v}`).join('\r\n');
      socket.write(`HTTP/1.1 101 Switching Protocols\r\n${headers}\r\n\r\n`);
      upstream.pipe(socket).pipe(upstream);
      upstream.on('error', () => socket.destroy());
      socket.on('error', () => upstream.destroy());
    });
    up.on('error', () => socket.destroy());
    up.end();
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  return server;
}

test('a phone logs in once through an HTTPS proxy and gets live updates', async ({ browser, fleet }) => {
  await writeFile(path.join(fleet.daemon.home, 'config.toml'), `allowed_hosts = ["${host}"]\n`);
  await fleet.restart();
  const server = await httpsProxy(fleet);
  const origin = `https://${host}:${server.address().port}`;
  const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 390, height: 844 } });
  try {
    const { nonce } = await fleet.api('/api/auth/nonce', { method: 'POST', body: {} });
    const link = `${origin}/auth?nonce=${nonce}`;
    const page = await context.newPage();
    await page.goto(link); // a link preview gets this far and must not log in
    expect(await context.cookies()).toEqual([]);
    await page.goto(link);
    await page.getByRole('button', { name: 'Open Fleet' }).click();
    await expect(page).toHaveURL(`${origin}/`);
    await expect(page.locator('#liveText')).toHaveText('LIVE');

    await page.goto(link);
    await page.getByRole('button', { name: 'Open Fleet' }).click();
    await expect(page.locator('body')).toContainText('invalid or expired');
  } finally {
    await context.close();
    server.closeAllConnections();
    server.close();
  }
});
