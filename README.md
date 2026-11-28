# Homelab Fleet

**Small agents on each machine push live stats to one hub. You get a web dashboard, remote controls and an
API, all over Tailscale, with no open ports.**

Homelab Fleet watches a handful of personal machines: CPU, RAM, GPU, temperatures, disks, network,
uptime and top processes. It can also wake, sleep, restart them, or run allowlisted scripts. It was
built for a mixed Windows, macOS and Linux homelab where one machine is a gaming PC, so the agent
had to cost next to nothing. On Windows it measures about **0.1% of one core and 16 MB of RAM**.

<p align="center">
  <img src="docs/images/iphone-widget.png" alt="iPhone home-screen widget showing three machines with CPU, GPU temperature, uptime, RAM and disk" width="340">
  <br>
  <sub>The fleet on an iPhone home-screen widget (Scriptable). The script is <code>ios/fleet-widget.js</code>.</sub>
</p>

## Features

- **Push, not poll.** Agents connect out to the hub over one WebSocket each. They send a snapshot only when
  something changes past a threshold, and at least every 30s as a heartbeat. A machine shows offline as soon as its socket
  closes, or after 75s of silence. After a dashboard Sleep, it shows offline in about 3s.
- **Live dashboard:**
  - One card per machine: CPU sparkline, RAM, GPU, disks, network and top processes.
  - Buttons for wake, sleep, restart, shutdown, scripts, kill and game mode.
  - A "recent actions" audit panel.
- **Wake-on-LAN** sent by the hub, including **Wi-Fi WoL** (unicast plus a static ARP entry; see below).
- **Game mode:** pauses background jobs (your own scripts) while a game runs.
  - Manual toggle, or automatic when a listed game `.exe` starts.
  - While it's on, the agent also samples less often.
- **Safe controls:** each agent has its own allowlist. The hub can only pick a script *by name*. Kill
  checks the pid, name and process start time, so a reused PID is never hit.
- **API** with scoped bearer tokens, for a voice assistant, iOS Shortcuts, or a home-screen widget.
- **Runs as a service** on every OS: Task Scheduler (Windows), launchd (macOS), systemd (Linux, units not yet tested on real hardware).
- **Windows CPU temperatures** through LibreHardwareMonitor (optional).

## Architecture

```mermaid
flowchart LR
  subgraph Tailnet["Tailscale tailnet (WireGuard-encrypted)"]
    A1["agent.exe<br/>Windows PC"]
    A2["agent-mac<br/>macOS"]
    A3["agent-linux<br/>Linux"]
    subgraph HubHost["Hub machine"]
      TS["tailscale serve<br/>HTTPS :443"]
      HUB["hub<br/>127.0.0.1:8080"]
      TS --> HUB
    end
    B["Browser<br/>(login)"]
    P["iPhone<br/>Shortcuts / widget"]
    J["Voice assistant<br/>(API token)"]
  end
  A1 -- "wss /ws/agent<br/>device token" --> TS
  A2 -- "wss /ws/agent" --> TS
  A3 -- "wss /ws/agent" --> TS
  B -- "https / + /ws/ui<br/>session cookie" --> TS
  P -- "https /api<br/>scoped token" --> TS
  J -- "https /api" --> TS
  HUB -. "magic packet (UDP, LAN)" .-> A1
```

- **Agents only make outbound connections.** Commands from the hub come back down the agent's own
  socket, so nothing listens on the monitored machines.
- **The hub listens on loopback only.** `tailscale serve` publishes it with a real HTTPS certificate,
  and only devices on your tailnet can reach it.
- **The hub is one binary.** The dashboard (one HTML file, vanilla JS, no build step) is embedded in it.
  History is kept in memory: about 720 snapshots per machine.
- **Wake-on-LAN is sent by the hub itself**, because a sleeping machine has no agent to ask. That
  means the hub must be on the same LAN as the machines it wakes.

### Messages (JSON over WebSocket)

| Direction | `type` | Contents |
|---|---|---|
| agent → hub | `hello` | os, arch, host, version, `caps` (power / kill / gamemode), allowlisted `scripts` names |
| agent → hub | `stats` | cpu, mem, gpu, disk, net, uptime, top `procs` (with start time), `game_mode` |
| hub → agent | `cmd` | `id`, `action`, small `args`. Never a command line |
| agent → hub | `result` | `id`, `ok`, `output` |

## Tech stack

| Part | Choice | Why |
|---|---|---|
| Agent and hub | **Go** (1.24+) | One static binary per OS (`CGO_ENABLED=0`), cross-compiled from anywhere. The agent uses ~16 MB RAM |
| Metrics | [gopsutil](https://github.com/shirou/gopsutil) v4, `nvidia-smi` | Cross-platform CPU, mem, disk, net, process and sensor data, plus NVIDIA GPU |
| Transport | [coder/websocket](https://github.com/coder/websocket) | One socket carries stats up and commands down. No message broker needed |
| Auth | `golang.org/x/crypto/bcrypt` | Password hashing. Tokens are SHA-256 hashed in the config |
| Dashboard | One HTML file, vanilla JS | No framework, no build step. Embedded with `go:embed` |
| Network | [Tailscale](https://tailscale.com) | Encryption, device identity, and HTTPS certificates via `tailscale serve` |

**Why WebSockets and not MQTT?** MQTT needs a broker as an extra service. The browser needs a WebSocket
anyway, and at a handful of devices MQTT's QoS and fan-out add nothing over a heartbeat plus socket-close detection.

## Security model

- **Network:** the hub binds to `127.0.0.1`. The only way in is `tailscale serve`, so only devices on your tailnet can reach it,
  even on your own LAN. Traffic between machines is WireGuard-encrypted by Tailscale.
- **Who can call what:**

  | Caller | Authenticates with | Allowed |
  |---|---|---|
  | Dashboard | One admin user, bcrypt password (cost 12). Session cookie `__Host-homelab`: `Secure`, `HttpOnly`, `SameSite=Strict`, 14 days | Everything |
  | API clients | Bearer token with an action scope: `["*"]`, a list like `["wake","sleep"]`, or `[]` (read-only) | What the scope allows |
  | Agents | One device token each | `/ws/agent` only. Device and API tokens can't be swapped |

  All tokens are 32 random bytes. The hub stores only their SHA-256 hash. A machine's identity comes
  from its token, never from anything the agent claims.
- **Agent-side allowlists:**
  - Power and kill are **off** unless the agent's own config turns them on.
  - Scripts are fixed in the agent's config, and the hub can only choose one by name.
  - So a compromised hub still can't run arbitrary commands.
- **Kill protection:** the pid, name and start time must all still match. System processes, the agent itself and Tailscale are protected.
- **Request guards:**
  - Failed logins are limited to 5 a minute.
  - Logout revokes the session on the hub.
  - Actions need `Content-Type: application/json`, which blocks cross-site form posts (CSRF).
  - A foreign `Origin` is refused.
  - Unexpected `Host` headers are refused, to block DNS rebinding.
- **Audit log:** every action is written as one JSON line, with who did it, where from, what, and the result. The last 50 also show on the dashboard.

## Quick start

```bash
git clone https://github.com/KevinMangroo/homelab-fleet && cd homelab-fleet
go test ./...
export CGO_ENABLED=0
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w"               -o dist/hub.exe     ./cmd/hub
GOOS=windows GOARCH=amd64 go build -ldflags="-s -w -H=windowsgui" -o dist/agent.exe   ./cmd/agent   # no console window
GOOS=darwin  GOARCH=arm64 go build -ldflags="-s -w"               -o dist/agent-mac   ./cmd/agent
GOOS=linux   GOARCH=amd64 go build -ldflags="-s -w"               -o dist/agent-linux ./cmd/agent
GOOS=linux   GOARCH=amd64 go build -ldflags="-s -w"               -o dist/hub         ./cmd/hub
```

1. **Hub config:**
   - Copy `hub.example.json` to `hub.json`.
   - Run `hub -hash-password` and paste the result into `admin.password_hash`.
   - Run `hub -gen-token` once per agent and once per API client. Each run prints a **token** (for the
     agent or client) and a **hash** (for `hub.json`).
2. **Publish the hub:**
   - In the Tailscale admin console → DNS, enable **HTTPS Certificates**. Then, on the hub machine:
     `tailscale serve --bg --https=443 http://127.0.0.1:8080`.
   - Your hub is now at `https://<HUB_HOST>`, for example `https://myhub.<your-tailnet>.ts.net`.
3. **Start the hub**, then each agent with its own `agent.json` (copy it from `agent.example.json`). To check what
   an agent measures without a hub, run `agent -dump`.
4. Open `https://<HUB_HOST>` and log in.

The plain `http://` address can't log you in: the session cookie is HTTPS-only by design.

## Setup by OS

### Windows: hub and agent (Task Scheduler)
`deploy/install-task.ps1` registers a task that starts at boot or at log on, never times out, and heals itself.
Run it from an **admin** PowerShell, with the binaries and configs in `C:\homelab\`:
```powershell
.\install-task.ps1 -Role hub                                         # at boot, as SYSTEM
.\install-task.ps1 -Role agent -Config C:\homelab\agent-server.json  # an agent on the hub machine, at boot
.\install-task.ps1 -Role agent -When logon                           # desktop PC: at log on, as you, highest privileges
```
- **Why "at log on, as you" for a desktop PC:** apps that game-mode scripts relaunch then appear on your
  desktop, not in SYSTEM's invisible session.
- **Self-healing:** Task Scheduler's "restart on failure" never fires when a program that started fine
  later exits with an error. So each task has a **watchdog trigger every minute**, with
  `MultipleInstances = IgnoreNew`: it does nothing while the program runs, and relaunches it within a minute after it dies.
- **Logs:** `C:\homelab\<role>.log` (10 MB cap, plus one `.1` backup).
- **Updating a binary:** run `Disable-ScheduledTask`, stop the process, replace the exe, then `Enable-ScheduledTask` and `Start-ScheduledTask`.
- **Uninstall:** `Unregister-ScheduledTask "Homelab hub" -Confirm:$false`.
- Build the Windows agent from WSL if you like, but run it **natively**. Inside WSL it would report the WSL VM, not Windows.

**Windows CPU temperatures (optional).** Windows doesn't give normal programs CPU temperatures. To get them:
1. Unzip a current [LibreHardwareMonitor](https://github.com/LibreHardwareMonitor/LibreHardwareMonitor) release to `C:\homelab\lhm\`.
2. Run it as admin once, turn on **Options → Remote Web Server**, then exit.
3. Run `deploy\install-lhm-task.ps1`. It starts LHM at boot as SYSTEM, and adds a firewall rule that blocks LHM's web server from the network.
4. Set `"lhm_url": "http://127.0.0.1:8085/data.json"` in the agent config.

### macOS: agent (launchd)
```bash
mkdir -p ~/homelab && cp agent-mac agent-mac.json deploy/com.homelab.agent.plist ~/homelab/
cd ~/homelab && chmod +x agent-mac && xattr -d com.apple.quarantine agent-mac 2>/dev/null
./agent-mac -dump -config agent-mac.json            # check stats, temperatures, disks
sed "s|HOME_DIR|$HOME|g" com.homelab.agent.plist > ~/Library/LaunchAgents/com.homelab.agent.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.homelab.agent.plist
launchctl print gui/$(id -u)/com.homelab.agent | grep -E 'state|pid'
```
- **It's a LaunchAgent**, so it runs in your login session; `osascript` restart and shutdown need that.
  On a headless Mac, turn on automatic login. `KeepAlive` relaunches it whenever it exits.
- **If macOS kills it on launch (`killed: 9`),** run `codesign -s - agent-mac`.
- **The first remote restart** asks for Automation permission on the Mac's own screen. Approve it once.

### Linux: hub and/or agent (systemd)
> **Untested:** the code builds and its tests pass for Linux, but these systemd units have not yet been run on a real Linux machine. Treat them as a starting point, and please open an issue if something needs fixing.

See the install comments at the top of `deploy/homelab-hub.service` and `deploy/homelab-agent.service`:
```bash
sudo cp deploy/homelab-*.service /etc/systemd/system/ && sudo systemctl daemon-reload
sudo systemctl enable --now homelab-hub homelab-agent
```
- The hub unit runs as a dedicated `homelab` user, with a hardened sandbox.
- The agent runs as root only so power actions (`systemctl suspend`, `reboot`, `poweroff`) work. Without power actions, give it its own user.

## Configuration reference

### `hub.json`
| Key | Meaning |
|---|---|
| `listen` | `"127.0.0.1:8080"`. Keep it on loopback and publish with `tailscale serve` |
| `admin.user`, `admin.password_hash` | Dashboard login. The hash comes from `hub -hash-password` (bcrypt). **Required:** the hub won't start without it |
| `devices` | `name → token hash`. The name is the machine's id in the dashboard and API |
| `api_tokens` | `name → {hash, actions}`. `actions` is `["*"]`, a subset of `wake, sleep, restart, shutdown, script, kill, gamemode`, or `[]` for read-only |
| `wol` | `name → {mac, broadcast}`. `broadcast` is the LAN broadcast (`a.b.c.255`), or the machine's own IP for Wi-Fi |
| `audit_log` | Path of the JSON-lines audit file (default `audit.log`) |

### Agent config (`agent.json`)
| Key | Meaning |
|---|---|
| `hub` | `wss://<HUB_HOST>/ws/agent`. On the hub machine itself: `ws://127.0.0.1:8080/ws/agent` |
| `token` | This machine's device token |
| `power` | `true` allows sleep, restart and shutdown (default `false`) |
| `kill` | `true` allows killing a listed process (default `false`) |
| `scripts` | `name → {cmd, args, timeout_s, detach}`. The **only** programs the hub can run. `timeout_s` defaults to 60, max 300. `detach` starts it without waiting |
| `game_mode` | `{games, on, off}`. `games` are exe names that switch it on automatically; `on` and `off` are script names |
| `lhm_url` | Optional LibreHardwareMonitor endpoint, for Windows CPU temperatures |

Agent flags: `-config`, `-log <file>` (10 MB cap), `-dump` (print one snapshot and exit).
Hub flags: `-config`, `-log`, `-gen-token`, `-hash-password`.

**What the agent samples, and how often:**
- Every 5s: CPU, RAM, network.
- Every 10s: GPU and LHM temperature.
- Every 30s: disks and the top 8 processes.

In game mode the slower items run half or a third as often. The agent runs at below-normal priority, on one OS thread.

## Wake-on-LAN notes

- The **hub** sends the magic packet, so it must be on the same LAN as the target. WoL doesn't cross Tailscale.
- Use the **directed broadcast** (`a.b.c.255`), not `255.255.255.255`. On a hub with Tailscale or
  Hyper-V adapters, a global broadcast can leave through the wrong one.
- **Windows targets:**
  - Enable WoL in the BIOS.
  - Enable *Wake on Magic Packet* in the adapter's advanced properties, and disable *Wake on Pattern Match*.
  - Allow the adapter to wake the PC with `powercfg /deviceenablewake "<adapter name>"`, then check it with `powercfg /devicequery wake_armed`.
  - **Turn off Fast Startup.** Otherwise "shut down" is really a hibernate, and WoL from it often fails.
- **Wi-Fi targets (WoWLAN):**
  - **Expect waking from sleep only.** After a full shutdown the Wi-Fi card is off.
  - Many routers don't deliver broadcasts to a sleeping Wi-Fi client. What works:
    1. Reserve the target's IP in the router's DHCP settings.
    2. In `hub.json`, set `"broadcast"` to the **target's own IP** (unicast).
    3. Add a **static ARP entry** on the hub, so it never has to ask the network for the sleeping card's MAC.
       The card often won't answer ARP while asleep, and without the entry the packet is never sent:
       ```powershell
       netsh interface ipv4 add neighbors "<HUB_LAN_ADAPTER>" <MAIN_PC_LAN_IP> <main-pc-mac-with-dashes>   # Windows hub (persistent)
       ```
       ```bash
       sudo ip neigh replace <MAIN_PC_LAN_IP> lladdr <MAIN_PC_MAC> dev <iface> nud permanent        # Linux hub
       ```
       The Linux entry doesn't survive a reboot; re-add it from a boot script or systemd unit.
  - Keep the adapter's *ARP offload* and *GTK rekey offload* on, so the sleeping card stays associated with the router.
- After a dashboard **Sleep**, the hub drops the connection 3s later, so the card shows offline with a Wake button straight away.

## API reference

Base URL: `https://<HUB_HOST>`. Send `Authorization: Bearer <api token>` with every request.

| Method and path | Scope | Returns |
|---|---|---|
| `GET /api/machines` | any token | `[{name, online, last_seen, wol, hello, stats}]`, sorted by name |
| `GET /api/machines/{name}` | any token | one machine |
| `POST /api/machines/{name}/actions` | the token's `actions` must allow it | `{"ok": bool, "output": "..."}`, after the agent replies |
| `GET /api/audit` | `["*"]` only | the last 50 actions, newest first |

Action bodies (`Content-Type: application/json`):
```json
{"action":"wake"}            {"action":"sleep"}   {"action":"restart"}   {"action":"shutdown"}
{"action":"script","args":{"name":"flush-dns"}}
{"action":"kill","args":{"pid":1234,"name":"chrome.exe","start":1700000000000}}
{"action":"gamemode","args":{"on":true}}
```
- **Check `ok`, not just the HTTP status.** An offline target returns `200` with `{"ok":false,"output":"main-pc is offline"}`.
- **Errors:**
  - `401`: bad or missing token.
  - `403`: the action is outside the token's scope.
  - `404`: unknown machine.
  - `415`: the body isn't JSON.

`stats` is the agent's latest snapshot, exactly as it was sent. **Fields that aren't available are left out,
not set to `null`** (for example `cpu.temp_c` without LHM, or `gpu` on a Mac), so use optional access.

**Units:**
- `ts`, `last_seen`: Unix seconds.
- `procs[].start`: Unix ms.
- Memory and disk: bytes.
- `net`: bytes/s.
- `cpu.pct`: % of the whole machine.

```bash
curl -s -H "Authorization: Bearer $TOKEN" https://<HUB_HOST>/api/machines/server
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
     -d '{"action":"wake"}' https://<HUB_HOST>/api/machines/main-pc/actions
```

## iPhone

**Connect first:** the iPhone needs Tailscale. Turn on **VPN On Demand** in the Tailscale app, so it connects automatically.

**Shortcuts (Wake / Sleep buttons).** Make a shortcut with **Get Contents of URL**:
- URL: `https://<HUB_HOST>/api/machines/<name>/actions`
- Method: **POST**
- Header: `Authorization: Bearer <token>`
- Request Body: **JSON**, with `action` = `wake` (or `sleep`)

Then add **Get Dictionary Value** (`output`) and **Show Notification**. Give it a token scoped to
`["wake","sleep"]`, so a lost phone can't run scripts or kill processes.

**Scriptable widget (`ios/fleet-widget.js`).**
1. Set `HUB` at the top of the script to `https://<HUB_HOST>`, and edit `DEV` so each `id` matches a machine's name in the hub.
   Paste it into [Scriptable](https://scriptable.app) and run it once.
   It asks for a **read-only** token (`"actions": []`) and stores it in the iOS Keychain.
2. Add a Large Scriptable widget to the Home Screen and pick the script.

Each row shows an icon, the name, a temperature (CPU, otherwise GPU, red above 80°C), uptime, RAM and disk bars
(orange above 85%) and CPU %. An offline machine is greyed out with how long ago it was last seen. When the hub
can't be reached, the widget shows the last good data and the header says *Not updated*. Set `MOCK = true` to
preview the layout without a hub.

## Development

```bash
go vet ./... && GOOS=windows go vet ./... && GOOS=darwin GOARCH=arm64 go vet ./cmd/agent
go test ./...
```
The tests cover:
- Change detection and parsing: sensors, nvidia-smi, LHM, disk filtering.
- Game-mode state, and the kill guards.
- Token and session auth with every scope, plus the CSRF, DNS-rebinding and `tailscale serve` header handling.
- Offline detection, the fast offline after sleep, and the magic packet.

```
cmd/agent/   config + hub connection, sampling, actions (kill, scripts, game mode), LHM, per-OS power/priority
cmd/hub/     WS ingest + history, action/read API + WoL, login/sessions/tokens, embedded web UI
internal/    size-capped log file
deploy/      Task Scheduler (Windows), launchd (macOS), systemd (Linux)
ios/         Scriptable widget
```

## Roadmap

- **History:** persist it (SQLite), and add a `/api/machines/{name}/history` endpoint with graphs.
- **Alerts:** temperature, disk-full and machine-offline alerts, as push notifications.
- **Logins:** persist sessions across hub restarts, and optional multi-user login.
- **Linux:** power actions through a polkit rule, so the agent doesn't need root.
- **macOS:** signed and notarized binaries.
- **Hardware:** AMD GPU support (non-NVIDIA).

## License

[MIT](LICENSE) © 2026 Kevin Mangroo
