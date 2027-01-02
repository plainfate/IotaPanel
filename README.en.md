# IotaPanel

[![License: Apache 2.0](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8.svg)](https://go.dev/)
[![GitHub](https://img.shields.io/badge/GitHub-plainfate%2FIotaPanel-181717.svg?logo=github)](https://github.com/plainfate/IotaPanel)
[![](https://img.shields.io/badge/powered_by-dsh-4D6BFE?style=flat-square&logo=deepseek&logoColor=white)](https://github.com/deepseek-ai/deepseek-harness)

[Chinese](README.md) · [Changelog](CHANGELOG.md) · [Development](DEVELOPMENT.md)

> 🤖 **AI-assisted development disclosure**: parts of this project were built with the help of AI coding
> assistants (code review, bug fixing, test coverage, documentation). Every change was reviewed and verified
> by the maintainer before merging. AI-generated code can still be wrong — review it yourself before running
> it in production. See [DEVELOPMENT.md §8](DEVELOPMENT.md#8-关于-ai-辅助开发重要声明) for the exact scope.

> Current release: **v0.5.1** · building from source requires **Go 1.25+** · License: **Apache-2.0**

## What it is

IotaPanel is a **microkernel** application framework for Linux servers: one small Go binary with
plugins hosted in a single process. The core owns exactly three things — user authentication, the
reverse proxy gateway and plugin scheduling. File management, monitoring, a web terminal, an MCP
agent: all of that is a plugin, and the core implements none of it.

Starting with **0.4.0-beta.1**, the 10 official plugins are linked into the `panel` binary and
served as in-process HTTP handlers — **one process hosts multiple plugins**, with no per-plugin
child processes. Third-party plugins with a `manifest.command` can still run as external
processes in compatibility mode.

Each plugin is an independent process on its own port, spawned by the core and reachable only
through it. The two sides communicate over environment variables and a port map file — no shared
memory, no in-process calls. Any language works (Go, Rust, Python, Node.js, shell) as long as the
process listens on `$PLUGIN_PORT`. That **process isolation** is why a crashing plugin cannot take
the panel down.

Plugins start **lazily**: after boot only the core runs; a plugin process is spawned when its menu
is first opened (about 1-2 seconds) and reclaimed once idle, leaving the core at roughly 8MB
resident. Features nobody uses cost nothing.

**Unified theming**: five themes (Sage / Ocean / Rose / Lilac / Mono grayscale) plus a light/dark
mode switch. The core panel and all 10 official plugin pages share one set of theme tokens; themes
and appearance mode are selectable in the settings page.

**Bilingual plugin pages**: all 10 official plugin pages follow the language selected in the
settings page (Chinese / English, synced through `localStorage('mp-lang')` and `postMessage` via
`panel-plugin-i18n.js`). Plugin manifests support `title_en` / `description_en` / `menus[].title_en`,
so the sidebar, plugin center, drawer and setup wizard also show English plugin names and
descriptions. Code blocks, command previews and query results can be clicked to copy
with a toast confirmation (`panel-plugin-ui.js`). Dynamic text returned by plugin backends — such
as cron's human-readable schedule descriptions and some error/warning messages — may still be in
Chinese.

**Official plugin center**: the Plugins page installs bundled official plugins in one click and
shows installed/updateable versions with one-click updates (keeping keepalive settings and install
time; running plugins are stopped before the update and restarted afterwards).

> ✨ **v0.5.1 highlights**: five themes + light/dark mode across the core and every official plugin
> page; official plugin center with one-click updates; bilingual, more polished plugin UIs (click to
> copy, disabled/retry states during loading, mobile touch and narrow-screen layout, terminal A-/A+
> font sizing, copyable SQL/results and firewall commands); fixed terminal `xterm.css` placeholder
> and default working directory, and async docker compose detection so cold start no longer times
> out. `panel reset-password` recovers a forgotten admin password. See [CHANGELOG.md](CHANGELOG.md)
> for security hardening (trusted-proxy client IP, 64 KiB core API body limit, API session revocation).

> ⚠️ **A public deployment must be fronted by HTTPS.** The panel listens on plaintext HTTP
> `:8787` by default; exposing that port directly to the internet lets anyone on the network
> path read the admin password and the session cookie. Use the built-in `https-front` plugin
> (self-signed certificate, an existing certificate, or Let's Encrypt ACME) or terminate TLS in
> Nginx/Caddy. Behind a trusted reverse proxy, set `PANEL_TRUST_PROXY=1` so the panel detects
> HTTPS and the original host correctly.

## Quick start

### 1. Build locally (Go 1.25+)

```bash
./build.sh
# output: bin/panel — self-contained binary, web UI and official plugin bundles embedded
```

### 2. Run a development build

```bash
PANEL_HOME=/tmp/iotapanel-dev ./bin/panel
# listens on :8787 on all interfaces (IPv4 + IPv6); open http://127.0.0.1:8787 for the setup wizard
# loopback only:  PANEL_HOME=/tmp/iotapanel-dev LISTEN_ADDR=127.0.0.1:8787 ./bin/panel
```

`LISTEN_ADDR` accepts `:8787` (all interfaces, dual stack, default), `0.0.0.0:8787` (IPv4 only)
or `127.0.0.1:8787` (loopback only). On an installed system, edit `LISTEN_ADDR` in
`<install dir>/etc/.env` and run `systemctl restart iotapanel`.

> 🔑 **First-time setup requires a one-time token (since v0.3.16).** It exists so that nobody who
> can merely reach the port can create the admin account before the operator opens a browser. On
> first boot the panel generates the token, stores it as `PANEL_SETUP_TOKEN` in
> `<install dir>/etc/.env` and prints it **once** to the startup output — it is deliberately
> **never written to the log file**. Enter it in the wizard before creating the admin account;
> setup completion invalidates it immediately and clears the line in `.env`. Wrong tokens are
> rate-limited per source IP. Lost it? `grep PANEL_SETUP_TOKEN <install dir>/etc/.env`, or
> `journalctl -u iotapanel -n 50 | grep setup_token`. The file is mode `600` because it also
> holds the session signing secret `JWT_SECRET`; `etc/`, `data/` and `logs/` are `700`.

### 3. Install from a GitHub release (Linux)

Match the archive to the server CPU (`x86_64` → `linux-amd64`, `aarch64`/`arm64` →
`linux-arm64`); the panel does not detect the architecture for you.

```bash
curl -fLO https://github.com/plainfate/IotaPanel/releases/download/v0.5.1/iotapanel-0.5.1-linux-amd64.tar.gz
tar xzf iotapanel-0.5.1-linux-amd64.tar.gz
cd iotapanel-0.5.1-linux-amd64 && bash install.sh -d /data/panel --port 8787
```

`install.sh` verifies the published `.sha256` when available and runs the binary's `-version`
check to catch a wrong architecture or a corrupt download. Flags: `-d/--dir` (default
`/data/panel`), `-p/--port`, `--no-systemd`, `--url`, `--sha256`. Upgrading replaces `bin/panel`
only; `.env`, `panel.json` and the plugin directories are untouched. Windows and macOS archives
ship no `install.sh`: extract and run `bin/panel.exe` / `bin/panel`.

### 4. Package for several platforms

```bash
./package.sh                                     # linux-amd64 linux-arm64 windows-amd64 windows-arm64 darwin-amd64 darwin-arm64
./package.sh --targets linux-amd64,linux-arm64   # selected targets only
./package.sh --version 0.5.1                    # custom version string
```

Artifacts land in `dist/` with a `.sha256` file. Linux archives embed all 10 official plugins,
macOS 7 and Windows 6 (see [Platform support](#platform-support)).

## Directory layout

```text
/data/panel/                     # install directory, chosen at install time
├── bin/
│   └── panel                    # core binary (~18MB on disk, ~8MB resident when idle)
├── etc/
│   ├── .env                     # PANEL_HOME, LISTEN_ADDR, JWT_SECRET, IDLE_TIMEOUT, PANEL_SETUP_TOKEN
│   └── port-map.json            # port map: plugin name -> {port, pid}
├── plugins/                     # one directory per plugin
│   ├── file-manager/
│   │   ├── manifest.yaml        # metadata: menu entries, version, entry point
│   │   ├── bin/file-manager     # the plugin process (any language)
│   │   └── web/                 # the plugin's own frontend assets
│   └── hello/
├── data/
│   └── panel.json               # lightweight JSON store: users, plugins, sessions, settings
└── logs/
    ├── panel.log                # core log
    └── plugins/<name>.log       # per-plugin process output
```

## Architecture

### Core responsibilities (only these three)

| Module | Responsibility |
|---|---|
| User authentication | PBKDF2 password hashing + HMAC-signed session cookie |
| Reverse proxy gateway | `/p/<plugin>/*` → plugin process port (`httputil.ReverseProxy`) |
| Plugin process management | lazy start, idle exit, keepalive, port mapping |

### Lazy start, idle exit, keepalive

1. **Dormant by default.** A fresh boot starts the core only; no plugin process is running.
2. **Lazy start (port claim).** A request for `/p/<name>/` makes the core start the plugin
   synchronously: pick a free port from the pool (default `19000-19999`), inject `PLUGIN_PORT`,
   `PLUGIN_BIND`, `PLUGIN_NAME`, `PANEL_HOME`, `IOTAPANEL_VERSION`, run the manifest `command`,
   poll the port until ready (about 1-2 seconds), record the mapping in `port-map.json`.
   Concurrent clicks wait for the same start instead of spawning twice, and the global lock
   never covers disk or process work, so a cold start does not block the rest of the panel.
3. **Idle exit.** A plugin with no requests for `IDLE_TIMEOUT` (default 5 minutes) is reclaimed.
   The mechanism is **event driven** — each request resets the timer, so there is no sweeper
   goroutine and no heartbeat polling.
4. **Keepalive.** With the switch on the process stays resident: the core skips keepalive
   plugins on `SIGTERM`, and after a core restart it reclaims their ports from `port-map.json`
   and keeps using the very same processes. Ports still held by a leftover process after a
   crash are reused as well; entries whose process no longer matches the plugin binary are
   dropped.

## Writing a plugin

Every plugin is one directory with a `manifest.yaml`. The full walkthrough is in
[DEVELOPMENT.md](DEVELOPMENT.md).

```yaml
name: my-plugin           # unique id, must match the directory name
title: My Plugin          # label injected into the sidebar
version: 0.1.0
author: someone
description: one-line summary
language: go              # language tag, display only
command: bin/my-plugin    # entry point (executable or script, relative to the plugin dir)
bind: 127.0.0.1           # listen address; external traffic goes through the panel gateway
menus:                    # one or more sidebar entries
  - title: My Plugin
    icon: 🧩
    path: /               # path inside the plugin; the iframe points at /p/<plugin>/<path>
    section: tools
```

| Injected variable | Meaning |
|---|---|
| `PLUGIN_PORT` | The assigned port — the plugin **must** listen on it |
| `PLUGIN_BIND` | Listen address (= `manifest.bind`) |
| `PLUGIN_NAME` | Plugin name |
| `PANEL_HOME` | Panel install directory |
| `IOTAPANEL_VERSION` | Core version |

A minimal Go plugin is just an HTTP server on that port:

```go
package main

import (
	"log"
	"net/http"
	"os"
)

func main() {
	addr := os.Getenv("PLUGIN_BIND") + ":" + os.Getenv("PLUGIN_PORT")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte("<h1>Hello from " + os.Getenv("PLUGIN_NAME") + "</h1>"))
	})
	log.Printf("listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
```

Test it standalone with `PLUGIN_PORT=19000 PANEL_HOME=/data/panel ./bin/my-plugin`. Dropping the
directory into `<install dir>/plugins/<name>/` and restarting the core registers it and its menu
appears; distribute it as `tar czf my-plugin.tar.gz my-plugin/`, or let users install the same
archive from a URL or GitHub release link (optional SHA256 check). Plugin processes inherit only
a whitelisted set of environment variables, so `JWT_SECRET` never reaches them.

> ⚠️ **Security defaults.** Plugins bind `127.0.0.1` unless the manifest says otherwise, so
> external traffic can only enter through the gateway (`/p/<plugin>/*`). Use `bind: 0.0.0.0`
> only for endpoints that really need direct exposure (SMTP, webhooks). The panel runs as root,
> so a plugin has the panel's privileges — **process isolation is not a security sandbox**.
> Install only plugins you trust and check the SHA256 of anything fetched from a URL.

## CLI commands

After `install.sh`, a `panel` command is linked into `/usr/local/bin`; from a source checkout use
`./bin/panel` instead.

```bash
panel status      # install dir, listen address, PID, number of running plugins
panel start       # start (systemctl when installed via systemd, detached process otherwise)
panel stop        # stop (keepalive plugin processes survive and keep their ports)
panel restart     # restart
panel log         # core log (panel log -n 200 for a specific number of lines)
panel reset-password  # forgotten password: stop service → generate a strong random password →
                      # write to DB and revoke all sessions → restore service → print it to the terminal
panel uninstall   # stop the service, remove the systemd unit and command, keep the data
panel version     # version string
panel help        # help
```

With a systemd installation, `start`/`stop`/`restart` are `systemctl {start,stop,restart}
iotapanel`, while `status` and `log` read the panel's own state. Login is single-account,
single-session: a new login invalidates the previous one. The login page offers "remember me"
(30 days); without it the session ends when the browser closes.

`panel reset-password` recovers access when the admin password is forgotten: it stops the service,
generates a strong random password, writes it to the database and revokes all existing sessions
(including API sessions), restores the service's previous state, and prints the new password only
to the terminal. If the panel was not running, it does not start it.

## REST API overview

All endpoints are served by the core on the same port as the UI and need an authenticated session
cookie, except the setup endpoints and the whitelisted `POST /p/mcp-agent/mcp`.

| Method | Path | Description |
|---|---|---|
| POST | `/api/login` / `/api/logout` | Sign in / sign out |
| GET | `/api/status` | Core status (version, running plugin count, …) |
| GET | `/api/setup/state` | Whether the panel has been initialised |
| POST | `/api/setup/start` | Setup wizard (create admin + install plugins) |
| GET | `/api/setup/status` | Setup progress polling |
| GET | `/api/plugins` | Installed plugins (menus, runtime state) |
| GET | `/api/store` | Official plugin center catalog (`installed_version`, `update_available`) |
| POST | `/api/plugins/{name}/start` `/stop` `/restart` | Process control |
| POST | `/api/plugins/{name}/keepalive` | Toggle keepalive |
| GET | `/api/plugins/{name}/log` | Plugin log (tail read) |
| DELETE | `/api/plugins/{name}` | Uninstall |
| POST | `/api/store/install-url` | Install a plugin package from a URL (SHA256 verification) |
| POST | `/api/store/{name}/install` | One-click install/update of an embedded official plugin (updates preserve keepalive and install time; running plugins stop first and restart afterwards) |
| GET/PUT | `/api/settings` | Idle timeout and other settings |
| GET | `/api/account` | Account info (username, created, last login) |
| POST | `/api/account/password` | Change password (other sessions are signed out) |
| GET | `/api/account/sessions` | List login sessions (with `api` flag) |
| POST | `/api/account/sessions/revoke` | Revoke one session |
| POST | `/api/account/sessions/revoke-all` | Revoke every session except the current one |
| GET/PUT | `/api/security` | Login policy (failure limit / lockout minutes) |
| GET | `/p/{name}/*` | Plugin page reverse proxy entry point |

## Platform support

The core behaves identically on Linux, macOS and Windows; plugins differ where they depend on
platform capabilities:

| Plugin | Linux | macOS | Windows | Notes |
|---|---|---|---|---|
| `hello` | ✅ | ✅ | ✅ | example plugin, standard library only |
| `file-manager` | ✅ | ✅ | ✅ | owner column reads `-` on Windows; disks enumerated per platform |
| `resource-monitor` | ✅ | ⚠️ | ⚠️ | relies on `/proc`; some metrics missing on macOS, disk capacity not collectable on Windows (API returns a `degraded` note, other metrics work) |
| `https-front` | ✅ | ✅ | ✅ | TLS reverse proxy and certificate management, standard library only |
| `mcp-agent` | ✅ | ✅ | ✅ | on Windows commands go through `cmd /c`, and timeouts kill the whole process tree |
| `cron` | ✅ | ✅ | ⚠️ | needs the system `crontab`; Windows has no cron, so the page says the platform is unsupported |
| `firewall` | ✅ | ⚠️ | ⚠️ | needs one of `ufw` / `nft` / `iptables` / `firewalld` — Linux-only tools; other platforms show "unsupported platform" |
| `database` | ✅ | ⚠️ | ⚠️ | drives the `mysql` / `mysqldump` CLI; without a client the page tells you to install `default-mysql-client` |
| `docker` | ✅ | ⚠️ | ⚠️ | needs the `docker` CLI; compose works with either `docker compose` (v2) or `docker-compose` (v1), probed at startup |
| `terminal` | ✅ | ✅ | ❌ | needs a pseudo-terminal (PTY). **Windows has no PTY**, so the feature cannot work there — the page says so and suggests SSH instead |

> ⚠️ Not a failure: the affected plugin returns an explicit degraded notice and the page still
> opens, nothing fails silently. Release packages embed a per-platform subset: **Linux 10 plugins,
> macOS 7** (without firewall / database / docker) and **Windows 6** (also without `terminal`).

## License

Released under the **Apache License 2.0** (SPDX: `Apache-2.0`). Use, modification, copying and
redistribution — including commercially — are permitted provided the copyright notice and a copy of
the licence are retained; the software is provided "as is", without warranty of any kind. See
[LICENSE](LICENSE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
