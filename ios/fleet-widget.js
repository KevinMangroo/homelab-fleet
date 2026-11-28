// Homelab Fleet — Scriptable widget (iOS), Large size.
// One row per machine: icon, name, temperature (CPU, otherwise GPU), uptime, RAM and disk bars, and CPU %.
// Setup: see README → "iPhone". Set HUB below and edit DEV so each id matches an agent's name in the hub.
// Run it once in the Scriptable app first: it asks for the read-only "iphone-widget" API token and keeps it
// in the iOS Keychain (never in this file). Tap the widget to open the dashboard.
// To change the token later: in Scriptable, run a one-line script `Keychain.remove("fleet-token")`, then run
// this one again. Set MOCK = true to preview the layout with sample data and no hub.

const MOCK = false
const HUB = "https://<HUB_HOST>" // your hub's tailscale serve address, e.g. https://myhub.your-tailnet.ts.net
const URL = HUB + "/api/machines"
const TOKEN_KEY = "fleet-token"
// id = the machine's name in the hub; icon = an SF Symbol name; tint = accent colour for the row.
const DEV = [
  { id: "main-pc",   name: "Main PC",  icon: "desktopcomputer", tint: "#0A84FF" },
  { id: "server-pc", name: "Server",   icon: "server.rack",     tint: "#30D158" },
  { id: "mac-mini",  name: "Mac mini", icon: "macmini",         tint: "#BF5AF2" },
]
const mock = [
  { name: "main-pc", online: true, last_seen: Date.now() / 1000, stats: { uptime_s: 835843, cpu: { pct: 5.8 }, gpu: [{ pct: 0, temp_c: 36 }], mem: { used: 23.1e9, total: 34.1e9 }, disk: [{ mount: "C:", used: 1.83e12, total: 2e12 }] } },
  { name: "server-pc", online: true, last_seen: Date.now() / 1000, stats: { uptime_s: 691831, cpu: { pct: 6.7 }, gpu: [{ pct: 0, temp_c: 35 }], mem: { used: 9.2e9, total: 17.1e9 }, disk: [{ mount: "C:", used: 223e9, total: 499e9 }] } },
  { name: "mac-mini", online: true, last_seen: Date.now() / 1000, stats: { uptime_s: 1088472, cpu: { pct: 2.1, temp_c: 34.2 }, mem: { used: 11.7e9, total: 17.2e9 }, disk: [{ mount: "/", used: 192e9, total: 494e9 }] } },
]

// Fetches the fleet. On any failure it falls back to the last good response, marked stale.
async function load() {
  if (MOCK) return { list: mock, stale: false }
  if (!Keychain.contains(TOKEN_KEY)) {
    const a = new Alert(); a.title = "Hub token"; a.message = "Paste the iphone-widget token"
    a.addSecureTextField("token"); a.addAction("Save")
    await a.present(); Keychain.set(TOKEN_KEY, a.textFieldValue(0).trim())
  }
  try {
    const r = new Request(URL)
    r.headers = { Authorization: "Bearer " + Keychain.get(TOKEN_KEY) }
    r.timeoutInterval = 8
    const list = await r.loadJSON()
    if (!Array.isArray(list)) throw new Error("bad response")
    Keychain.set("fleet-cache", JSON.stringify(list))
    return { list, stale: false }
  } catch (e) {
    const c = Keychain.contains("fleet-cache") ? JSON.parse(Keychain.get("fleet-cache")) : []
    return { list: c, stale: true }
  }
}

const C = { bg: new Color("#F5F5F7"), text: new Color("#1D1D1F"), sub: new Color("#86868B"), track: new Color("#E3E3E8"), sep: new Color("#E3E3E8"), red: new Color("#FF3B30"), orange: new Color("#FF9500") }
const up = s => { const d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600); return d ? d + "d " + h + "h" : h + "h" }
const ago = t => { const m = Math.round((Date.now() / 1000 - t) / 60); return m < 60 ? m + "m ago" : m < 1440 ? Math.round(m / 60) + "h ago" : Math.round(m / 1440) + "d ago" }
function txt(st, s, font, color) { const t = st.addText(String(s)); t.font = font; t.textColor = color; t.lineLimit = 1; return t }
function iconCircle(st, sym, tint, dim) {
  const c = st.addStack(); c.size = new Size(34, 34); c.cornerRadius = 17
  c.backgroundColor = new Color(tint, dim ? 0.08 : 0.14); c.centerAlignContent()
  const img = c.addImage(SFSymbol.named(sym).image)
  img.imageSize = new Size(18, 18); img.tintColor = dim ? C.sub : new Color(tint)
}
// A thin progress bar with a label under it; turns orange above 85%.
function capsule(st, label, frac, tint) {
  const col = st.addStack(); col.layoutVertically()
  const W = 84, tr = col.addStack()
  tr.size = new Size(W, 5); tr.cornerRadius = 2.5; tr.backgroundColor = C.track
  const f = tr.addStack(); f.size = new Size(Math.max(5, Math.min(1, frac) * W), 5); f.cornerRadius = 2.5
  f.backgroundColor = frac > 0.85 ? C.orange : new Color(tint); tr.addSpacer()
  col.addSpacer(3)
  txt(col, label, Font.mediumRoundedSystemFont(9), frac > 0.85 ? C.orange : C.sub)
  col.size = new Size(W, 0)
}
function row(w, d, m) {
  const s = (m && m.stats) || {}, on = !!(m && m.online)
  const r = w.addStack(); r.centerAlignContent()
  iconCircle(r, d.icon, d.tint, !on); r.addSpacer(10)
  const mid = r.addStack(); mid.layoutVertically()
  txt(mid, d.name, Font.semiboldRoundedSystemFont(14), on ? C.text : C.sub)
  mid.addSpacer(2)
  if (!on) { txt(mid, "Offline" + (m && m.last_seen ? " · " + ago(m.last_seen) : ""), Font.mediumRoundedSystemFont(11), C.sub); r.addSpacer(); return }
  const g = s.gpu && s.gpu[0]
  let temp = null
  if (s.cpu && s.cpu.temp_c != null) temp = Math.round(s.cpu.temp_c) + "°"
  else if (g && g.temp_c != null) temp = Math.round(g.temp_c) + "° GPU"
  const hot = (s.cpu && s.cpu.temp_c > 80) || (g && g.temp_c > 80)
  txt(mid, [temp, s.uptime_s ? "Up " + up(s.uptime_s) : null].filter(Boolean).join("  ·  "), Font.mediumRoundedSystemFont(11), hot ? C.red : C.sub)
  mid.addSpacer(6)
  const bars = mid.addStack()
  if (s.mem) { capsule(bars, "RAM " + Math.round(s.mem.used / 1e9) + "G", s.mem.used / s.mem.total, d.tint); bars.addSpacer(8) }
  const dk = (s.disk || [])[0]
  if (dk) capsule(bars, "Disk " + Math.round(dk.used / dk.total * 100) + "%", dk.used / dk.total, d.tint)
  r.addSpacer()
  const right = r.addStack(); right.layoutVertically(); right.size = new Size(64, 0)
  const v = right.addStack(); v.bottomAlignContent(); v.addSpacer()
  txt(v, Math.round(s.cpu ? s.cpu.pct : 0), Font.boldRoundedSystemFont(30), C.text)
  txt(v, "%", Font.semiboldRoundedSystemFont(15), C.sub)
  const lbl = right.addStack(); lbl.addSpacer(); txt(lbl, "CPU", Font.mediumRoundedSystemFont(9), C.sub)
}
function divider(w) { w.addSpacer(10); const l = w.addStack(); l.addSpacer(44); const line = l.addStack(); line.size = new Size(0, 0.5); line.backgroundColor = C.sep; line.addSpacer(); w.addSpacer(10) }

const { list, stale } = await load()
const w = new ListWidget()
w.backgroundColor = C.bg; w.setPadding(16, 16, 16, 16)
w.url = HUB
const top = w.addStack(); top.centerAlignContent()
const hi = top.addImage(SFSymbol.named("square.stack.3d.up.fill").image); hi.imageSize = new Size(14, 14); hi.tintColor = C.sub
top.addSpacer(5); txt(top, "Fleet", Font.semiboldRoundedSystemFont(13), C.sub); top.addSpacer()
const online = DEV.filter(d => { const m = list.find(x => x.name === d.id); return m && m.online }).length
txt(top, stale ? "Not updated" : online + " of " + DEV.length + " online", Font.mediumRoundedSystemFont(11), stale ? C.orange : C.sub)
w.addSpacer(12)
DEV.forEach((d, i) => { row(w, d, list.find(x => x.name === d.id)); if (i < DEV.length - 1) divider(w) })
w.addSpacer()
w.refreshAfterDate = new Date(Date.now() + 5 * 60 * 1000)
if (config.runsInWidget) Script.setWidget(w); else await w.presentLarge()
Script.complete()
