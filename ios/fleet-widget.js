// Homelab Fleet — Scriptable widget (iOS). Shows each machine's online status, CPU % and temperature.
// Setup: see README → "iPhone". Run it once in the Scriptable app first: it asks for the read-only
// "iphone-widget" API token and keeps it in the iOS Keychain (never in this file).
// Tap the widget to open the dashboard. To change the token later: in Scriptable, run a one-line script
// `Keychain.remove('homelab-widget-token')`, then run this one again.

const HUB = 'https://<HUB_HOST>'; // your hub's tailscale serve address, e.g. https://myhub.your-tailnet.ts.net
const KEY = 'homelab-widget-token';
const fm = FileManager.local();
const cachePath = fm.joinPath(fm.documentsDirectory(), 'homelab-fleet-cache.json');

const C = {
  bg: Color.dynamic(new Color('#f5f5f4'), new Color('#1c1917')),
  fg: Color.dynamic(new Color('#1c1917'), new Color('#f5f5f4')),
  muted: Color.dynamic(new Color('#78716c'), new Color('#a8a29e')),
  ok: Color.dynamic(new Color('#16a34a'), new Color('#22c55e')),
  bad: Color.dynamic(new Color('#dc2626'), new Color('#ef4444')),
  warn: Color.dynamic(new Color('#d97706'), new Color('#f59e0b')),
};

async function askToken() {
  const a = new Alert();
  a.title = 'Homelab widget token';
  a.message = 'Paste the read-only "iphone-widget" API token from hub.json setup.';
  a.addSecureTextField('token');
  a.addAction('Save');
  a.addCancelAction('Cancel');
  if ((await a.presentAlert()) === -1) return false;
  Keychain.set(KEY, a.textFieldValue(0).trim());
  return true;
}

async function fetchFleet() {
  const req = new Request(`${HUB}/api/machines`);
  req.headers = { Authorization: `Bearer ${Keychain.get(KEY)}` };
  req.timeoutInterval = 10;
  const body = await req.loadString();
  const code = req.response.statusCode;
  if (code !== 200) {
    const e = new Error(code === 401 ? 'token rejected (401)' : `hub said HTTP ${code}`);
    e.fromHub = true; // the hub answered, so the network (Tailscale) is fine
    throw e;
  }
  return JSON.parse(body);
}

// Fresh data when the hub answers; otherwise the last good copy, marked stale.
async function load() {
  try {
    const machines = await fetchFleet();
    fm.writeString(cachePath, JSON.stringify({ at: Date.now(), machines }));
    return { machines, at: Date.now(), error: null };
  } catch (e) {
    const cached = fm.fileExists(cachePath) ? JSON.parse(fm.readString(cachePath)) : null;
    const msg = (e.message || String(e)) + (e.fromHub ? '' : '. Is Tailscale on?');
    return { machines: cached ? cached.machines : [], at: cached ? cached.at : null, error: msg };
  }
}

const ago = s => (s < 90 ? `${Math.round(s)}s` : s < 5400 ? `${Math.round(s / 60)}m` : s < 172800 ? `${Math.round(s / 3600)}h` : `${Math.round(s / 86400)}d`);

function temperature(st) {
  if (!st) return null;
  if (st.cpu && st.cpu.temp_c != null) return { v: st.cpu.temp_c, src: '' };
  if (st.gpu && st.gpu.length) return { v: st.gpu[0].temp_c, src: ' GPU' };
  return null;
}

function addRow(w, m, compact) {
  const row = w.addStack();
  row.centerAlignContent();
  const st = m.stats;
  const dot = row.addText('●');
  dot.font = Font.systemFont(compact ? 10 : 12);
  dot.textColor = m.online ? C.ok : C.bad;
  row.addSpacer(6);
  const name = row.addText(m.name);
  name.font = Font.semiboldSystemFont(compact ? 12 : 14);
  name.textColor = C.fg;
  name.lineLimit = 1;
  row.addSpacer();
  let text;
  if (!m.online) {
    text = m.last_seen ? `offline ${ago(Date.now() / 1000 - m.last_seen)}` : 'never seen';
  } else {
    const t = temperature(st);
    text = `${st ? Math.round(st.cpu.pct) : '–'}%` + (t ? `  ${Math.round(t.v)}°${t.src}` : '');
  }
  const val = row.addText(text);
  val.font = Font.regularMonospacedSystemFont(compact ? 11 : 13);
  const t = m.online ? temperature(st) : null;
  val.textColor = !m.online ? C.muted : t && t.v >= 85 ? C.bad : t && t.v >= 75 ? C.warn : C.fg;
  w.addSpacer(compact ? 3 : 5);
}

function build({ machines, at, error }) {
  const w = new ListWidget();
  w.backgroundColor = C.bg;
  w.url = HUB;
  w.setPadding(12, 14, 12, 14);
  w.refreshAfterDate = new Date(Date.now() + 5 * 60 * 1000); // iOS decides the real refresh time

  const head = w.addStack();
  const title = head.addText('Fleet');
  title.font = Font.boldSystemFont(14);
  title.textColor = C.fg;
  head.addSpacer();
  const up = machines.filter(m => m.online).length;
  const sub = head.addText(error ? (at ? `stale · ${ago((Date.now() - at) / 1000)}` : 'no data') : `${up}/${machines.length} up`);
  sub.font = Font.systemFont(11);
  sub.textColor = error ? C.warn : C.muted;
  w.addSpacer(6);

  const compact = config.widgetFamily === 'small';
  for (const m of machines.slice(0, compact ? 4 : 6)) addRow(w, m, compact);
  if (error && !machines.length) {
    const e = w.addText(error);
    e.font = Font.systemFont(11);
    e.textColor = C.muted;
  }
  w.addSpacer();
  return w;
}

async function main() {
  if (!Keychain.contains(KEY)) {
    if (!config.runsInApp || !(await askToken())) {
      const w = new ListWidget();
      w.addText('Open Scriptable and run this script once to set the token.');
      Script.setWidget(w);
      return;
    }
  }
  const widget = build(await load());
  if (config.runsInWidget) Script.setWidget(widget);
  else await widget.presentMedium();
}

await main();
Script.complete();
