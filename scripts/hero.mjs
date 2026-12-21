// Screenshot the demo transcript page for the README and peekm.dev (make hero).
// Usage: node scripts/hero.mjs <page.html> <desktop.png> <phone.png>
// Headless Chrome over CDP; every request is answered from disk, so nothing
// leaves the machine. Set CHROME to the browser binary outside macOS.
import { spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';

const [page, desktopOut, phoneOut] = process.argv.slice(2);
const chrome = process.env.CHROME ?? '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const profile = mkdtempSync(join(tmpdir(), 'peekm-hero-'));
const browser = spawn(chrome, ['--headless=new', '--remote-debugging-port=0', `--user-data-dir=${profile}`, 'about:blank'], { stdio: 'ignore' });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

try {
  const portFile = join(profile, 'DevToolsActivePort');
  while (!existsSync(portFile)) await sleep(100);
  const port = readFileSync(portFile, 'utf8').split('\n')[0];
  const targets = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
  const ws = new WebSocket(targets.find((t) => t.type === 'page').webSocketDebuggerUrl);
  await new Promise((r) => (ws.onopen = r));

  let id = 0;
  const pending = new Map();
  const send = (method, params = {}) => new Promise((r) => { pending.set(++id, r); ws.send(JSON.stringify({ id, method, params })); });
  const html = readFileSync(page);
  ws.onmessage = ({ data }) => {
    const msg = JSON.parse(data);
    if (pending.has(msg.id)) { pending.get(msg.id)(msg.result); pending.delete(msg.id); }
    if (msg.method !== 'Fetch.requestPaused') return;
    const { pathname } = new URL(msg.params.request.url);
    const font = pathname.match(/^\/assets\/fonts\/([\w-]+\.woff2)$/);
    const block = pathname.match(/^\/transcript\/body\/[\w-]+\/(\w+)$/);
    const [body, type] = pathname === '/transcript' ? [html, 'text/html; charset=utf-8']
      : block ? [readFileSync(join(dirname(page), `${block[1]}.html`)), 'text/html; charset=utf-8']
      : font ? [readFileSync(join('theme', 'fonts', font[1])), 'font/woff2'] : [Buffer.alloc(0), 'text/plain'];
    send('Fetch.fulfillRequest', {
      requestId: msg.params.requestId, responseCode: body.length ? 200 : 404,
      responseHeaders: [{ name: 'Content-Type', value: type }], body: body.toString('base64'),
    });
  };

  await send('Page.enable');
  await send('Fetch.enable', { patterns: [{ urlPattern: '*' }] });
  // No server behind the page: report the live-reload stream as connected.
  await send('Page.addScriptToEvaluateOnNewDocument', {
    source: `window.EventSource = class { static CLOSED = 2; readyState = 1;
      constructor() { setTimeout(() => this.onopen?.()); } addEventListener() {} close() { this.readyState = 2; } };`,
  });
  await send('Emulation.setScrollbarsHidden', { hidden: true });
  await send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value: 'light' }] });

  const shoot = async (out, width, deviceScaleFactor, mobile) => {
    await send('Emulation.setDeviceMetricsOverride', { width, height: 1600, deviceScaleFactor, mobile });
    await send('Page.navigate', { url: 'http://peekm.localhost/transcript' });
    await sleep(1500);
    const { result } = await send('Runtime.evaluate', {
      awaitPromise: true, returnByValue: true,
      expression: `document.fonts.ready.then(async () => {
        document.querySelector('.transcript-dock')?.remove();
        const edit = [...document.querySelectorAll('#content details')].find((d) => d.querySelector('summary').innerText.includes('Edit'));
        if (!edit) return null;
        edit.open = true;
        for (let next = edit.nextElementSibling; next; next = next.nextElementSibling) next.style.visibility = 'hidden';
        await new Promise((r) => setTimeout(r, 600));
        const turn = document.querySelector('.transcript-turn').getBoundingClientRect();
        const pad = 16;
        return { x: turn.left - pad, y: turn.top - pad, width: turn.width + 2 * pad, height: edit.getBoundingClientRect().bottom - turn.top + 2 * pad, scale: 1 };
      })`,
    });
    if (!result.value) throw new Error('no Edit tool call on the page');
    const shot = await send('Page.captureScreenshot', { format: 'png', clip: result.value, captureBeyondViewport: true });
    writeFileSync(out, Buffer.from(shot.data, 'base64'));
  };
  await shoot(desktopOut, 1200, 2.5, false);
  await shoot(phoneOut, 375, 3, true);
  ws.close();
} finally {
  browser.kill();
  await sleep(300);
  rmSync(profile, { recursive: true, force: true });
}
