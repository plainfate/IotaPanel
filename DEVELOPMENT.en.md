# IotaPanel Development Guide (step by step)

> This is the English translation of [DEVELOPMENT.md](DEVELOPMENT.md). If they diverge, the Chinese version and the code are authoritative.
>
> This guide is for developers encountering this project for the first time, starting from zero: prepare the environment → run it → understand the framework → develop plugins → release.
> It uses commands you can copy and run directly and complete, runnable code examples throughout, explaining **why** each step is done.
> If you only want to install/use the panel, see [README.md](README.md) instead; this guide assumes you intend to **modify the code or write plugins**.
>
> 📌 This project is the renamed version of **MicroPanel**: formerly MicroPanel ([github.com/plainfate/IotaPanel](https://github.com/plainfate/IotaPanel)), now renamed to **IotaPanel**, licensed under Apache-2.0.
>
> [README](README.en.md) · [Changelog](CHANGELOG.md) · [Contributing](CONTRIBUTING.en.md) · [中文](DEVELOPMENT.md)

---

## Table of Contents

1. [Environment setup](#1-environment-setup)
2. [Run in five minutes](#2-run-in-five-minutes)
3. [Framework overview](#3-framework-overview)
4. [Core modules](#4-core-modules)
5. [Plugin development (step-by-step)](#5-plugin-development-step-by-step)
6. [Core development guide](#6-core-development-guide)
7. [FAQ](#7-faq)
8. [Official plugin center and embedded plugin updates](#8-official-plugin-center-and-embedded-plugin-updates)
9. [Contributing and PR process](#9-contributing-and-pr-process)
10. [MCP Agent development](#10-mcp-agent-development)
11. [Performance and resource baseline](#11-performance-and-resource-baseline)
12. [AI-assisted development (important disclosure)](#12-ai-assisted-development-important-disclosure)

Appendix: [Official plugins](#appendix-official-plugins)

> Version covered by this document: **v0.5.1.1**. If your code differs from what is described here, `CHANGELOG.md` and the code are authoritative (this file is updated along with them).

---

## 1. Environment setup

| Dependency | Version | Notes |
|---|---|---|
| Go | **1.25+** | `go.mod` declares `go 1.25.0`; this repo was tested on go1.26.7, and the current development machine runs go1.27.5. Versions below 1.25 will not compile |
| gzip | Any | Used by `build.sh` to compress embedded plugins (included in most systems) |
| bash | Any | `build.sh` / `package.sh` / `scripts/e2e-plugins.sh` are all bash scripts; **Git Bash is required on Windows** — `cmd`/PowerShell cannot run them directly |
| git / curl | Any | Version control and downloading dependencies |
| Python 3 | Optional | Only needed when writing "Shell/Python plugins" |

Platform differences (as of 0.5.1.1):

| Capability | Linux | macOS | Windows |
|---|---|---|---|
| Core (auth / gateway / plugin scheduling) | ✅ | ✅ | ✅ |
| All ten official plugins compile | ✅ | ✅ | ✅ (`terminal` compiles but **cannot run**: Windows has no PTY) |
| `panel start/stop/status/log` CLI | ✅ | ✅ | ❌ Depends on `pgrep`/`nohup`/`systemctl`/`/proc`; on Windows run `bin\panel.exe` directly |
| `./build.sh` / `./package.sh` | ✅ | ✅ | ✅ (Git Bash) |

Check the environment:

```bash
go version        # requires >= go1.25
gzip --version
bash --version
```

> When fetching Go dependencies is slow or fails on networks in mainland China, set a proxy and retry:
> ```bash
> export GOPROXY=https://goproxy.cn,direct
> ```

---

## 2. Run in five minutes

```bash
git clone https://github.com/plainfate/IotaPanel.git
cd IotaPanel

# 1. Build (compile official plugins and embed them + compile core → bin/panel, about 30 seconds)
./build.sh

# 2. Run the dev instance (put data in /tmp/mp-dev so the system is not polluted)
PANEL_HOME=/tmp/mp-dev LISTEN_ADDR=127.0.0.1:8787 ./bin/panel

# 3. Open http://127.0.0.1:8787 in a browser
#    On first visit, the setup wizard opens: enter the "one-time setup token" first, then create the admin account and select basic plugins
```

**Setup token (since v0.3.12)**: before initialization, the panel generates `PANEL_SETUP_TOKEN` and writes it to `<PANEL_HOME>/etc/.env`,
and prints it **once** in the startup log (only to the terminal / journal, never to `logs/panel.log`). To get it:

```bash
grep PANEL_SETUP_TOKEN /tmp/mp-dev/etc/.env
```

Once the account is created, the token is immediately invalidated (that line in `.env` is cleared).

```bash
# 4. Run tests (in another terminal)
go test ./...                                    # Unit/integration tests, about 30 seconds
go test -tags e2e -count=1 ./internal/e2e/       # End-to-end tests that spawn real processes, about 30 seconds
./scripts/e2e-plugins.sh                         # Official plugin smoke script (Linux/macOS/Git Bash)
```

**Key point**: `PANEL_HOME` is the panel's "home" — all data (database, plugins, logs, configuration) lives under this directory, and deleting it resets the panel. Using `/tmp/xxx` during development is the most hassle-free option.

> `go test -race` requires a C compiler (cgo). Without gcc on the machine it reports `-race requires cgo`;
> leave these checks to CI (`build.yml` runs `go test -race ./...`).

---

## 3. Framework overview

### 3.1 Architecture at a glance

```text
Browser
  │  HTTP(S) request
  ▼
┌──────────────── Panel core (single Go binary, ~8MB resident) ────────────────┐
│  HTTP server :8787                                                           │
│  ├─ Static frontend (embedded HTML/CSS/JS: login page / main UI / wizard)    │
│  ├─ REST API (/api/*: auth, plugin management, settings, account...)         │
│  └─ Reverse proxy gateway (/p/<plugin-name>/*: forward to plugin with auth)  │
│  Components: config · db · auth · plugins (process manager) · gateway        │
└──────────────────────────────────────────────────────────────────────────────┘
  │  On-demand cold start: inject env vars + allocate port
  ▼
┌─ Plugin process A (any language, own process, own port) ─┐  ┌─ Plugin process B ─┐
│ e.g. file-manager / terminal / your own plugin            │  │   ...             │
└───────────────────────────────────────────────────────────┘  └───────────────────┘
```

**Design philosophy (remember these three points and you won't get lost reading the code)**:

1. **The core does only three things**: user authentication, reverse proxy gateway, and plugin process management. It contains no "ops features" (file management, monitoring... are all plugins).
2. **Plugin = independent process**: it communicates with the core only via "environment variables + HTTP + port mapping", sharing no memory and making no in-process calls. If a plugin crashes, the core is fine; when the core restarts, it does not kill keepalive plugins.
3. **On-demand startup**: only the core runs at boot; plugins are started when you click a menu item, and exit automatically when idle.

### 3.2 Directory layout

```text
IotaPanel/
├── cmd/panel/                # Core entry point (main.go startup flow + cli.go CLI)
├── internal/
│   ├── config/               # Config: .env / env var parsing, setup token
│   ├── db/                   # Storage: lightweight JSON (users/plugins/sessions/settings)
│   ├── auth/                 # Auth: PBKDF2 password hash + HMAC session tokens
│   ├── plugins/              # Plugin manager: lifecycle + install/uninstall (most important module)
│   ├── gateway/              # Reverse proxy gateway (/p/<name>/*)
│   ├── api/                  # REST API and page routes (all HTTP entry points)
│   ├── e2e/                  # E2E tests (//go:build e2e, excluded from go test ./... by default)
│   └── embed/                # Embedded assets:
│       ├── web/              #   Frontend (pure HTML/CSS/JS, embedded at compile time)
│       │   ├── css/panel-theme.css  #   Theme tokens shared by core and all official plugins
│       │   ├── js/panel-theme.js    #   Theme sync script (localStorage + storage/postMessage)
│       │   ├── js/panel-shared.js    #   Shared pure helpers (esc/api/pageToast)
│       │   ├── js/panel-plugin-i18n.js  # Shared zh/en switch for official plugin pages (window.PLUGIN_I18N / MPI18N)
│       │   ├── js/panel-plugin-ui.js    # Shared click-to-copy and toast for official plugin pages (MPUI)
│       └── plugins/          #   Official plugin packages (generated by build.sh; .keep is tracked so a clean clone compiles)
├── plugins/                  # Official plugin sources (10: including cron/firewall/database/docker, etc.)
├── scripts/                  # Helper scripts (plugins.sh plugin list; e2e-plugins.sh / e2e-plugins.ps1 smoke tests)
├── build.sh                  # Build script (compile & embed plugins + compile core; appends .exe for Windows targets automatically)
├── package.sh                # Multi-platform packaging script (4-platform dist/*.tar.gz + .sha256, with line-ending self-check)
├── install.sh                # One-click install script (deploy + systemd + panel command + token hint)
├── README.md / README.en.md  # Chinese / English README
├── CHANGELOG.md              # Changelog (must be updated for every release)
├── DEVELOPMENT.md            # Chinese version of this file (English: DEVELOPMENT.en.md)
├── .gitattributes            # Enforce LF (otherwise Windows checkout puts CRLF into release archives)
└── .github/workflows/        # CI: build + vet + gofmt gate + test -race + six-target cross-compile
```

Very few dependencies: the core only uses `gopkg.in/yaml.v3` (manifest parsing) and `golang.org/x/crypto` (ACME/crypto helpers);
the terminal plugin additionally uses `creack/pty` and `gorilla/websocket`.

---

## 4. Core modules

### 4.1 Entry point `cmd/panel/main.go` — startup flow

What `main()` does, in order:

1. **Parse CLI arguments**: `panel version/start/stop/restart/status/log/reset-password/uninstall/help` go through `runCLI`; `panel serve` (or no arguments) actually starts the server. **Unknown arguments cause an error exit** (they are not treated as starting the server).
2. **Set memory limit**: `GOMEMLIMIT=48MB` (can be overridden by an environment variable), preventing burst requests from inflating resident memory.
3. **Load config** via `config.Load()`: resolve `PANEL_HOME` → read `.env` → assemble config (listen address, JWT secret, idle timeout, port pool).
4. **Write runtime marker** `/tmp/iotapanel-home` (0600) so `panel start` can recover the install directory when not under systemd (skipped on Windows to avoid leaving junk in the drive root).
5. **Open database** via `db.Open()`: automatically falls back to `.bak` when corrupted, and saves the bad file as `.corrupt`; the result of `OpenWarning()` is logged as a WARN.
6. **Scan plugin directory** via `syncPluginsFromDir()`: plugins manually placed under `<home>/plugins/` are registered automatically (copy-to-install); those failing manifest validation are skipped with a warning.
7. **Generate setup token** (only when no admin exists yet): `config.EnsureSetupToken()` → **printed only to the terminal/log stream, never written to `logs/panel.log`**;
   the log file only records the line saying "the token is in etc/.env".
8. **Create plugin manager** `plugins.NewManager()` + `Load()`: read `port-map.json` and reclaim plugin processes that are still alive
   (on reclaim, verify that "the image of this PID actually belongs to this plugin's directory", preventing PID reuse from proxying requests to an unrelated process).
9. **Create HTTP server** via `api.NewServer()` and start listening; when listening on all interfaces over cleartext, print a WARN saying it is listening on cleartext HTTP on all NICs.
10. **Shutdown order** (upon receiving SIGTERM/SIGINT): first `httpSrv.Shutdown` (drain, give in-flight requests 5 seconds) → parallel `mgr.Shutdown()`
    (stop only non-keepalive plugins) → explicit `database.Close()` to flush to disk → `os.Exit(0)`.
    Note that `os.Exit` does not run `defer`, so flushing must be called explicitly, otherwise "restart immediately after changing settings" would lose settings.

`panel reset-password` is the CLI rescue entry point when the admin password is forgotten: stop the service → generate a strong random new password → write to the DB and revoke all sessions (including API sessions) → restore the previous service state → print the new password in the terminal; if the panel was not running beforehand, it **will not** start the service as a side effect.

### 4.2 Configuration `internal/config/config.go`

Configuration precedence: **environment variables > `.env` file** (`<home>/etc/.env`, environment variables win). `.env` is parsed only into an in-memory map and
**is not written into the process environment** (otherwise `JWT_SECRET` would leak to every plugin child process via `os.Environ()`).

| Environment variable | Default | Description |
|---|---|---|
| `PANEL_HOME` | Auto-derived or `/data/panel` | Install directory. Resolution order: env var → binary location (`<dir>/bin/panel` → parent directory) → `/data/panel`; if `PANEL_HOME` in `.env` points elsewhere, it **re-reads `.env` from that directory** (two-stage read) |
| `LISTEN_ADDR` | `:8787` | `:8787` all interfaces dual-stack; `0.0.0.0:8787` IPv4 only; `127.0.0.1:8787` localhost only |
| `JWT_SECRET` | Auto-generated and written to `.env` | Session signing secret; keep it secret — losing it invalidates all sessions |
| `PANEL_SETUP_TOKEN` | Auto-generated before initialization | One-time setup token; cleared after setup completes, and `PANEL_SETUP_DONE=1` is written to prevent it from being "revived" from other sources |
| `IDLE_TIMEOUT` | `5m` | Plugin idle exit timeout (Go duration format, e.g. `5m`/`90s`) |
| `PORT_START` / `PORT_END` | `19000` / `19999` | Plugin port pool; `START > END` immediately errors out |
| `PANEL_TRUST_PROXY` | Off | Set to `1` only when the panel is deployed behind a **trusted reverse proxy**: trusts `X-Forwarded-*` headers (CSRF check, cookie Secure, gateway protocol forwarding, real client IP detection). In direct mode these headers are ignored to prevent spoofing |

> ⚠️ Public internet deployments must put HTTPS in front (the built-in https-front plugin or Nginx/Caddy) and set `PANEL_TRUST_PROXY=1`.

### 4.3 Storage `internal/db/db.go`

- Single JSON file `data/panel.json` with structure: `users / plugins / sessions / settings`.
- **Atomic write-to-disk order** (no single-step failure makes the main file disappear): write `panel.json.tmp` and `fsync` → save old content as `.bak`
  → `rename(tmp → panel.json)`. Leftover `.tmp` is cleaned up at startup; if the main file is corrupted, it falls back to `.bak` and renames the bad file to `.corrupt` for evidence.
- All writes are flushed to disk immediately (write-through), no manual save needed; `Close()` is idempotent and locked.
- Session tokens store **only SHA-256 fingerprints**, never plaintext; the session table is capped (512) and pruned by expiry/revocation.

### 4.4 Auth `internal/auth/auth.go` + auth middleware in `internal/api/server.go`

- **Password hashing**: PBKDF2-SHA256, **600,000 iterations**, random 16-byte salt per user. Salt format `"600000:<hex>"` carries the iteration count; legacy 100,000-iteration hashes are **upgraded automatically** after login (`NeedsRehash` + rewrite on login).
- **Session token**: `base64url(JSON{uid, u, exp, j}) . HMAC-SHA256 signature`, written to cookie `mp_session` (HttpOnly + SameSite=Lax, Secure under HTTPS).
- **Middleware flow** (`auth()`):
  1. Read the cookie;
  2. Verify signature + check expiry (`ParseToken`);
  3. Look up the DB session by token fingerprint → it must exist and not be revoked (supports forced logout / kicking).
- **Single session per account**: a new login immediately revokes the account's other sessions.
- **Login protection**: failure lockout (default 5 attempts / 15 minutes, adjustable via `/api/security`), optional "Remember me" on the login page (30 days).
- **Client IP (`s.clientIP`, `internal/api/account.go`)**: only when `PANEL_TRUST_PROXY=1` does it trust the **rightmost** valid address in `X-Forwarded-For` (the hop appended by the trusted reverse proxy), then `X-Real-IP`; otherwise it always uses the TCP peer. Login failure lockout, setup token verification, session-recorded IPs, and access logs all share this function; if a direct deployment trusted proxy headers, attackers could spoof any IP to bypass lockout counters.
- **API session revocation**: login mutual-kick uses `RevokeOtherSessions` (deliberately sparing MCP Agent sessions with `api: true`); password changes and "log out all other sessions" must use `RevokeOtherSessionsIncludingAPI` to revoke API sessions too, otherwise old credentials remain valid after password rotation / forced logout. The `api` field in `GET /api/account/sessions` marks such sessions.

### 4.5 Plugin manager `internal/plugins/manager.go` — the most core module

> The module is split by responsibility into `manager.go` (lifecycle/state), `manager_idle.go` (idle/keepalive), and `manager_process.go` (ports/processes/logs); the roadmap below is organized by mechanism.

Plugin lifecycle state machine:

```text
Not running ──Start()──▶ Starting (allocate port → inject env vars → exec → wait for port ready ≤6s)
                              │ success
                              ▼
                         Running ──Touch() resets idle timer──▶ Keep running
                              │ idle timeout (non-keepalive)        │ keepalive
                              ▼                                   ▼
                         Idle exit (reaped)                  Persistent (reclaimed & reused from port-map after core restart)
```

Key mechanisms (a roadmap for reading the source):

| Mechanism | Location | Description |
|---|---|---|
| Cold start | `Start()` | Read manifest → `allocPortLocked(bind)` allocates a port → `exec` plugin process (inject env vars) → `waitPort` waits for port readiness (6s timeout) → write `port-map.json` |
| Idle exit | `armIdleLocked` | `time.AfterFunc(IDLE_TIMEOUT)` is **event-driven**, with no resident polling goroutine; every request calls `Touch()` to reset the timer |
| Keepalive | `ApplyKeepalive` / `Load()` | Keepalive plugins skip the idle timer and are not killed on core SIGTERM; after restart, `Load()` scans `port-map.json`, and if the port is still occupied it **reclaims and reuses the same PID** without restarting the process |
| Stop | `Stop()` | Remove runtime entry → `killProc`: SIGTERM for graceful exit, then SIGKILL after 3 seconds; **process start time is verified before sending signals** (prevents killing innocent processes after PID reuse by the OS) |
| Crash cleanup | goroutine inside `Start()` | When the process exits (`cmd.Wait` returns), its entry is immediately removed from the running table → next request automatically starts it again |
| Port reservation | `Start()` | Reserve the port before launching the process during cold start to avoid concurrent startups colliding on the same port |
| In-flight request protection | Idle timer | Active requests such as WebSocket / SSE / long-running tasks are not wrongly killed by idle exit; `SetIdle` can reset or disable the existing timer |
| Keepalive process death detection | `Load()` / running table | If a reclaimed keepalive plugin process dies, it is detected and cleaned up, then restarted on next access |
| Logs | `Start()` | Plugin output goes to `<home>/logs/plugins/<name>.log`, rotated at startup beyond 20MB keeping `.1` |

**Firewall rollback snapshot persistence** (`plugins/firewall`): the unconfirmed change snapshot for "preview → apply → auto-rollback if not confirmed within 30 seconds" is persisted to disk,
so even if the plugin restarts or crashes within the confirmation window it can still roll back automatically, leaving no unconfirmed risky rules on the system.

| `firewall` | Go | Same abstraction over four backends (ufw/nft/iptables/firewalld); uses only its own tables/chains and never touches others' rules; "preview → apply → auto-rollback after 30s without confirmation" (snapshot persisted, still rolls back after plugin restart/crash); deleting a rule that allows SSH requires explicit confirmation |

### 4.6 Gateway `internal/gateway/proxy.go`

- Routing: `/p/<plugin-name>/<path>` (**login required**).
- Behavior: if the plugin is not running, `Start()` cold-starts it first (~0.2–1 second) → `Touch()` resets the idle timer → `httputil.ReverseProxy` forwards to `http://<plugin-bind>:<port>`.
- **Timeouts and connection pool**: shares a single `http.Transport` (3s dial, 30s response header wait, idle connection reuse).
  Without these two timeouts, if a plugin "accepts but never responds", requests would hang forever — the HTTP server's `ReadHeaderTimeout` cannot cover that case.
- **Header handling**: injects `X-Forwarded-Proto` (forwarded only in trusted-proxy mode), `X-Forwarded-Host` (original Host), `X-Panel-Plugin` (plugin name);
  **strips the client's own `X-Forwarded-For` first** before `ReverseProxy` writes the real source, preventing a plugin from being fooled by "I come from 127.0.0.1".
- **Path rewriting**: `Path` and `RawPath` are set as a pair (changing only `Path` leaves stale escaping behind, and paths containing `%2F` would be interpreted downstream in their old form).
- **Error sanitization**: when a plugin cannot be reached, it returns only "fixed message + diagnostic ID" while details go to the log; absolute install-directory paths in startup failure reasons are trimmed to relative paths.
- Supports WebSocket upgrades (the terminal plugin depends on this) and implements `http.Flusher` pass-through (SSE/streaming responses; flushed immediately when `Accept: text/event-stream` or `?stream=1`).

### 4.7 API layer `internal/api/`

> This package is split by responsibility into `server.go` (routing/gateway), `server_middleware.go` (auth/middleware), `server_static.go` (static files), `handlers.go` (login/plugins/settings), `handlers_setup.go` (setup), `install_bundled.go` (embedded install), `store.go` (URL install), etc.; the sections below describe behavior by feature.

**Middleware stack** (outer → inner):

```text
limitAPIBody (/api/* request body ≤ 64 KiB) → logRequests (access log) → securityHeaders (security headers) → csrfCheck (Origin/Sec-Fetch-Site check) → routes (auth)
```

| Middleware | Purpose |
|---|---|
| `logRequests` | Records method/path/status/source IP/duration (WebSocket upgrades logged as 101) |
| `securityHeaders` | `X-Frame-Options: SAMEORIGIN`, `X-Content-Type-Options: nosniff`, HSTS under HTTPS; adds `Cache-Control: no-store` for HTML pages |
| `csrfCheck` | For POST/PUT/DELETE checks `Origin`: if present it must be same-origin; if missing it falls back to `Sec-Fetch-Site` (cross-site gets 403 directly); non-browser clients lacking both are allowed |
| `auth` | Validates login session (see 4.4) and writes session into request context; `loggedIn()` shares the same `parseSession` to avoid logic drift between two places |
| `limitAPIBody` | `/api/*` request body limit of **64 KiB** (413 over limit, including chunked transfer). Endpoints like login decode JSON before authentication, and without a limit anonymous huge payloads would blow up the 48MB heap limit; `/p/*` plugin gateway is not subject to this limit — file uploads are limited by plugins themselves |

**Route quick reference** (full list in `server.go Handler()`):

| Method | Path | Description |
|---|---|---|
| POST | `/api/login` `/api/logout` | Log in / log out (logout revokes the server-side session by token fingerprint) |
| GET | `/api/status` `/api/me` `/api/log` | Status / current user / tail of core log |
| GET/POST | `/api/setup/state` `/api/setup/verify` `/api/setup/progress` `/api/setup/start` `/api/setup/status` | Setup wizard. `state`/`verify`/`progress` are public: `progress` returns only the two booleans `complete`/`failed` (not leaking plugin names), used to tell whether "it is safe to go to the login page now" after account creation when the pass cookie expires; `start`/`status` require the "wizard pass cookie", and `status`'s `current` field contains a plugin name, so it is not open to anonymous users |
| POST | `/api/system/ack-insecure` | "Risk acknowledged" confirmation for cleartext + all-interface listening (only writes a marker, callable before login) |
| GET/POST/DELETE | `/api/plugins` `/api/plugins/{name}/start\|stop\|restart\|keepalive\|log` | Plugin management |
| GET | `/api/store` | Official plugin center catalog; each item includes `installed_version` and `update_available` (true when the embedded package version is higher than the installed version) |
| POST | `/api/store/{name}/install` `/api/store/install-url` | One-click install/update from the official plugin center (preserves keepalive setting and install time, stops then starts if running) / URL install |
| GET/PUT | `/api/settings` `/api/security` | Settings / login security policy |
| GET/POST | `/api/account` `/api/account/password` `/api/account/username` `/api/account/sessions*` | Account and sessions |
| POST | `/api/system/restart` | Restart the panel |
| POST/GET/DELETE | `/p/{name}/*` | Plugin gateway (requires login by default; `/mcp` of whitelisted plugins is judged separately) |

**Special cases exempt from panel login** (`handlePluginGateway` + `noAuthPlugins`): only for whitelisted plugins (currently only `mcp-agent`),
and only when the request is **`POST /p/<name>/mcp`**, is panel login skipped — authentication is left to the plugin's own Bearer token.

> ⚠️ **Only POST is allowed here** — this is a hard-won lesson: 0.3.15 opened GET/DELETE to accommodate clients that "use GET for SSE",
> while the plugin's config page registered `GET /` as a wildcard and the page carried the Bearer token — resulting in anyone being able to steal the token with one unauthorized GET.
> If a plugin truly needs SSE, add a separate "Bearer required" GET rule for it afterwards; never rely on loosening the gateway to cover it.

### 4.8 Frontend `internal/embed/web/`

- **Pure vanilla HTML/CSS/JS with no build step** — embedded into the binary at compile time, keeping it a "single self-contained file".
- Pages: `login.html` (login), `setup.html` (setup wizard, including the token step), `index.html` (main UI).
- `js/app.js`: main logic (routing, sidebar, plugin pages, settings page); `js/i18n.js`: two languages, **Simplified Chinese / English**.
  All visible text should carry `data-i18n` (or fall back to `t()`), never hardcode Chinese.
- **Theme convention (unified across core and all official plugin pages)**:
  - Shared token files: `css/panel-theme.css` and `js/panel-theme.js`, referenced in the page `<head>` as
    `<link rel="stylesheet" href="/css/panel-theme.css">` and `<script src="/js/panel-theme.js"></script>`.
  - There are **5 themes × 2 appearance modes (light/dark)**: `sage` (sage green), `ocean` (water lily blue), `rose` (rose garden),
    `lilac` (lilac purple), `mono` (minimal black & white, pure grayscale); attributes are set on `<html>`: `data-theme` and `data-mode=light|dark`.
  - Colors, font sizes, spacing, radii, buttons, and cards must all use tokens (`--bg/--panel/--border/--text/--muted/--accent/--ok/--warn/--danger`,
    `--fs-*`, `--space-*`, `--radius*`); **do not hardcode color schemes or dark-mode fallback values in pages**.
  - `js/panel-theme.js` reads `mp-theme` / `mp-mode` from `localStorage` and listens for the `storage` event and the parent page's
    `mp-theme` `postMessage`, so same-origin iframes follow immediately after switching on the core settings page; when modifying the theme whitelist, the backend's
    `themeNames` in `internal/api/handlers.go` must also be kept in sync.
- **Theme token details (0.5.1)**: `--radius-sm` / `--radius` / `--radius-lg` are moderately increased to
  `10px` / `14px` / `18px`, and `--shadow-sm` / `--shadow-lg` are added for card and store-card hover elevation;
  settings cards and about cards get border transitions, and page whitespace is slightly increased. Still use only shared tokens; do not hardcode radii/shadows.
- **Chinese/English bilingual official plugin pages (all 10 official plugins)**:
  - Shared script `internal/embed/web/js/panel-plugin-i18n.js`: each plugin page first defines in `<head>`
    `window.PLUGIN_I18N = { 'zh-CN': {...}, 'en': {...} }`, then loads `/js/panel-plugin-i18n.js`.
  - Static text uses `data-i18n` (text), `data-i18n-ph` (placeholder), `data-i18n-title` (title),
    `data-i18n-aria` (aria-label); dynamic text uses `MPI18N.t('key', { var: value })`, and listens to
    the `mpi18n:change` event on `document` to re-render after language switches. Missing dictionary entries fall back to `zh-CN`.
  - **Language sync**: the language comes from `localStorage('mp-lang')` (`zh-CN` / `en`) written by the panel settings page;
    the core `js/app.js` syncs via same-origin `postMessage({ type: 'mp-lang', lang })` when switching language and when opening a plugin iframe,
    and the plugin script also listens to the `storage` event to cover multiple same-origin tabs.
    Under the language option on the settings page there is a hint that plugin pages follow the language switched here.
  - **Boundary**: dynamic text returned by the backend (such as cron's human-readable time `human`, some error/warning messages) may still remain in Chinese;
    the bilingual dictionary only covers text generated by the plugin's own frontend — do not treat backend-returned strings as translated content.
  - **English plugin names and menu names**: manifests support `title_en`, `description_en`, and per-menu
    `menus[].title_en`; the core `/api/plugins` and `/api/store` pass the English fields to the frontend,
    and the sidebar, plugin center, drawers, and setup wizard display them according to the current UI language (falling back to Chinese when English is absent).
- **Shared pure helpers for the core and plugin pages**: `internal/embed/web/js/panel-shared.js` provides
  `MPUI.esc` (HTML escaping), `MPUI.api` (JSON request wrapper; the core passes `redirectOn401: true`),
  and `MPUI.pageToast` (a toast factory bound to the page's `#toast`); `panel-plugin-ui.js` only handles
  copy and floating notifications and no longer overrides these helpers. The core `js/app.js` and all
  official plugin pages load `panel-shared.js` first.
- **Shared UI script for official plugin pages**: `internal/embed/web/js/panel-plugin-ui.js` provides
  `MPUI.toast(msg, kind)` and `MPUI.copyText(value)` (Clipboard API + `execCommand` fallback),
  and uniformly handles click-to-copy and bilingual toast hints on `[data-copy]`, `code`, `.cmd`, `pre`;
  buttons/links/form controls keep their own behavior by default (except explicit `data-copy`), and clicks are not intercepted while the user is selecting text.
  All 10 official plugin pages load `panel-plugin-i18n.js`, `panel-shared.js`, and `panel-plugin-ui.js`.
  Interaction baseline: code blocks/command previews must support click-to-copy, loading/processing states must be disabled with feedback, failures must be retryable,
  and mobile must support touch and narrow-screen layouts.
- **Responsiveness and accessibility**: core and plugin pages must adapt to narrow mobile screens; dialogs need associated semantics/keyboard reachability, toasts use `aria-live`,
  and login/setup forms use proper POST, `noscript` notices, failure exits, and `autocomplete` attributes.
- **Security convention**: all dynamic text entering `innerHTML` must pass through `esc()` escaping (to prevent stored XSS — plugin metadata is external input).
- **Correct way to open a plugin page**: first `POST /api/plugins/{name}/start` to ensure the process is ready, then set the iframe's `src`;
  on failure, display the backend reason on an overlay instead of showing the user a page of 502 JSON.
- The main UI frontend calls APIs using **absolute paths** (`/api/...`); **a plugin's own frontend pages must use relative paths** (see 5.6).

### 4.9 Error handling and concurrency conventions

These are hard constraints established by the 0.5.1.1 refactor; follow them when changing the core or plugins:

- **State writes must handle errors explicitly**: database, config-file, and rollback-record writes must return errors or log clear warnings; connection closes, process signals, and temporary-file cleanup may be best-effort, but must not change the result of the main flow.
- **Wait on signals/timeouts, not fixed sleeps**: prefer channels, contexts, tickers, or explicit timeouts; do not use `time.Sleep` to guess "it should be done".
- **Use the completion signal for plugin cold starts**: before install/update, call `Manager.WaitStarting(ctx, name)`; do not poll while holding the install lock.
- **Single source for official plugins**: `ALL_PLUGINS` / `plugin_list()` in `scripts/plugins.sh`; both `build.sh` and `package.sh` read from it.
- **Shared frontend helpers**: pure helpers live in `panel-shared.js`; copy/floating notifications live in `panel-plugin-ui.js`; new plugin pages must load both.
- **Checks before submitting**: `gofmt -l .`, `go vet ./...`, `go test ./...`; for concurrency-related changes also run `go test -race` on the relevant packages.

---

## 5. Plugin development (step-by-step)

### 5.1 What a plugin is — three golden rules

**Plugin = a directory + `manifest.yaml`**. Putting the directory under the panel's `plugins/` makes it recognized. Your program only needs to satisfy:

1. **Listen on the `$PLUGIN_PORT` port** (HTTP), serving pages or an API;
2. **Exit gracefully on SIGTERM** (called when the panel stops/restarts);
3. **Listen only on `127.0.0.1` by default** (`manifest.bind`; external traffic goes uniformly through the panel gateway, which is safer).

Beyond that, **any language is fine**: Go, Rust, Python, Node.js, Shell... anything works. The core does not care what language you use; it only handles "allocate port + launch process + reverse proxy".

### 5.2 `manifest.yaml` complete reference

Below is a third-party plugin manifest **tested working on 0.3.15** (all fields filled in; trim as needed):

```yaml
name: sdkdemo            # Required. Unique plugin identifier; must match the plugin directory name exactly
title: SDK 自检           # Sidebar display name (defaults to name)
version: 1.0.0
author: sdk-check
description: 验证第三方插件 SDK 契约
language: go             # Display only; the core makes no decisions based on it
command: bin/sdkdemo     # Required. Entry executable, relative to plugin directory (no absolute path, no ..)
args: []                 # Optional. Extra arguments appended to command
bind: 127.0.0.1          # Plugin listen address (default 127.0.0.1). Change to 0.0.0.0 only for external exposure
keepalive: false         # Enable keepalive by default on install (process stays resident and survives core restarts)
auth: ""                 # "" = requires panel login; "none" = exempt from panel login (see 5.11 for details)
menus:                   # Optional. Menu items injected into the sidebar; can be multiple
  - title: SDK 自检
    icon: 🧪
    path: /              # Plugin-side path; the iframe loads /p/<plugin-name>/<path>
    section: tools       # Group marker; the current sidebar groups by plugin, so just write tools
```

**Validation rules** (`parseManifest` in `internal/plugins/manifest.go`; failing any of them rejects registration):

| Rule | Description |
|---|---|
| `name` required | And must match `^[a-z0-9][a-z0-9._-]{0,63}$` (starts with lowercase letter or digit; only lowercase letters/digits/dots/underscores/hyphens) |
| `name` == **directory name** | Mismatch is rejected outright. Install, uninstall, logs, and port mapping all use the directory name; inconsistency causes "shows installed but won't start" |
| `command` required | Must be a **relative path** inside the plugin directory: absolute paths, drive letters, `..`, and backslash traversal are rejected |
| `bind` address only | No port and no whitespace (the port is allocated by the panel) |
| Other fields | Optional; `title` falls back to `name` |

> ⚠️ `command` is **executed directly via exec**, without a shell. Therefore:
> - On Windows targets the entry must be `.exe` (`build.sh` automatically appends the suffix and rewrites this field for embedded plugins);
> - Script plugins must have a shebang and the executable bit (`chmod +x`); on Windows it must be written as an executable form like `xxx.exe` or `cmd /c xxx.bat`.

### 5.3 Environment variables injected by the core

| Variable | Description |
|---|---|
| `PLUGIN_PORT` | Port allocated **to you** by the panel from the port pool (default 19000-19999); you must listen on it |
| `PLUGIN_BIND` | Listen address, equal to `manifest.bind` (may be empty, in which case treat as `127.0.0.1`) |
| `PLUGIN_NAME` | Plugin name (= directory name) |
| `PANEL_HOME` | Panel install directory (use when reading config / writing data; don't assume it is `/data/panel`) |
| `IOTAPANEL_VERSION` | Core version number, for compatibility checks or display on pages |

**Environment variables are injected via a whitelist**: the core only passes through `PATH`, `HOME`, `LANG`, `TMPDIR`, and Windows essentials (`SystemRoot`/`COMSPEC`/`PATHEXT`, etc.).
Panel secrets like `JWT_SECRET` **will not** appear in the plugin process. So don't expect plugins to read panel secrets from env vars — have the user fill in whatever is needed in the plugin's own config.

### 5.4 Tutorial 1: Go plugin (minimal runnable example)

A complete Go plugin only takes two steps — "read port → start HTTP server" — and `//go:embed` is just there to ship the frontend with the binary:

```go
package main

import (
	"net"
	"net/http"
	"os"
)

func main() {
	port := os.Getenv("PLUGIN_PORT")
	if port == "" {
		// Only reached during manual debugging; PLUGIN_PORT always exists when launched by the panel
		os.Exit(1)
	}
	bind := os.Getenv("PLUGIN_BIND")
	if bind == "" {
		bind = "127.0.0.1"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte("<!DOCTYPE html><title>我的插件</title><h1>跑起来了</h1>"))
	})
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write([]byte(`{"ok":true}`))
	})

	// Must listen on the address + port allocated by the panel
	_ = http.ListenAndServe(net.JoinHostPort(bind, port), mux)
}
```

Package it as a plugin:

```bash
mkdir -p my-plugin/bin
cd my-plugin && go mod init my-plugin && go build -o bin/my-plugin .
```

**On graceful exit**: when a plugin is stopped, the core sends `SIGTERM` first (on Windows it terminates the process directly because Windows has no catchable SIGTERM),
and only sends `SIGKILL` if it has not exited within 3 seconds. Plugins that need to flush state to disk should handle `SIGTERM`; purely stateless plugins may ignore it.

### 5.5 Tutorial 2: Shell/Python plugin (zero compilation)

You can write plugins without Go. Directory layout:

```text
my-shell-plugin/
├── manifest.yaml
├── bin/start.sh
└── web/index.html
```

```yaml
name: my-shell-plugin
title: Shell 示例
version: 0.1.0
command: bin/start.sh
bind: 127.0.0.1
menus:
  - title: Shell 示例
    icon: 🐚
    path: /
    section: tools
```

```bash
#!/usr/bin/env bash
# bin/start.sh —— must chmod +x, and the first-line shebang is required
cd "$(dirname "$0")/../web"
exec python3 -m http.server "${PLUGIN_PORT:?缺少 PLUGIN_PORT}" --bind 127.0.0.1
```

Three limitations you must know:

1. **`command` is executed directly via exec, not through a shell**. So scripts must carry their own shebang and `chmod +x`; `~/xxx`, pipes, and variable expansion are not interpreted.
2. **`.sh` cannot run directly on Windows**: either change the entry to `.bat`/`.cmd`/`.exe`, or package it as an executable with Go/Node.
3. **The interpreter must be in PATH**: the core only passes whitelisted environment variables (including `PATH`); if `python3` is not in PATH startup fails — you will see `executable file not found` in the log.

### 5.6 Tutorial 3: Plugin with Web UI + API — frontend golden rules

Frontend pages go in the `web/` directory and are embedded into the panel's main area via an iframe. **Golden rule: AJAX inside plugin pages must use relative paths**:

```javascript
// ✅ Correct: relative path — the iframe URL is /p/my-plugin/, so relative paths resolve to /p/my-plugin/api/xxx
const data = await fetch('api/data');

// ❌ Wrong: absolute path hits the panel core's 404 (the panel's /api/* is the core's own API, not yours)
const data = await fetch('/api/data');
```

Likewise, references to your own static assets in pages also use relative paths:

```html
<!-- ✅ -->
<script src="js/app.js"></script>
<link rel="stylesheet" href="css/style.css">
```

In a Go plugin, use `//go:embed web` to embed the frontend and read it by path (refer to `handleIndex` in `plugins/hello/main.go`).

**Themes must follow the panel (all official plugin pages already comply)**: iframes cannot read the parent page's CSS variables, so plugin pages directly reference the core-provided
`/css/panel-theme.css` and `/js/panel-theme.js` (shared same-origin), using their theme tokens rather than copying color palettes or hardcoding colors.
This keeps the 5 themes × light/dark modes always consistent between core and plugins, syncing immediately in iframes after switching on the settings page.

**Bilingual support and interactions on official plugin pages also go through the shared scripts**: after defining the `window.PLUGIN_I18N` dictionary in `<head>`, load
`/js/panel-plugin-i18n.js` and annotate text with `data-i18n*` / `MPI18N.t()`; then load `/js/panel-shared.js` and `/js/panel-plugin-ui.js`
so `[data-copy]`, `code`, `.cmd`, `pre` support click-to-copy and `MPUI.toast` notifications. The language comes from `localStorage('mp-lang')`,
and is synced by the parent page via `postMessage({ type: 'mp-lang', lang })` when switching language or opening an iframe; same-origin `storage` events also trigger updates;
dynamic text returned by the backend (such as cron's human-readable time and some errors/warnings) may still remain in Chinese.

### 5.7 Menus and multi-page plugins

`menus` supports multiple entries, one path per menu item:

```yaml
menus:
  - title: 概览
    icon: 📊
    path: /
    section: tools
  - title: 配置
    icon: ⚙️
    path: /settings
    section: tools
```

The panel sidebar creates a group for your plugin (plugin name + running status dot + ⚙ manage button) and lists all menu items inside it; clicking one loads `/p/<plugin-name>/<path>` in the iframe. The `section` field is currently reserved for future extension (the sidebar groups by plugin for now), so just write `tools`.

### 5.8 Logs and debugging

- Plugin stdout/stderr all goes to `<PANEL_HOME>/logs/plugins/<plugin-name>.log` (rotated to `.1` on next startup if it exceeds 20MB).
- View inside the panel: sidebar plugin details (⚙) → Logs; or `GET /api/plugins/{name}/log`.
  This endpoint uses **fixed-size tail reading** (at most 400 lines / 512KB), so even GB-sized logs won't blow up core memory.
- Core logs: `GET /api/log` (last 150 lines), or from the command line `panel log -n 200`.
- **How to diagnose plugin startup failures**: the core appends the last 20 lines of the plugin log into the `error` field of a 502 (absolute paths trimmed to relative),
  looking like `插件启动超时（6s）：<log tail>`; at the same time the core log gets a WARN saying `插件启动失败`.
- **Standalone debugging** (run your plugin directly without going through the panel):

```bash
cd my-plugin
PLUGIN_PORT=19090 PANEL_HOME=/tmp/mp-dev ./bin/my-plugin
# Or for a shell plugin:
PLUGIN_PORT=19090 bash bin/start.sh
curl http://127.0.0.1:19090/
```

### 5.9 Packaging and distribution (three ways)

**Plugin package format**: `.tar.gz`, and the **top level must be a single unique directory** whose name equals `name` in `manifest.yaml`.

```bash
tar czf my-plugin.tar.gz my-plugin/     # my-plugin/manifest.yaml must exist
```

Validation performed by the server (`internal/api/store.go`):

| Check | If not satisfied |
|---|---|
| Top-level directory name == `manifest.name` | Rejected (otherwise one could impersonate and overwrite an official plugin's directory) |
| Only regular files and directories accepted | Symlinks/device files rejected (prevents traversal and special files) |
| Single file ≤ 64MB, total extracted size ≤ 256MB | Rejected |
| Plaintext `http://` install | SHA256 is **mandatory**; for `https://` it is optional but a warning is included in the response |
| Extract to a temporary directory first, then atomic replace | Automatically rolls back to the old version on failure, leaving no half-installed plugin |

Distribution methods:

1. **Copy to install**: place the plugin directory into `<PANEL_HOME>/plugins/<name>/`; it is registered automatically when the panel restarts (startup log has `自动登记插件（拷贝即安装）`).
   If the directory has a `manifest.yaml` that fails validation, it is skipped with a WARN: `跳过无法识别的插件目录（缺少有效 manifest.yaml）`.
2. **URL install**: paste a `.tar.gz` URL on the panel's "Plugins" page (SHA256 optional); corresponding API is `POST /api/store/install-url`.
3. **Official plugin center (embedded)**: put source code into the repo's `plugins/`; `./build.sh` compiles → gzips → writes into `internal/embed/plugins/` and builds it into the core.
   The panel's "Plugins" page lists the embedded plugin catalog via `GET /api/store` (including `installed_version` and `update_available`),
   and one-click install/update goes through `POST /api/store/{name}/install`; updates preserve keepalive settings and install time, stopping a running plugin before starting it again.
   For Windows targets `build.sh` produces `bin/<name>.exe` and rewrites `command` in the embedded manifest to `.exe`.

> Plugins run with the same privileges as the panel (usually root). **Only install plugins you trust**.

### 5.10 Common pitfalls list

| Pitfall | Description |
|---|---|
| Frontend uses absolute paths | Inside an iframe you must use relative paths (see 5.6) |
| Not listening on `$PLUGIN_PORT` | The core waits 6 seconds for port readiness, then judges startup failed and kills the process |
| Ignoring SIGTERM | Force-killed after 3 seconds, possibly losing unsaved data (on Windows terminated directly with no graceful window) |
| `bind: 0.0.0.0` without auth | The port is exposed directly to the network — terminal-type plugins must keep `127.0.0.1` |
| Hardcoded port | Use `$PLUGIN_PORT`; a hardcoded port collides with other plugins in the port pool |
| manifest missing `name`/`command` | The plugin will not be registered |
| **`name` differs from directory name** | Rejected outright (hard check since 0.3.12) |
| **`command` missing `.exe` on Windows** | Since 0.3.15 the core has a fallback, but the proper way is to let the packaging script write the suffix |
| **Assuming `auth: none` bypasses login** | Exemption from panel login only applies to the core whitelist (currently only `mcp-agent`'s `/mcp`); third-party plugins declaring it are not let through |
| **`Access is denied` on Windows uninstall** | Bug before 0.3.15 (deleting the directory before the process exited); upgrade to fix — it now waits for the process to truly exit and retries deletion |
| **stop/restart slow by 3 seconds on Windows** | Bug before 0.3.15 (waiting idly through the SIGTERM graceful window); Windows now terminates the process directly |
| WebSocket rejected | Terminal-type WS needs Origin validation; refer to `plugins/terminal` (also requires the gateway-injected `X-Panel-Plugin`) |
| **Symlinks not copied when copying directories** | This is an intentional security tightening (since 0.3.16): recursive copy does not follow links, and FIFOs/sockets/device files are skipped too; the API returns a `skipped` count and the UI shows a notice |
| **https-front self-signed certificate re-signed** | Re-signed only when "no SAN / expires within 24h / unparseable", backing up old files to `cert.pem.bak-<timestamp>` first; changes to the local IP **no longer** trigger re-signing |
| **mcp-agent config page doesn't show token, password field is empty** | The token is collapsed by default (click "Show" to expand); the admin password is encrypted with AES-GCM and stored as `admin_password_enc`, and plaintext is never echoed on the page |
| **Terminal full of white `WWWW...` / scrollbar disappears** | `plugins/terminal/web/lib/xterm.css` used to be a 57-byte wrong placeholder file; 0.5.1 replaced it with the proper xterm 5.5.0 CSS and added visible scrollbar styles |
| **Terminal lands in `plugins/terminal` directory by default** | systemd services often have no `HOME`; `defaultHome()` now resolves the current user's home via `os.UserHomeDir()` → `user.Current().HomeDir` → `/root` fallback (`/root` for root) |
| **docker compose detection exceeds the 6s cold-start window** | Python `docker-compose`'s `version` takes about 3.8 seconds; now the HTTP listener starts first and compose flavor detection runs asynchronously (treated as v2 until detection completes), with results written to the plugin log |

### 5.11 Security notes

- Both the panel and plugins run with **the panel process's privileges** (usually root); process isolation ≠ security sandbox: **installing an arbitrary plugin ≈ handing over root**.
- Plugins listen only on `127.0.0.1` by default, and external traffic must go through the panel gateway (login required); don't change `bind` to `0.0.0.0` just for convenience.
- **Exemption from panel login is a whitelist mechanism**: only plugins listed in `noAuthPlugins` (`internal/api/server.go`),
  and only when the request hits `/p/<name>/mcp`, skip panel login; in that case the plugin **must** verify `Authorization: Bearer <token>` itself.
  Third-party plugins should not expect `auth: none` to turn them into public endpoints.
- **Request headers are injected by the gateway**: `X-Panel-Plugin`, `X-Forwarded-Host`, `X-Forwarded-Proto` are injected/overwritten by the gateway,
  and the client's own `X-Forwarded-For` is stripped, so the source seen by the plugin is the real peer. Conversely: **only requests through the gateway** carry these headers;
  if someone bypasses the gateway and connects directly to the plugin port, none of these headers can be trusted.
- **Core API request body limit is 64 KiB** (`limitAPIBody`): do not assume new `/api/*` endpoints can receive large payloads; put file uploads on the plugin side under `/p/*` routes.
- **Client IP and session revocation**: always use `s.clientIP(r)` when you need the source IP; do not read `X-Forwarded-For` yourself.
  For password changes and forced global logout you must use `RevokeOtherSessionsIncludingAPI`, not `RevokeOtherSessions` (which spares API sessions) by mistake.
- Plugin pages rendering user-controllable content (filenames, logs, etc.) must escape it to avoid XSS.
- Provide SHA256 when distributing plugin packages so installers can verify them.

### 5.12 SDK compatibility field test (v0.3.15)

In v0.3.15 the full contract was tested end-to-end using a **third-party plugin written from scratch** (standalone go module, zero dependencies, standard library only);
every row below is a tested result, not a design intention:

| Item verified | Result |
|---|---|
| Compile standalone plugin and place it in `plugins/<name>/bin/` | ✅ `go build` passed with zero dependencies |
| Auto-registration on startup (copy to install) | ✅ Log `自动登记插件（拷贝即安装） plugin=sdkdemo version=1.0.0` |
| Rejected when `name` differs from directory name | ✅ `跳过无法识别的插件目录`, and does not appear in `/api/plugins` |
| Menu injection (`menus[].title/icon/path/section`) | ✅ `/api/plugins` returns full menu objects, visible in the sidebar |
| Access `/p/<name>/` without logging in | ✅ 401 JSON (panel login check in effect) |
| Access plugin page after login | ✅ 200 `text/html`, cold start ~0.5–1.0 seconds |
| Plugin custom API | ✅ `/p/<name>/api/ping` 200, `path` rewritten to `/api/ping` |
| Injected headers correctness | ✅ `x_panel_plugin=sdkdemo`, `x_forwarded=<panel host>` |
| Five environment variables | ✅ `PLUGIN_PORT`/`PLUGIN_BIND`/`PLUGIN_NAME`/`PANEL_HOME`/`IOTAPANEL_VERSION` all correct |
| Idle exit (`IDLE_TIMEOUT=5s`) | ✅ `running=false` after 12s idle; next access cold-starts automatically (~0.16s) |
| `stop` / `start` API | ✅ Both 200 |
| Plugin log endpoint | ✅ Returns log text including plugin startup lines |
| Uninstall | ✅ Both directory and DB records removed (cleans up cleanly on Windows too, see 5.10) |

How to reproduce (no test framework required):

```bash
# 1. Create a plugin directory following 5.2/5.4 and build bin/<name>
# 2. Place it in PANEL_HOME/plugins/<name>/
# 3. PANEL_HOME=/tmp/sdk LISTEN_ADDR=127.0.0.1:18799 ./bin/panel
# 4. Initialize with token → log in → open http://127.0.0.1:18799/p/<name>/
```

---

## 6. Core development guide

### 6.1 Adding an API endpoint (step by step)

Using adding `GET /api/hello` as an example:

1. **Write the handler** (under `internal/api/`, can be added to any file):

```go
// internal/api/hello.go
package api

import "net/http"

// handleHello is an example endpoint.
func (s *Server) handleHello(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"hello": "world"})
}
```

2. **Register the route** (in `Handler()` in `internal/api/server.go`, add one line):

```go
	mux.HandleFunc("GET /api/hello", s.auth(s.handleHello)) // requires login
	// For endpoints that don't require login (like wizard APIs), omit the s.auth wrapper
```

3. **Call from the frontend** (`internal/embed/web/js/app.js`):

```javascript
const data = await api('/api/hello'); // api() is a wrapped fetch (with cookie and error handling)
```

4. Rebuild + verify:

```bash
./build.sh && PANEL_HOME=/tmp/mp-dev ./bin/panel
curl -b <cookie> http://127.0.0.1:8787/api/hello
```

### 6.2 Adding a setting item

1. Storage: the `settings` table in `db`, `s.db.GetSetting("my_key")` / `s.db.SetSetting("my_key", v)`.
2. API: add the field to the return value of `handleSettingsGet`; parse and validate it in `handleSettingsPut`.
3. Frontend: add the corresponding control in `renderSettings()` and include the field on PUT.

### 6.3 Build / packaging / CI

**`./build.sh`** (bash; use Git Bash on Windows)

1. Clears `internal/embed/plugins/`;
2. Iterates over `plugins/` (use `PLUGINS="hello mcp-agent"` to build only a subset), `go build -trimpath -ldflags="-s -w"` → gzip → keeps only `.gz`;
3. **Automatically appends `.exe` when targeting Windows**: produces `bin/<name>.exe` and rewrites the `command` line in the embedded manifest to `bin/<name>.exe`
   (without this rewrite, exec on Windows fails with `executable file not found` and plugin pages are permanently 502);
4. Compiles the core → `bin/panel`.

**Single source for the official plugin list**: `ALL_PLUGINS` and `plugin_list()` in `scripts/plugins.sh`; both `build.sh` and `package.sh` read from it — do not copy the list into the scripts again.

**`./package.sh`**: cross-compiles and packages per platform; the version number comes from `config.Version` or `--version`.

| Target | Embedded plugins | Artifacts |
|---|---|---|
| linux-amd64 / linux-arm64 | All 10 official plugins | `dist/iotapanel-<v>-linux-<arch>.tar.gz` + `.sha256`, including `install.sh` |
| darwin-amd64 / darwin-arm64 | 7 (excluding firewall / database / docker) | Same as above (no `install.sh`) |
| windows-amd64 / windows-arm64 | 6 (excluding `terminal` / firewall / database / docker) | Same as above (no `install.sh`) |

Two easy traps to hit:

- Before packaging it self-checks `install.sh` / `build.sh` / `package.sh` for **CRLF** and aborts immediately if found.
  Reason: `.gitattributes` only constrains line endings inside git, not "working tree files copied verbatim into the tar";
  `install.sh` with CRLF fails on Linux with `set: pipefail: invalid option name`.
- The final step "restore local-platform artifacts" checks `go env GOOS/GOARCH` rather than `uname` — otherwise on a Windows/macOS dev machine
  you would be left with a Linux binary that cannot run.

**CI** (`.github/workflows/build.yml`): `./build.sh` → `go vet ./...` → `gofmt -l` gate → `go test -race ./...`
→ six-target cross-compile (linux/darwin/windows × amd64/arm64).

**Note**: `internal/embed/plugins/` is a build artifact (gitignored), but `.keep` inside it **is tracked** — without it,
`go build ./...` on a clean clone fails outright because `go:embed all:plugins` cannot find the directory.

### 6.4 Testing

```bash
go test ./...                                  # Full unit/integration tests
go test -count=1 ./internal/api ./internal/db  # Specific packages
go test -race ./...                            # Concurrency/data-race check (CI runs this)
go test -tags e2e -count=1 -v ./internal/e2e/  # E2E: real compilation, real processes, real token flow
./scripts/e2e-plugins.sh                       # Official plugin smoke tests (bash)
```

**Optional headless-browser UI regression**: not part of the project's runtime/build dependencies; when needed you can use Playwright + Chromium headless shell
to run real UI regression on an isolated temporary `PANEL_HOME` (setup, login, theme, language, 10 official plugin pages, terminal, mobile).
On the development machine browsers are placed on SSD `/mnt/usb/playwright-browsers`; point `PLAYWRIGHT_BROWSERS_PATH` to that directory,
no need to download browsers into the repo or write them into `package.json`. One regression run on 0.5.1 passed 52/52.

Existing test coverage (0.5.1.1):

| Package | Covered areas |
|---|---|
| `internal/auth` | Password hash old/new formats, token issue/verify/expiry, JTI |
| `internal/db` | User/plugin/session CRUD, `.bak` fallback, `.tmp` cleanup, session pruning, API session revocation |
| `internal/api` | Setup token flow, log traversal, SSRF checks, plugin archive extraction defenses, CSRF same-origin, no-login whitelist, trusted-proxy client IP, 64 KiB body limit, setup-progress in-memory fallback, security-policy save errors, URL-install transaction/streaming download |
| `internal/gateway` | Path rewriting, XFF stripping, 502 sanitization, flush interval, encoded paths (using real child-process fake plugins) |
| `internal/config` | Defaults, `.env` precedence, `PANEL_HOME` two-stage resolution, port pool validation, token idempotency |
| `internal/plugins` | Port probing, log rotation, port allocation, process identity check, manifest validation, start-completion signals, uninstall stop sentinel, ticker waits |
| `cmd/panel` | CLI pure functions, `panel log -n`, help text |
| `plugins/*` | terminal Origin/env vars (independent of host `TERM`), resource-monitor normalization, mcp-agent token/timeout/loopback/tool registry/version consistency/corrupt config, https-front certificate & sanitization/corrupt config, firewall rollback persistence/write warnings, database SQL parser table/fuzz tests |

### 6.5 Release process (version bump → package → Release)

1. **Bump version**: `Version` in `internal/config/config.go`; sync download links in `README.md` / `README.en.md` and add a new section at the top of
   `CHANGELOG.md` (clearly listing "Fixed / Changed / Known not done").
2. **Self-test**: `./build.sh && go vet ./... && go test ./... && go test -race ./... && go test -tags e2e ./internal/e2e/ && ./scripts/e2e-plugins.sh`.
3. **Package**: `./package.sh` (artifacts in `dist/`: 6 tar.gz + 6 `.sha256`, 12 files total).
4. **Tag + push**:

```bash
git add -A && git commit -m "fix(scope): ..."
git push origin main
git tag -a v0.5.1.1 -m "一句话说明本版重点"
git push origin v0.5.1.1
```

5. **Publish Release**: upload all 12 files under `dist/` as assets.
   GitHub **does not allow uploading duplicate asset names** — to replace an already-published asset you must delete the old asset first and then upload (API:
   `DELETE /repos/{owner}/{repo}/releases/assets/{id}`, upload via `uploads.github.com/.../assets?name=...`).
6. After releasing, **revoke promptly** the GitHub token you used.

---

## 7. FAQ

**Q: The panel won't start and reports port in use?**
`LISTEN_ADDR` is occupied. Change the port: `LISTEN_ADDR=127.0.0.1:8788 ./bin/panel`, or edit `.env`.

**Q: Clicking a plugin does nothing / returns 502?**
Check the plugin log `logs/plugins/<name>.log`: most commonly the entry path is wrong (`command` is relative to the plugin directory), it isn't listening on `$PLUGIN_PORT`, or startup timed out.

**Q: Forgot the admin password?**
Recover with `panel reset-password`: stop service → generate a strong random new password and write it to the DB while revoking all sessions → restore original service state → print the new password in the terminal (won't start it if the panel was not running). Do not manually delete the `users` array — that loses account and plugin configuration.

**Q: Logs growing without bound?**
Core and plugin logs over 20MB are rotated at startup (keeping `.1`). For long-running instances you can add your own cron rotation.

**Q: How do I upgrade the panel?**
Download the new release package and run the install again: only `bin/panel` is replaced; `.env` / `panel.json` / plugin directories are all preserved.

**Q: `go test` reports `pattern ./...: directory prefix . does not contain main module`?**
Run it at the repo root (where `go.mod` is), and run `./build.sh` first to generate the embedded plugins directory.

**Q: Does a plugin need to expose an external SMTP/Webhook port?**
Set `bind` in the manifest to `0.0.0.0` and have the plugin listen on the corresponding port itself; remember to add authentication yourself, knowing this bypasses the panel gateway.

**Q: Changed core code but plugin behavior didn't change?**
Official plugins live in the `plugins/` source tree; after editing you must re-run `./build.sh` (which recompiles and re-embeds plugin packages). Running only `go build` for the core won't pick up new plugin builds.

**Q: The setup wizard asks for a "setup token" — where do I find it?**

Before initialization it is generated automatically by the core and placed in the `PANEL_SETUP_TOKEN` line of `<PANEL_HOME>/etc/.env`:

```bash
grep PANEL_SETUP_TOKEN /data/panel/etc/.env      # replace with your install directory
journalctl -u iotapanel -n 50 | grep setup_token # or check the startup log (printed only once)
```

The token is invalidated immediately after setup completes; if panel data is wiped and setup is needed again, a fresh token is generated.

**Q: HTTPS / MCP client can't connect, reporting `net::ERR_CERT_AUTHORITY_INVALID`?**

This is the inevitable result of https-front using a "self-signed certificate": its issuer (itself) is not in the client's trust store. Three options:

1. Import `<PANEL_HOME>/etc/https-front/cert.pem` into the client's/system's trusted root certificates (certificates since 0.3.15 carry SANs
   covering local IPs, hostname, and localhost, so after importing you can access it via IP);
2. Switch to a real certificate: point `mode: cert` at `fullchain.pem`/`privkey.pem` issued by certbot etc., or use `mode: acme` with a domain name;
3. Temporary LAN solution: change the panel back to `LISTEN_ADDR=0.0.0.0:8787` and have the client use `http://<IP>:8787/p/<plugin>/mcp` (cleartext).

**Q: On Windows a plugin keeps returning 502 and the log says `executable file not found`?**

Windows `exec` only recognizes `.exe`. Since 0.3.15 the core has a fallback trying `command + ".exe"`, but the proper way is:
let `./build.sh` automatically append the suffix and rewrite the manifest when embedding; for manually copied plugins write `command` as `bin/xxx.exe`.

**Q: On Windows uninstalling a plugin reports `Access is denied`?**

A bug before 0.3.15: deleting the directory before the process had fully exited, failing due to Windows file locks. Since 0.3.15 it polls for process exit first
and then deletes with retries; just upgrade from older versions.

**Q: Stopping/restarting a plugin on Windows waits 3 seconds?**

A bug before 0.3.15: Windows has no catchable SIGTERM, yet old code still waited idly for the 3-second graceful window. Now Windows terminates the process directly.

**Q: Idle exit is configured but plugins never exit?**

First confirm the settings page value (`idle_timeout_minutes` in `/api/settings`), which takes precedence over `.env`; plugins with `keepalive: true` never exit.
0.3.15 fixed two related issues: when changing from 0 to non-0, existing plugins now get timers armed; when arming a timer it subtracts already-elapsed idle time,
so a "5-minute setting" no longer stretches into 10 minutes.
0.5.1 further protects in-flight requests (WebSocket / SSE / long tasks) from being killed by idle exit, and death of reclaimed keepalive plugin processes can be detected.

---

## 8. Official plugin center and embedded plugin updates

Official plugins are not downloaded from the network at runtime; they are **embedded at build time** into the core binary: `plugins/<name>/` source → `./build.sh` compiles and gzips → `internal/embed/plugins/<name>/` → `go:embed` into `bin/panel`.

### 8.1 Build time: how plugins are embedded

- `build.sh` compiles all 10 official plugins from `ALL_PLUGINS` in `scripts/plugins.sh` by default; you can use `PLUGINS="hello mcp-agent"` to build only a subset (the Windows target is passed explicitly by `package.sh`).
- Each plugin runs `go build -trimpath -ldflags="-s -w"` → `gzip -9`, keeping only `.gz` and `manifest.yaml`; for Windows targets the manifest's `command` is rewritten to `bin/<name>.exe`.
- `plugin_list()` in `scripts/plugins.sh` trims per platform (shared by `build.sh` and `package.sh`):
  - Linux: all 10 included;
  - macOS: 7 (excluding `firewall` / `database` / `docker`);
  - Windows: 6 (additionally excluding `terminal`).
- When adding a new official plugin:
  1. Put `manifest.yaml`, source code, and `web/` (if any) in `plugins/<name>/`;
  2. Add the plugin name to `ALL_PLUGINS` and the corresponding platform lists in `plugin_list()` in `scripts/plugins.sh` (do not copy the list into `build.sh` / `package.sh`);
  3. After `./build.sh`, confirm `.gz` and manifest were generated under `internal/embed/plugins/<name>/`;
  4. Run `./package.sh` to confirm the plugin sets in each platform package are correct;
  5. Update `README.md`, `README.en.md`, the appendix of this file, and `CHANGELOG.md`.
- `internal/embed/plugins/.keep` is a Git-tracked placeholder file ensuring `go:embed all:plugins` has content on a clean clone; recreate it when cleaning the embedded directory.

### 8.2 Runtime: official plugin center API

- `GET /api/store`: lists the embedded official plugin catalog; each item includes `installed_version` and `update_available` (true when the embedded version is higher than the installed version). Also available during the setup wizard stage.
- `POST /api/store/{name}/install`: one-click install/update from the embedded catalog; updates preserve keepalive settings and install time, stopping a running plugin before starting it again.
- `POST /api/store/install-url`: install an external `.tar.gz` from a URL (optional SHA256); unpacks to a temp directory, validates, atomically replaces, and rolls back on failure.
- Related code: `internal/api/store.go` (URL install), `internal/api/handlers.go` (embedded install/update), `internal/plugins/install.go` (catalog items and version fields).
- After bumping an embedded plugin's version, users don't need to replace files manually: the plugin page shows an available update and clicking update installs it.
- Do not edit `internal/embed/plugins/` by hand (build artifacts, gitignored); to change a plugin, modify its source in `plugins/<name>/` and re-run `./build.sh`.

---

## 9. Contributing and PR process

### 9.1 Branch and review rules

- `main` is protected by the repository ruleset `test`: no deletion, no force-push, PRs required.
- Merging a PR requires **1 approval** and a **code owner review**; `.github/CODEOWNERS` assigns `*` to `@plainfate`, so PRs need maintainer approval.
- Maintainer `plainfate` has ruleset bypass and can push directly to `main`; other collaborators with write access and external contributors must go through PRs.
- Allowed merge methods: merge / squash / rebase; a new push invalidates previous approvals.
- Full contribution guide in Chinese: [CONTRIBUTING.md](CONTRIBUTING.md); English version: [CONTRIBUTING.en.md](CONTRIBUTING.en.md).

### 9.2 Recommended workflow

1. Branch from `main`: `git switch -c fix/xxx`.
2. Modify code/docs, keeping changes focused.
3. Verify locally:
   ```bash
   gofmt -l .            # should produce no output
   go vet ./...
   go test ./...
   ./build.sh
   ```
   Optional: `go test -tags e2e ./internal/e2e/`, `./scripts/e2e-plugins.sh`, Playwright UI regression.
4. Commit: `git add -A && git commit -m "fix(scope): ..."`.
5. Push the branch and open a PR; clearly state what changed, why, how you verified it, and affected platforms.
6. Wait for maintainer review; address feedback and re-run tests.
7. After merging, delete the temporary branch (`git push origin --delete <branch>`).

### 9.3 Conventions

- License: Apache-2.0; by submitting you agree to release under this license.
- Do not commit secrets, tokens, or build artifacts in `dist/`, `bin/`, `internal/embed/plugins/` (except `.keep`).
- Do not open public issues for security vulnerabilities; report privately via **Security → Report a vulnerability** on the GitHub repository (if the UI is unavailable, contact the maintainer directly).
- For user-visible changes, update `CHANGELOG.md`; for documentation changes, update both Chinese and English versions.
- Change the official plugin list only in `scripts/plugins.sh` (`ALL_PLUGINS` / `plugin_list()`); do not maintain a second copy in `build.sh` / `package.sh`.

---

## 10. MCP Agent development

`plugins/mcp-agent` is a resident (`keepalive: true`) MCP server plugin that lets AI clients read/control the panel over MCP Streamable HTTP.

### 10.1 Protocol and endpoints

- Entry: `POST /p/mcp-agent/mcp`, forwarded by the panel gateway to the plugin's `POST /mcp`.
- Protocol: JSON-RPC 2.0 over HTTP; current `protocolVersion` is `2024-11-05`.
- Auth: `Authorization: Bearer <token>`; the token is stored in `<PANEL_HOME>/etc/mcp-agent/token` (`0600`, generated on first startup, shown only on the plugin config page, never logged).
- The plugin manifest declares `auth: none`: `/mcp` bypasses panel login and relies solely on the Bearer token; the core `noAuthPlugins` whitelist currently only allows `mcp-agent`.
- The config page and `GET/POST /api/config` additionally require local loopback (`requireLoopback`), because they echo back the token/credentials.
- `/mcp` only accepts POST; `GET /mcp` is not swallowed by the config page route (the config page uses exact match `GET /{$}`).

### 10.2 Tools and configuration

`tools/list` currently returns 6 tools:

| Tool | Purpose | Toggle / notes |
|---|---|---|
| `get_status` | Overall panel status: admin, plugin counts, running plugins, listen config | Read-only; `enable_read` |
| `list_plugins` | List installed plugins (name/title/version/whether running) | Read-only; `enable_read` |
| `get_logs` | Read tail of core log (`lines`, default 80) | Read-only; `enable_read` |
| `get_metrics` | CPU load, memory, disk, process count | Read-only; `enable_read` |
| `plugin_action` | Start/stop/restart/keepalive: `action=start / stop / restart / keepalive` | Write; `enable_write`; requires `admin_password` |
| `run_command` | Execute a shell command | Disabled by default; enabled only with `allow_shell: true`, high risk |

- Config file: `<PANEL_HOME>/etc/mcp-agent/config.yaml`. Fields: `panel_addr`, `admin_user`, `admin_password` (migrated after first save to `admin_password_enc`, AES-256-GCM with key derived from `JWT_SECRET`), `enable_read`, `enable_write`, `allow_shell`.
- Write operations log in through the panel API using **API sessions**, so they do not kick out the admin's web session; read-only tools are enabled by default.
- Do not write tokens/passwords into logs or commit them to the repo; plugin logs record only the token file path, not the token value.

### 10.3 Development and testing

- Code: `plugins/mcp-agent/main.go`, `config.go`, `panel_client.go`, `proc.go`, `tools.go`; tests are split by topic across `*_test.go` (token verification, `tools/list`, loopback restriction, timeouts, process tree, config encryption, tool registry, etc.).
- Unit tests:
  ```bash
  go test ./plugins/mcp-agent
  ```
- Manual self-check (start the plugin first and copy the token from the config page):
  ```bash
  curl -X POST http://127.0.0.1:8787/p/mcp-agent/mcp \
    -H "Authorization: Bearer <token>" \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
  ```
  It should return 6 tools.
- Adding a tool: add one entry (name/description/inputSchema/permission/implementation) to the `mcpTools` registry in `tools.go`; `toolDefs()` and `callTool()` stay in sync automatically. Write operations must clearly define config toggles and auth; add unit tests. `serverInfo.version` must match the `version` in `manifest.yaml` (covered by a test).
- Security: `auth: none` should only be declared by plugins with their own strong authentication; declaring `auth: none` in third-party plugins does not automatically add them to the core whitelist. Public internet deployments must use HTTPS.

---

## 11. Performance and resource baseline

### 11.1 Reference values

Reference values from the README (linux/arm64, measured on Go 1.26; actual numbers vary by platform, Go version, and plugin set):

| Metric | Reference value | Notes |
|---|---|---|
| Core idle resident memory | ~8MB | Core process only, plugins not started |
| Core binary | ~18MB | Includes embedded frontend and official plugin packages |
| Plugin first cold start | ~1–2s | First menu click / plugin request; depends on plugin and host |
| Idle exit | Default 5 minutes | Adjustable via `IDLE_TIMEOUT`; keepalive plugins do not exit |

### 11.2 How to measure

- Core RSS: `ps -o pid,rss,cmd -p $(pgrep -x panel)` (RSS unit is KB), or read `VmRSS` from `/proc/$(pgrep -x panel)/status`.
- Binary size: `ls -lh bin/panel`.
- Cold start: in a logged-in browser open a plugin menu, or use a request with a login session to `/p/<plugin>/`; the first request includes launch time and the second is warm/ready time. For scripted measurement, use the browser Performance panel or time `curl` with a cookie; unauthenticated requests do not launch plugins.
- Plugin RSS: `ps -o pid,rss,cmd -p $(pgrep -f 'plugins/.*/bin/')`, or get the PID from `<PANEL_HOME>/etc/port-map.json` and measure.
- Idle exit: set `IDLE_TIMEOUT=10s`, request a plugin and wait >10s, confirm the plugin process is gone; keepalive plugins won't exit.
- Record platform/arch, Go version, enabled plugins, whether it was a first request, and cache/disk state; take the median over multiple runs.
- The current repo has no built-in Go benchmarks or pprof endpoints; if you need CPU/memory profiling, temporarily add `net/http/pprof` on a dev branch or write benchmarks for the core/plugins, then submit a separate PR.

---

## 12. AI-assisted development (important disclosure)

**AI programming assistants were used to assist development** of this project, and the resulting changes were merged under maintainer review. The specific scope and boundaries are as follows:

**What AI participated in**

- Code review and security audits: line-by-line inspection and fix suggestions for authentication, CSRF, gateway, plugin installation, file management, terminal, and other modules;
- Bug fixes and refactoring: e.g., removing the global lock on plugin cold start, atomic install/disk writes, adding SANs to self-signed certificates, cross-platform `.exe` and process management differences;
- Test completion: unit tests, building `gateway`/`config`/`cli` tests from scratch, and end-to-end tests with the `e2e` build tag;
- Documentation writing: README, this development guide, CHANGELOG, plugin SDK notes, and field-test records.

**What was not delegated to AI**

- Final merge decisions, release publishing, and production deployment;
- Any operation requiring credentials (GitHub tokens, server passwords) is authorized and controlled by the maintainer personally.

**What users need to know**

1. **AI-written code can still contain mistakes.** This project does not claim to be defect-free just because it "has tests"; please review it yourself and harden as needed,
   especially doing an independent security assessment before deploying to production.
2. **Traces can be seen in commit history.** Relevant commits have clear descriptions; if you find a problem, feel free to open an issue.
3. **The license is unaffected.** The project remains Apache-2.0, and AI assistance does not change any licensing terms (see [LICENSE](LICENSE)).

> We believe that putting "AI was used" out in the open is more honest than letting people mistakenly think this is a project hand-polished line by line by humans.
> If you have questions about any implementation, feel free to ask directly "why was this written this way" — the rationale for every key trade-off is written in the docs.

---

## Appendix: Official plugins

Below are ready-made reference implementations of the official plugins, suitable as templates for writing new plugins.

| Plugin | Language | Highlights (parts worth borrowing) |
|---|---|---|
| `hello` | Go | Minimal plugin skeleton; `//go:embed` frontend; graceful exit |
| `file-manager` | Go | File browse/upload/download/edit; `FM_ROOT` root restriction; symlink resolution; relative-path AJAX examples |
| `resource-monitor` | Go | Background collection + atomic snapshot (no longer sleeping per request); per-platform collection implementations |
| `terminal` | Go | WebSocket + PTY web terminal; Origin + gateway-injected header verification; child-process env var whitelist |
| `terminal` frontend | — | xterm 5.5.0 CSS (do not use placeholder files); `scrollback: 10000`, visible scrollbar, A-/A+ font size; home directory fallback to current user when systemd lacks `HOME` (root `/root`) |
| `https-front` | Go | TLS reverse proxy; three modes: self-signed (with SAN) / existing cert / ACME; hot certificate reload |
| `mcp-agent` | Go | MCP Streamable HTTP; Bearer token; command timeout and process tree reaping; loopback check for read-only endpoints |
| `cron` | Go | Manage system crontab: end-of-line markers distinguishing panel/manual entries, human-readable time descriptions and next run time, run once immediately |
| `firewall` | Go | Same abstraction over four backends (ufw/nft/iptables/firewalld); uses only its own tables/chains and never touches others' rules; "preview → apply → auto-rollback after 30s without confirmation"; deleting a rule that allows SSH requires explicit confirmation |
| `database` | Go | Credentials encrypted with AES-GCM on disk (refuses to save if `JWT_SECRET` cannot be read); three-tier authorization (read-only / write / destructive); automatically backs up live data before restore |
| `docker` | Go | Uses only docker CLI + `--format '{{json .}}'` (no SDK); typing container name required to delete; long tasks run in background + progress query; auto-detect compose v1/v2 commands at startup |

> `docker` detects compose flavor asynchronously after HTTP listening starts: Python's `docker-compose version` can take several seconds,
> and synchronous detection would exceed the panel's 6-second cold-start readiness window; until detection completes it is provisionally treated as `docker compose` (v2), and the confirmed result is logged once finished.

### External dependencies per plugin

Official plugins **do not pull in heavy third-party libraries**, but several depend on executables in the system. Check this table before deploying:

| Plugin | Required system commands | What happens if missing |
|---|---|---|
| `hello` | None | — |
| `file-manager` | None | — |
| `resource-monitor` | None (each platform uses its own collection implementation) | Non-Linux platforms show "not supported on the current platform" |
| `terminal` | None (uses creack/pty) | Windows has no PTY, and the page prompts to use SSH instead |
| `https-front` | `openssl` (only needed in "self-signed certificate" mode) | Without it you can only choose "use existing certificate" |
| `mcp-agent` | None | — |
| `cron` | `crontab` | Page clearly explains that cron is not installed and how to install it, without a blank screen |
| `firewall` | At least one of `ufw` / `nft` / `iptables` / `firewall-cmd`; `netfilter-persistent` also needed for persistence | If none: degrades to read-only, listing only local listening ports; without persistence tool: panel refuses to modify `/etc` and tells you what you can do |
| `database` | `mysql` (or `mariadb`) client, `mysqldump` | Prompts to install `default-mysql-client`; without a client it cannot connect to any database |
| `docker` | `docker` CLI; compose features also need `docker compose` (v2 plugin) or `docker-compose` (v1 standalone binary) | Prompts "not installed or current user lacks docker permission"; both compose forms are probed at startup and the log states which was chosen |

> Release archives only put `firewall` / `database` / `docker` in the **linux rows**: all three can compile on all three platforms,
> but what they manage only exists on Linux (iptables/nft, mysql client, docker).
> Installed on Windows/macOS they would only show "not supported on the current platform" — see `docs/M3-design.md` §1.1.

> Firewall rollback snapshots for unconfirmed changes are persisted to disk, so the plugin can still roll back automatically even if it restarts or crashes within the 30-second confirmation window.
