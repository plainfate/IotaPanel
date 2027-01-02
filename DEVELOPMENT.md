# IotaPanel 开发文档（保姆级）

> 本文面向第一次接触本项目的开发者，从零开始：准备环境 → 跑起来 → 理解框架 → 开发插件 → 发布。
> 通篇使用可直接复制执行的命令与完整可运行的代码示例，并解释每一步**为什么这么做**。
> 若你只是想安装/使用面板，看 [README.md](README.md) 即可；本文假设你打算**改代码或写插件**。
>
> 📌 本项目即 **MicroPanel** 的更名版：原名 MicroPanel（[github.com/plainfate/IotaPanel](https://github.com/plainfate/IotaPanel)），现更名为 **IotaPanel**，遵循 Apache-2.0 许可证。
>
> 🌐 English version: [DEVELOPMENT.en.md](DEVELOPMENT.en.md) · 贡献指南: [CONTRIBUTING.md](CONTRIBUTING.md)

---

## 目录

1. [环境准备](#1-环境准备)
2. [五分钟跑起来](#2-五分钟跑起来)
3. [框架总览](#3-框架总览)
4. [核心模块详解](#4-核心模块详解)
5. [插件开发（保姆级教程）](#5-插件开发保姆级教程)
6. [核心开发指南（改框架）](#6-核心开发指南改框架)
7. [常见问题 FAQ](#7-常见问题-faq)
8. [官方插件中心与内嵌插件更新](#8-官方插件中心与内嵌插件更新)
9. [贡献与 PR 流程](#9-贡献与-pr-流程)
10. [MCP Agent 开发](#10-mcp-agent-开发)
11. [性能与资源基线](#11-性能与资源基线)
12. [关于 AI 辅助开发（重要声明）](#12-关于-ai-辅助开发重要声明)

附录：[官方插件清单](#附录官方插件清单)

> 文档对应版本：**v0.5.1.1**。若你手上的代码与文中描述不符，以 `CHANGELOG.md` 与代码为准（本文件也会随之更新）。

---

## 1. 环境准备

| 依赖 | 版本 | 说明 |
|---|---|---|
| Go | **1.25+** | `go.mod` 声明 `go 1.25.0`；本仓库实测于 go1.26.7，当前开发机为 go1.27.5。低于 1.25 编译不过 |
| gzip | 任意 | `build.sh` 压缩内嵌插件用（一般系统自带） |
| bash | 任意 | `build.sh` / `package.sh` / `scripts/e2e-plugins.sh` 都是 bash 脚本；**Windows 上需要 Git Bash**，`cmd`/PowerShell 无法直接执行 |
| git / curl | 任意 | 版本管理与下载依赖 |
| Python 3 | 可选 | 只在写「Shell/Python 插件」时需要 |

三平台差异（以 0.5.1.1 为准）：

| 能力 | Linux | macOS | Windows |
|---|---|---|---|
| 核心（认证 / 网关 / 插件调度） | ✅ | ✅ | ✅ |
| 十个官方插件可编译 | ✅ | ✅ | ✅（`terminal` 编得出来但**跑不起来**：Windows 没有 PTY） |
| `panel start/stop/status/log` CLI | ✅ | ✅ | ❌ 依赖 `pgrep`/`nohup`/`systemctl`/`/proc`，Windows 请直接运行 `bin\panel.exe` |
| `./build.sh` / `./package.sh` | ✅ | ✅ | ✅（Git Bash） |

检查环境：

```bash
go version        # 需要 >= go1.25
gzip --version
bash --version
```

> 国内网络拉取 Go 依赖慢/失败时，设置代理后重试：
> ```bash
> export GOPROXY=https://goproxy.cn,direct
> ```

---

## 2. 五分钟跑起来

```bash
git clone https://github.com/plainfate/IotaPanel.git
cd IotaPanel

# 1. 构建（编译官方插件并内嵌 + 编译核心 → bin/panel，约 30 秒）
./build.sh

# 2. 运行开发版（数据放到 /tmp/mp-dev，不污染系统）
PANEL_HOME=/tmp/mp-dev LISTEN_ADDR=127.0.0.1:8787 ./bin/panel

# 3. 浏览器打开 http://127.0.0.1:8787
#    首次进入初始化向导：先填「一次性初始化令牌」，再建管理员账号、勾选基础插件
```

**初始化令牌（v0.3.12 起）**：未初始化时面板会生成 `PANEL_SETUP_TOKEN`，写进 `<PANEL_HOME>/etc/.env`，
并在启动日志里打印**一次**（只到终端 / journal，不写入 `logs/panel.log`）。取法：

```bash
grep PANEL_SETUP_TOKEN /tmp/mp-dev/etc/.env
```

建号完成后令牌立即作废（`.env` 中该行被清空）。

```bash
# 4. 跑测试（另开终端）
go test ./...                                    # 单元/集成测试，约 30 秒
go test -tags e2e -count=1 ./internal/e2e/       # 真起进程的端到端测试，约 30 秒
./scripts/e2e-plugins.sh                         # 官方插件冒烟脚本（Linux/macOS/Git Bash）
```

**关键点**：`PANEL_HOME` 是面板的"家"——所有数据（数据库、插件、日志、配置）都在这个目录下，删掉它等于重置面板。开发时用 `/tmp/xxx` 最省心。

> `go test -race` 需要 C 编译器（cgo）。本机没有 gcc 时会报 `-race requires cgo`，
> 这类检查交给 CI（`build.yml` 里跑的是 `go test -race ./...`）。

---

## 3. 框架总览

### 3.1 一张图看懂架构

```text
浏览器
  │  HTTP(S) 请求
  ▼
┌─────────────────────── 面板核心（单个 Go 二进制，常驻约 8MB）───────────────────────┐
│  HTTP 服务器 :8787                                                               │
│  ├─ 静态前端（内嵌 HTML/CSS/JS，登录页/主界面/向导）                               │
│  ├─ REST API（/api/*：认证、插件管理、设置、账户…）                                │
│  └─ 反向代理网关（/p/<插件名>/*：转发到插件进程，带登录校验）                       │
│  组件：config 配置 · db 存储 · auth 认证 · plugins 进程管理 · gateway 网关          │
└───────────────────────────────────────────────────────────────────────────────────┘
  │  按需冷启动：注入环境变量 + 分配端口
  ▼
┌─ 插件进程 A（任意语言，独立进程，独立端口）─┐  ┌─ 插件进程 B ─┐
│ 如 file-manager / terminal / 你自己写的插件   │  │   …          │
└───────────────────────────────────────────┘  └──────────────┘
```

**设计哲学（记住这三点，看代码就不迷路）**：

1. **核心只做三件事**：用户认证、反向代理网关、插件进程管理。不含任何"运维功能"（文件管理、监控……都是插件）。
2. **插件 = 独立进程**：与核心之间只通过「环境变量 + HTTP + 端口映射」通信，不共享内存、不做进程内调用。插件崩了核心没事，核心重启也不杀保活插件。
3. **按需启动**：开机只有核心在跑；点菜单才拉起插件，空闲自动退出。

### 3.2 目录结构

```text
IotaPanel/
├── cmd/panel/                # 核心入口（main.go 启动流程 + cli.go 命令行）
├── internal/
│   ├── config/               # 配置：.env / 环境变量解析、初始化令牌
│   ├── db/                   # 存储：轻量 JSON（users/plugins/sessions/settings）
│   ├── auth/                 # 认证：PBKDF2 口令哈希 + HMAC 会话令牌
│   ├── plugins/              # 插件管理器：生命周期 + 安装/卸载（最重要的模块）
│   ├── gateway/              # 反向代理网关（/p/<name>/*）
│   ├── api/                  # REST API 与页面路由（所有 HTTP 入口）
│   ├── e2e/                  # 端到端测试（//go:build e2e，默认不参与 go test ./...）
│   └── embed/                # 内嵌资源：
│       ├── web/              #   前端（纯 HTML/CSS/JS，编译期内嵌）
│       │   ├── css/panel-theme.css  #   核心与全部官方插件共用的主题 token
│       │   ├── js/panel-theme.js    #   主题同步脚本（localStorage + storage/postMessage）
│       │   ├── js/panel-shared.js    #   核心与插件页共用纯工具（esc/api/pageToast）
│       │   ├── js/panel-plugin-i18n.js  # 官方插件页共享中英文切换（window.PLUGIN_I18N / MPI18N）
│       │   ├── js/panel-plugin-ui.js    # 官方插件页共享点击复制与 toast（MPUI）
│       └── plugins/          #   官方插件包（build.sh 生成；.keep 被跟踪以保证干净 clone 可编译）
├── plugins/                  # 官方插件源码（10 个：含 cron/firewall/database/docker 等）
├── scripts/                  # 辅助脚本（plugins.sh 插件清单；e2e-plugins.sh / e2e-plugins.ps1 冒烟测试）
├── build.sh                  # 构建脚本（插件编译内嵌 + 核心编译；Windows 目标自动补 .exe）
├── package.sh                # 多平台打包脚本（4 平台 dist/*.tar.gz + .sha256，含行尾自检）
├── install.sh                # 一键安装脚本（部署 + systemd + panel 命令 + 令牌提示）
├── README.md / README.en.md  # 中文 / 英文说明
├── CHANGELOG.md              # 版本变更记录（每版都要写）
├── DEVELOPMENT.md            # 本文件
├── .gitattributes            # 统一 LF（否则 Windows 检出会把 CRLF 带进发布包）
└── .github/workflows/        # CI：build + vet + gofmt 门禁 + test -race + 六目标交叉编译
```

依赖极少：核心只有 `gopkg.in/yaml.v3`（manifest 解析）与 `golang.org/x/crypto`（ACME/加密辅助）；
终端插件额外用 `creack/pty` 和 `gorilla/websocket`。

---

## 4. 核心模块详解

### 4.1 入口 `cmd/panel/main.go` —— 启动流程

`main()` 做的事按顺序：

1. **解析命令行**：`panel version/start/stop/restart/status/log/reset-password/uninstall/help` 走 `runCLI`；`panel serve`（或没有参数）才真正启动服务。**未知参数会报错退出**（不要当成服务启动）。
2. **设置内存上限**：`GOMEMLIMIT=48MB`（可用环境变量覆盖），防止突发请求撑大常驻内存。
3. **加载配置** `config.Load()`：确定 `PANEL_HOME` → 读 `.env` → 组装配置（监听地址、JWT 密钥、空闲超时、端口池）。
4. **写运行标记** `/tmp/iotapanel-home`（0600），供非 systemd 下 `panel start` 恢复安装目录（Windows 上跳过，避免在盘符根目录留垃圾）。
5. **打开数据库** `db.Open()`：损坏时自动回退 `.bak`，并把坏文件另存 `.corrupt`；`OpenWarning()` 的结果会打一条 WARN。
6. **扫描插件目录** `syncPluginsFromDir()`：`<home>/plugins/` 下手动放入的插件自动登记（拷贝即安装）；manifest 不过的被跳过并告警。
7. **生成初始化令牌**（仅在还没有管理员时）：`config.EnsureSetupToken()` → **只打印到终端/日志流，不写入 `logs/panel.log`**；
   日志文件里只留「令牌在 etc/.env」这一句。
8. **创建插件管理器** `plugins.NewManager()` + `Load()`：读 `port-map.json`，认领仍存活的插件进程
   （认领时校验「该 PID 的镜像确实属于这个插件目录」，防 PID 复用后把请求代理到无关进程）。
9. **创建 HTTP 服务** `api.NewServer()`，启动监听；监听地址是全接口时打印「正在所有网卡上监听明文 HTTP」的 WARN。
10. **退出顺序**（收到 SIGTERM/SIGINT 时）：先 `httpSrv.Shutdown`（收口、给在途请求 5 秒）→ 并行 `mgr.Shutdown()`
    （只停非保活插件）→ 显式 `database.Close()` 落盘 → `os.Exit(0)`。
    注意 `os.Exit` 不执行 `defer`，所以落盘必须显式调用，否则「改完设置立刻重启」会丢设置。

`panel reset-password` 是忘记管理员密码时的 CLI 救援入口：先停服 → 生成强随机新密码 → 写库并吊销全部会话（含 API 会话）→ 恢复服务原状态 → 在终端打印新密码；面板本来未运行时**不会**顺手启动服务。

### 4.2 配置 `internal/config/config.go`

配置来源：**环境变量 > `.env` 文件**（`<home>/etc/.env`，环境变量优先）。`.env` 只解析进内存映射，
**不会写进进程环境**（否则 `JWT_SECRET` 会通过 `os.Environ()` 泄漏给每个插件子进程）。

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `PANEL_HOME` | 自动推导或 `/data/panel` | 安装目录。解析顺序：环境变量 → 二进制位置（`<dir>/bin/panel` → 父目录）→ `/data/panel`；若 `.env` 里的 `PANEL_HOME` 指向别处，会**改读那个目录的 `.env`**（两阶段读取） |
| `LISTEN_ADDR` | `:8787` | `:8787` 全部网卡双栈；`0.0.0.0:8787` 仅 IPv4；`127.0.0.1:8787` 仅本机 |
| `JWT_SECRET` | 自动生成并写入 `.env` | 会话签名密钥，务必保密；丢失后所有会话失效 |
| `PANEL_SETUP_TOKEN` | 未初始化时自动生成 | 一次性初始化令牌；初始化完成后被清空，且写入 `PANEL_SETUP_DONE=1` 防止从其它来源「复活」 |
| `IDLE_TIMEOUT` | `5m` | 插件空闲退出时间（Go duration 格式，如 `5m`/`90s`） |
| `PORT_START` / `PORT_END` | `19000` / `19999` | 插件端口池，`START > END` 会直接报错 |
| `PANEL_TRUST_PROXY` | 关 | 面板部署在**受信反代**之后才设 `1`：信任 `X-Forwarded-*` 头（CSRF 校验、cookie Secure、网关协议透传、真实客户端 IP 识别）。直连模式忽略这些头，防伪造 |

> ⚠️ 公网部署必须前置 HTTPS（内置 https-front 插件或 Nginx/Caddy），并设 `PANEL_TRUST_PROXY=1`。

### 4.3 存储 `internal/db/db.go`

- 单一 JSON 文件 `data/panel.json`，结构：`users / plugins / sessions / settings`。
- **原子写盘顺序**（任何一步失败都不会让主文件消失）：写 `panel.json.tmp` 并 `fsync` → 把旧内容另存为 `.bak`
  → `rename(tmp → panel.json)`。启动时清理残留 `.tmp`；主文件损坏时回退 `.bak`，并把坏文件改名为 `.corrupt` 留证。
- 所有写操作即时落盘（写穿式），无需手动保存；`Close()` 幂等且加锁。
- 会话令牌**只存 SHA-256 指纹**，不存明文；会话表有上限（512）并按过期/吊销修剪。

### 4.4 认证 `internal/auth/auth.go` + `internal/api/server.go` 的 auth 中间件

- **口令哈希**：PBKDF2-SHA256，**60 万次迭代**，每用户随机 16 字节盐。盐格式 `"600000:<hex>"` 携带迭代次数；旧版 10 万次哈希登录后**自动升级**（`NeedsRehash` + 登录时重写）。
- **会话令牌**：`base64url(JSON{uid, u, exp, j}) . HMAC-SHA256签名`，写入 cookie `mp_session`（HttpOnly + SameSite=Lax，HTTPS 下 Secure）。
- **中间件流程**（`auth()`）：
  1. 读 cookie；
  2. 验签 + 校验过期（`ParseToken`）；
  3. 按令牌指纹查数据库会话 → 必须存在且未被吊销（支持强制下线/踢人）。
- **单账号单会话**：新登录立即吊销该账号其他会话。
- **登录保护**：失败锁定（默认 5 次 / 15 分钟，`/api/security` 可调）、登录页可选「记住我」（30 天）。
- **客户端 IP（`s.clientIP`，`internal/api/account.go`）**：仅 `PANEL_TRUST_PROXY=1` 时采信 `X-Forwarded-For` **最右侧**合法地址（受信反代追加的那一跳），其次 `X-Real-IP`，其余情况一律用 TCP 对端。登录失败锁定、初始化令牌校验、会话记录的 IP 与访问日志共用该函数；直连部署若采信代理头，攻击者可伪造任意 IP 绕过锁定计数。
- **API 会话吊销**：登录互踢用 `RevokeOtherSessions`（刻意放过 `api: true` 的 MCP Agent 会话）；改密与「下线其他全部会话」必须用 `RevokeOtherSessionsIncludingAPI`，连 API 会话一起吊销，否则口令轮换/强制下线后旧凭据仍有效。`GET /api/account/sessions` 的 `api` 字段标注这类会话。

### 4.5 插件管理器 `internal/plugins/manager.go` —— 最核心的模块

> 该模块按职责拆成 `manager.go`（生命周期/状态）、`manager_idle.go`（空闲/保活）、`manager_process.go`（端口/进程/日志）；下面按机制说明。

插件生命周期状态机：

```text
未运行 ──Start()──▶ 启动中（分配端口→注入环境变量→exec→等端口就绪 ≤6s）
                        │ 成功
                        ▼
                   运行中 ──Touch() 重置空闲计时──▶ 继续运行
                        │ 空闲超时（非保活）           │ 保活
                        ▼                             ▼
                   idle 退出（回收）             常驻（核心重启后由 port-map 认领复用）
```

关键机制（阅读源码时的路线图）：

| 机制 | 位置 | 说明 |
|---|---|---|
| 冷启动 | `Start()` | 读 manifest → `allocPortLocked(bind)` 分配端口 → `exec` 插件进程（注入环境变量）→ `waitPort` 等端口就绪（6s 超时）→ 写 `port-map.json` |
| 空闲退出 | `armIdleLocked` | `time.AfterFunc(IDLE_TIMEOUT)` **事件驱动**，无常驻轮询协程；每次请求 `Touch()` 重置计时器 |
| 保活 | `ApplyKeepalive` / `Load()` | 保活插件跳过空闲计时；核心 SIGTERM 时不杀；重启后 `Load()` 扫描 `port-map.json`，端口仍被占用则**认领复用同 PID**，不重启进程 |
| 停止 | `Stop()` | 删除运行时条目 → `killProc`：SIGTERM 优雅退出，等 3 秒再 SIGKILL；**发信号前校验进程启动节拍**（防 PID 被系统复用后误杀无辜进程） |
| 崩溃清理 | `Start()` 内的 goroutine | 进程退出（`cmd.Wait` 返回）立即从运行表删除条目 → 下次请求自动重新拉起 |
| 端口预留 | `Start()` | 冷启动时先预留端口再拉起进程，避免并发启动撞到同一端口 |
| 在途请求保护 | 空闲计时 | WebSocket / SSE / 长任务等活跃请求不会被空闲退出误杀；`SetIdle` 能重设或关闭既有计时器 |
| 保活进程死亡检测 | `Load()` / 运行表 | 认领的保活插件进程死亡后会被检测并清理，下次访问重新拉起 |
| 日志 | `Start()` | 插件输出写入 `<home>/logs/plugins/<name>.log`，超 20MB 启动时轮转保留 `.1` |

**防火墙回滚快照持久化**（`plugins/firewall`）：「预演 → 应用 → 30 秒不确认就自动回滚」的未确认变更快照会落盘保存，
插件在确认窗口内重启或崩溃后仍可自动回滚，不会把未确认的风险规则留在系统上。

| `firewall` | Go | 四套后端（ufw/nft/iptables/firewalld）同一抽象；只用独立表/链、从不碰别人的规则；「预演 → 应用 → 30 秒不确认就自动回滚」（快照持久化，插件重启/崩溃后仍可回滚）；删放行 SSH 的规则要显式确认 |

### 4.6 网关 `internal/gateway/proxy.go`

- 路由：`/p/<插件名>/<路径>`（**必须登录**）。
- 行为：插件未运行则先 `Start()` 冷启动（约 0.2-1 秒）→ `Touch()` 重置空闲计时 → `httputil.ReverseProxy` 转发到 `http://<插件bind>:<端口>`。
- **超时与连接池**：共享一个 `http.Transport`（建连 3s、等响应头 30s、空闲连接复用）。
  没有这两个超时，插件「accept 了但不应答」时请求会永久悬挂——HTTP 服务的 `ReadHeaderTimeout` 管不到这种情形。
- **请求头处理**：注入 `X-Forwarded-Proto`（仅受信反代模式透传）、`X-Forwarded-Host`（原始 Host）、`X-Panel-Plugin`（插件名）；
  **先剥离客户端自带的 `X-Forwarded-For`** 再由 `ReverseProxy` 写入真实来源，防止插件被「我来自 127.0.0.1」骗过。
- **路径改写**：`Path` 与 `RawPath` 成对设置（只改 `Path` 会留下旧转义，含 `%2F` 的路径会被下游按旧形态解释）。
- **错误脱敏**：插件连不上时只回「固定文案 + 诊断编号」，细节写日志；启动失败原因里的安装目录绝对路径会被裁成相对路径。
- 支持 WebSocket 升级（终端插件依赖），并实现了 `http.Flusher` 透传（SSE/流式响应；`Accept: text/event-stream` 或 `?stream=1` 时立即刷新）。

### 4.7 API 层 `internal/api/`

> 该包按职责拆成 `server.go`（路由/网关）、`server_middleware.go`（鉴权/中间件）、`server_static.go`（静态文件）、`handlers.go`（登录/插件/设置）、`handlers_setup.go`（初始化）、`install_bundled.go`（内嵌安装）、`store.go`（URL 安装）等；下面按功能说明。

**中间件栈**（外层→内层）：

```text
limitAPIBody（/api/* 请求体 ≤ 64 KiB） → logRequests（访问日志） → securityHeaders（安全响应头） → csrfCheck（Origin/Sec-Fetch-Site 校验） → 路由（auth 认证）
```

| 中间件 | 作用 |
|---|---|
| `logRequests` | 记录 method/path/status/来源 IP/耗时（WebSocket 升级记为 101） |
| `securityHeaders` | `X-Frame-Options: SAMEORIGIN`、`X-Content-Type-Options: nosniff`、HTTPS 下 HSTS；HTML 页面加 `Cache-Control: no-store` |
| `csrfCheck` | POST/PUT/DELETE 校验 `Origin`：存在则必须同源；缺失时用 `Sec-Fetch-Site` 兜底（跨站直接 403）；两者都没有的非浏览器客户端放行 |
| `auth` | 校验登录会话（见 4.4），写入会话到请求 context；`loggedIn()` 与它共用同一份 `parseSession`，避免两处逻辑漂移 |
| `limitAPIBody` | `/api/*` 请求体上限 **64 KiB**（超限 413，含分块传输）。登录等接口在认证前就解码 JSON，不限流会被匿名大包打爆 48MB 堆上限；`/p/*` 插件网关不受此限，文件上传由插件自行限制 |

**路由速查**（完整列表见 `server.go Handler()`）：

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/api/login` `/api/logout` | 登录 / 退出（logout 会按令牌指纹吊销服务端会话） |
| GET | `/api/status` `/api/me` `/api/log` | 状态 / 当前用户 / 核心日志末尾 |
| GET/POST | `/api/setup/state` `/api/setup/verify` `/api/setup/progress` `/api/setup/start` `/api/setup/status` | 初始化向导。`state`/`verify`/`progress` 公开：`progress` 只回 `complete`/`failed` 两个布尔值（不泄露插件名），用于建号后通行证失效时判断「可以跳登录页了」；`start`/`status` 需「向导通行证 cookie」，其中 `status` 的 `current` 字段含插件名，故不对匿名开放 |
| POST | `/api/system/ack-insecure` | 明文 + 全网卡监听时的「风险已知晓」确认（只写一个标记，登录前可调用） |
| GET/POST/DELETE | `/api/plugins` `/api/plugins/{name}/start\|stop\|restart\|keepalive\|log` | 插件管理 |
| GET | `/api/store` | 官方插件中心目录；每项含 `installed_version` 与 `update_available`（内嵌包版本高于已安装版本时为 true） |
| POST | `/api/store/{name}/install` `/api/store/install-url` | 官方插件中心一键安装/更新（保留保活设置与安装时间，运行中先停后启）/ URL 安装 |
| GET/PUT | `/api/settings` `/api/security` | 设置 / 登录安全策略 |
| GET/POST | `/api/account` `/api/account/password` `/api/account/username` `/api/account/sessions*` | 账户与会话 |
| POST | `/api/system/restart` | 重启面板 |
| POST/GET/DELETE | `/p/{name}/*` | 插件网关（默认需登录；白名单插件的 `/mcp` 另行判断） |

**免面板登录的特例**（`handlePluginGateway` + `noAuthPlugins`）：只有白名单插件（目前仅 `mcp-agent`）、
且请求是 **`POST /p/<name>/mcp`** 时，才跳过面板登录——鉴权交给插件自己的 Bearer 令牌。

> ⚠️ 这里**只放行 POST**，是踩过坑的结论：0.3.15 曾为兼容「用 GET 开 SSE」的客户端放开 GET/DELETE，
> 而插件的配置页用 `GET /` 通配注册、页面里带着 Bearer 令牌——结果任何人一次未授权 GET 就能读走令牌。
> 真需要 SSE 的插件事后单独加一条「必须带 Bearer」的 GET 规则，绝不能靠放宽网关来兜。

### 4.8 前端 `internal/embed/web/`

- **纯原生 HTML/CSS/JS，无构建步骤**——编译期内嵌进二进制，所以保持"单一自包含文件"。
- 页面：`login.html`（登录）、`setup.html`（初始化向导，含令牌步骤）、`index.html`（主界面）。
- `js/app.js`：主逻辑（路由、侧边栏、插件页、设置页）；`js/i18n.js`：**简体中文 / English** 两种语言，
  所有可见文案都应带 `data-i18n`（或缺省走 `t()`），不要硬编码中文。
- **主题约定（核心与全部官方插件页统一）**：
  - 共享 token 文件：`css/panel-theme.css` 与 `js/panel-theme.js`，页面 `<head>` 里引用
    `<link rel="stylesheet" href="/css/panel-theme.css">` 与 `<script src="/js/panel-theme.js"></script>`。
  - 主题共 **5 套 × 浅/深 2 种外观模式**：`sage`（鼠尾草绿）、`ocean`（睡莲蓝）、`rose`（玫瑰园）、
    `lilac`（丁香紫）、`mono`（黑白简约，纯灰度）；属性写在 `<html>` 上：`data-theme` 与 `data-mode=light|dark`。
  - 颜色、字号、间距、圆角、按钮与卡片一律使用 token（`--bg/--panel/--border/--text/--muted/--accent/--ok/--warn/--danger`、
    `--fs-*`、`--space-*`、`--radius*`），**不要在页面里写死配色或深色兜底值**。
   - `js/panel-theme.js` 读取 `localStorage` 的 `mp-theme` / `mp-mode` 并监听 `storage` 事件与父页面
     `mp-theme` `postMessage`，核心设置页切换后同源 iframe 内即时跟随；修改主题白名单时后端
     `internal/api/handlers.go` 的 `themeNames` 也要同步。
- **主题 token 细节（0.5.1）**：`--radius-sm` / `--radius` / `--radius-lg` 适度加大到
  `10px` / `14px` / `18px`，新增 `--shadow-sm` / `--shadow-lg` 用于卡片与商城卡片的悬停层次；
  设置卡片与关于卡片增加边框过渡，页面留白略增。仍应只使用共享 token，不要写死圆角/阴影。
- **官方插件页中英文双语（全部 10 个官方插件）**：
  - 共享脚本 `internal/embed/web/js/panel-plugin-i18n.js`：每个插件页先在 `<head>` 定义
    `window.PLUGIN_I18N = { 'zh-CN': {...}, 'en': {...} }`，再引入 `/js/panel-plugin-i18n.js`。
  - 静态文案用 `data-i18n`（文本）、`data-i18n-ph`（placeholder）、`data-i18n-title`（title）、
    `data-i18n-aria`（aria-label）；动态文案用 `MPI18N.t('key', { var: value })`，并监听
    `document` 的 `mpi18n:change` 事件在语言切换后重绘。字典缺项回退 `zh-CN`。
  - **语言同步**：语言取自面板设置页写入的 `localStorage('mp-lang')`（`zh-CN` / `en`）；
    核心 `js/app.js` 在切换语言及打开插件 iframe 时通过同源
    `postMessage({ type: 'mp-lang', lang })` 同步，插件脚本也监听 `storage` 事件以覆盖同源多标签页。
    设置页的语言选项下提示「插件页会跟随这里的语言切换中英文」。
  - **边界**：后端返回的动态文本（如 cron 的人话时间 `human`、部分错误/警告文案）仍可能保持中文，
    双语字典只覆盖插件前端自己生成的文案；不要把后端返回串当成已翻译内容。
  - **插件名与菜单名的英文**：manifest 支持 `title_en`、`description_en` 与每个菜单的
    `menus[].title_en`；核心 `/api/plugins` 与 `/api/store` 会把英文字段带给前端，
    侧边栏、插件中心、抽屉与初始化向导按当前界面语言选择显示（缺英文时回退中文）。
- **核心与插件页共用的纯工具脚本**：`internal/embed/web/js/panel-shared.js` 提供
  `MPUI.esc`（HTML 转义）、`MPUI.api`（JSON 请求封装，核心主界面传入 `redirectOn401: true`）
  与 `MPUI.pageToast`（绑定页面 `#toast` 的轻提示工厂）；`panel-plugin-ui.js` 只负责复制与浮动提示，
  不再覆盖这些工具。核心 `js/app.js` 与全部官方插件页都先加载 `panel-shared.js`。
- **官方插件页共享 UI 脚本**：`internal/embed/web/js/panel-plugin-ui.js` 提供
  `MPUI.toast(msg, kind)` 与 `MPUI.copyText(value)`（Clipboard API + `execCommand` 兜底），
  并统一处理 `[data-copy]`、`code`、`.cmd`、`pre` 的点击复制与中英文轻提示；
  按钮/链接/表单控件默认保留自身行为（显式 `data-copy` 除外），用户正在拖选文本时不抢点击。
  所有 10 个官方插件页都同时引入 `panel-plugin-i18n.js`、`panel-shared.js` 与 `panel-plugin-ui.js`。
  交互基线：代码块/命令预览必须可点击复制，加载中/处理中禁用并给出反馈，失败可重试，
  移动端支持触控与窄屏布局。
- **响应式与无障碍**：核心与插件页需适配移动端窄屏；对话框要有关联的语义/键盘可达性，toast 使用 `aria-live`，
  登录/初始化表单使用正确的 POST、`noscript` 提示、失败出口与 `autocomplete` 属性。
- **安全约定**：所有进入 `innerHTML` 的动态文本必须过 `esc()` 转义（防止存储型 XSS——插件元信息是外部输入）。
- **打开插件页的正确姿势**：先 `POST /api/plugins/{name}/start` 确保进程就绪，再设置 iframe 的 `src`；
  失败就把后端原因显示在遮罩层上，而不是让用户看一页 502 JSON。
- 主界面前端调用 API 用**绝对路径**（`/api/...`）；**插件自己的前端页面必须用相对路径**（见 5.6）。

### 4.9 错误处理与并发约定

这些约定是 0.5.1.1 重构后形成的硬约束，改核心/插件时请遵守：

- **状态写入失败必须显式处理**：数据库、配置文件、回滚记录等写入失败要返回错误或明确告警；连接关闭、进程信号、临时文件清理可以尽力而为，但不能影响主流程结果。
- **等待用信号/超时，不用固定 sleep**：优先用 channel、context、ticker 或显式超时；不要用 `time.Sleep` 猜“应该完成了”。
- **插件冷启动等待用完成信号**：安装/更新前用 `Manager.WaitStarting(ctx, name)`，不要在安装锁内轮询。
- **官方插件名单唯一来源**：`scripts/plugins.sh` 的 `ALL_PLUGINS` / `plugin_list()`；`build.sh` 与 `package.sh` 都从这里读取。
- **前端共享工具**：纯工具放 `panel-shared.js`，复制/浮动提示放 `panel-plugin-ui.js`；新插件页必须同时引入。
- **提交前检查**：`gofmt -l .`、`go vet ./...`、`go test ./...`；并发相关改动再跑关键包 `go test -race`。

---

## 5. 插件开发（保姆级教程）

### 5.1 插件是什么 —— 三条铁律

**插件 = 一个目录 + `manifest.yaml`**，目录放到面板的 `plugins/` 下即被识别。你的程序只要满足：

1. **监听 `$PLUGIN_PORT` 端口**（HTTP），提供页面或 API；
2. **收到 SIGTERM 优雅退出**（面板停止/重启时调用）；
3. **默认只监听 `127.0.0.1`**（`manifest.bind`，外部流量统一走面板网关，更安全）。

除此之外**不限语言**：Go、Rust、Python、Node.js、Shell……什么都能写。核心不关心你用什么语言，只负责"分配端口 + 拉起进程 + 反向代理"。

### 5.2 `manifest.yaml` 完整参考

下面这份是 **0.3.15 实测跑通**的第三方插件清单（字段全写满，可按需删减）：

```yaml
name: sdkdemo            # 必填。插件唯一标识，必须与插件目录名完全一致
title: SDK 自检           # 侧边栏显示名（缺省 = name）
version: 1.0.0
author: sdk-check
description: 验证第三方插件 SDK 契约
language: go             # 仅展示用，核心不据此做任何判断
command: bin/sdkdemo     # 必填。入口可执行文件，相对插件目录（不能是绝对路径、不能含 ..）
args: []                 # 可选。追加给 command 的参数
bind: 127.0.0.1          # 插件监听地址（默认 127.0.0.1）。对外服务才改 0.0.0.0
keepalive: false         # 安装时默认开启保活（进程常驻、核心重启也不停）
auth: ""                 # "" = 需面板登录；"none" = 免面板登录（详见 5.11）
menus:                   # 可选。注入侧边栏的菜单，可多个
  - title: SDK 自检
    icon: 🧪
    path: /              # 插件侧路径；iframe 会加载 /p/<插件名>/<path>
    section: tools       # 分组标记，当前侧边栏按插件分组，写 tools 即可
```

**校验规则**（`internal/plugins/manifest.go` 的 `parseManifest`，任一不满足即拒绝登记）：

| 规则 | 说明 |
|---|---|
| `name` 必填 | 且必须匹配 `^[a-z0-9][a-z0-9._-]{0,63}$`（小写字母数字开头，只含小写字母/数字/点/下划线/连字符） |
| `name` == **目录名** | 不一致直接拒绝。安装、卸载、日志、端口映射全部以目录名为准，两者不一致会出现「显示已安装但起不来」 |
| `command` 必填 | 必须是插件目录内的**相对路径**：拒绝绝对路径、盘符、`..`、反斜杠穿越 |
| `bind` 只允许地址 | 不含端口、不含空白（端口由面板分配） |
| 其余字段 | 可选；`title` 缺省回退成 `name` |

> ⚠️ `command` 是**直接 exec**，不经过 shell。所以：
> - Windows 目标入口必须是 `.exe`（`build.sh` 对内嵌插件会自动补后缀并改写本字段）；
> - 脚本插件必须有 shebang 和可执行位（`chmod +x`），Windows 上则必须写成 `xxx.exe` 或 `cmd /c xxx.bat` 这类可执行形式。

### 5.3 核心注入的环境变量

| 变量 | 说明 |
|---|---|
| `PLUGIN_PORT` | 面板从端口池（默认 19000-19999）分配给**你**的端口，必须监听它 |
| `PLUGIN_BIND` | 监听地址，等于 `manifest.bind`（可能为空，此时按 `127.0.0.1` 处理） |
| `PLUGIN_NAME` | 插件名（= 目录名） |
| `PANEL_HOME` | 面板安装目录（读配置/写数据时用，别假设它是 `/data/panel`） |
| `IOTAPANEL_VERSION` | 核心版本号，用于兼容性判断或页面展示 |

**环境变量是白名单注入的**：核心只透传 `PATH`、`HOME`、`LANG`、`TMPDIR` 与 Windows 必需项（`SystemRoot`/`COMSPEC`/`PATHEXT` 等），
`JWT_SECRET` 这类面板机密**不会**出现在插件进程里。所以插件不要指望从环境变量读到面板密钥——需要什么就让用户在插件自己的配置里填。

### 5.4 教程一：Go 插件（最小可运行示例）

一个完整的 Go 插件只需要「读端口 → 起 HTTP 服务」两步，`//go:embed` 只是为了让前端跟着二进制走：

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
		// 只有手动调试时才走这里；被面板拉起时 PLUGIN_PORT 一定存在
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

	// 必须监听面板分配的地址+端口
	_ = http.ListenAndServe(net.JoinHostPort(bind, port), mux)
}
```

打包成插件：

```bash
mkdir -p my-plugin/bin
cd my-plugin && go mod init my-plugin && go build -o bin/my-plugin .
```

**关于优雅退出**：插件被停止时核心先发 `SIGTERM`（Windows 上直接终止进程，因为 Windows 没有可捕获的 SIGTERM），
3 秒内未退出才 `SIGKILL`。需要落盘收尾的插件应处理 `SIGTERM`；纯无状态插件可以不处理。

### 5.5 教程二：Shell/Python 插件（零编译）

不需要 Go 也能写插件。目录结构：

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
# bin/start.sh —— 必须 chmod +x，且第一行 shebang 不可少
cd "$(dirname "$0")/../web"
exec python3 -m http.server "${PLUGIN_PORT:?缺少 PLUGIN_PORT}" --bind 127.0.0.1
```

三个必须知道的限制：

1. **`command` 直接 exec，不经过 shell**。所以脚本要自己带 shebang 并 `chmod +x`；`~/xxx`、管道、变量展开都不会被解释。
2. **Windows 上 .sh 无法直接执行**：要么把入口改成 `.bat`/`.cmd`/`.exe`，要么用 Go/Node 打包成可执行文件。
3. **解释器要在 PATH 里**：核心只透传白名单环境变量（含 `PATH`），`python3` 不在 PATH 里就会启动失败——日志里会看到 `executable file not found`。

### 5.6 教程三：带 Web UI + API 的插件 —— 前端铁律

前端页面放在 `web/` 目录，通过 iframe 嵌入面板主区域。**铁律：插件页面内的 AJAX 必须用相对路径**：

```javascript
// ✅ 正确：相对路径 —— iframe 地址是 /p/my-plugin/，相对路径解析为 /p/my-plugin/api/xxx
const data = await fetch('api/data');

// ❌ 错误：绝对路径会打到面板核心 404（面板的 /api/* 是核心自己的 API，不是你的）
const data = await fetch('/api/data');
```

同理，页面里引用自己的静态资源也用相对路径：

```html
<!-- ✅ -->
<script src="js/app.js"></script>
<link rel="stylesheet" href="css/style.css">
```

Go 插件里用 `//go:embed web` 内嵌前端再按路径读出即可（参考 `plugins/hello/main.go` 的 `handleIndex`）。

**主题必须跟随面板（全部官方插件页均已遵守）**：iframe 读不到父页面的 CSS 变量，因此插件页直接引用核心提供的
`/css/panel-theme.css` 与 `/js/panel-theme.js`（同源共享），使用其中的主题 token，而不是各自复制色板或写死颜色。
这样 5 套主题 × 浅/深模式在核心与插件间始终一致，设置页切换后 iframe 即时同步。

**官方插件页的双语与交互同样走共享脚本**：在 `<head>` 中定义 `window.PLUGIN_I18N` 字典后引入
`/js/panel-plugin-i18n.js`，并用 `data-i18n*` / `MPI18N.t()` 标注文案；再引入 `/js/panel-shared.js` 与 `/js/panel-plugin-ui.js`
让 `[data-copy]`、`code`、`.cmd`、`pre` 支持点击复制与 `MPUI.toast` 提示。语言来自 `localStorage('mp-lang')`，
父页面切换语言或打开 iframe 时以 `postMessage({ type: 'mp-lang', lang })` 同步，同源 `storage` 事件也会触发更新；
后端返回的动态文案（如 cron 的人话时间、部分错误/警告）仍可能保持中文。

### 5.7 菜单、多页面

`menus` 支持多个条目，每个菜单一个路径：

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

面板侧边栏会为你的插件生成一个分组（插件名 + 运行状态圆点 + ⚙ 管理按钮），组内列出所有菜单项；点击后 iframe 加载 `/p/<插件名>/<path>`。`section` 字段当前为扩展预留（侧边栏暂按插件分组），写 `tools` 即可。

### 5.8 日志与调试

- 插件的 stdout/stderr 全部落到 `<PANEL_HOME>/logs/plugins/<插件名>.log`（超过 20MB 在下次启动时轮转为 `.1`）。
- 面板内查看：侧边栏插件详情（⚙）→ 日志；或 `GET /api/plugins/{name}/log`。
  这个接口是**尾部定长读取**（最多 400 行 / 512KB），日志涨到 GB 级也不会把核心内存打爆。
- 核心日志：`GET /api/log`（最后 150 行），或命令行 `panel log -n 200`。
- **插件启动失败怎么定位**：核心会把插件日志最后 20 行拼进 502 的 `error` 字段（绝对路径会被裁成相对路径），
  形如 `插件启动超时（6s）：<日志尾部>`；同时核心日志里会有一条 `插件启动失败` 的 WARN。
- **独立调试**（不经过面板，直接跑你的插件）：

```bash
cd my-plugin
PLUGIN_PORT=19090 PANEL_HOME=/tmp/mp-dev ./bin/my-plugin
# 或 shell 插件：
PLUGIN_PORT=19090 bash bin/start.sh
curl http://127.0.0.1:19090/
```

### 5.9 打包与分发（三种方式）

**插件包格式**：`.tar.gz`，**顶层必须是唯一一个目录**，目录名必须等于 `manifest.yaml` 里的 `name`。

```bash
tar czf my-plugin.tar.gz my-plugin/     # my-plugin/manifest.yaml 必须存在
```

服务端会做的校验（`internal/api/store.go`）：

| 校验 | 不满足时 |
|---|---|
| 顶层目录名 == `manifest.name` | 拒绝（否则可冒名覆盖同名官方插件目录） |
| 只接受普通文件与目录 | 拒绝符号链接/设备文件（防穿透与特殊文件） |
| 单文件 ≤ 64MB、解压总量 ≤ 256MB | 拒绝 |
| 明文 `http://` 安装 | **必须**提供 SHA256；`https://` 可不提供但会在响应里带 warning |
| 解压先落临时目录再原子替换 | 失败自动回滚到旧版本，不会留下半个插件 |

分发方式：

1. **拷贝即安装**：把插件目录放进 `<PANEL_HOME>/plugins/<name>/`，重启面板时自动登记（启动日志里有 `自动登记插件（拷贝即安装）`）。
   目录若有 `manifest.yaml` 但校验不过，会被跳过并 WARN：`跳过无法识别的插件目录（缺少有效 manifest.yaml）`。
2. **URL 安装**：面板「插件」页粘贴 `.tar.gz` 地址（可填 SHA256）；对应 API `POST /api/store/install-url`。
3. **官方插件中心（内嵌）**：把源码放进仓库 `plugins/`，`./build.sh` 会编译 → gzip → 写入 `internal/embed/plugins/` 并编进核心。
   面板「插件」页通过 `GET /api/store` 列出内嵌插件目录（含 `installed_version`、`update_available`），
   一键安装/更新走 `POST /api/store/{name}/install`；更新时保留保活设置与安装时间，运行中的插件先停后启。
   Windows 目标下 `build.sh` 会产出 `bin/<name>.exe` 并把内嵌 manifest 的 `command` 改写成 `.exe`。

> 插件以面板同权限运行（通常是 root）。**只安装你信任的插件**。

### 5.10 常见坑清单

| 坑 | 说明 |
|---|---|
| 前端用了绝对路径 | iframe 内必须用相对路径（见 5.6） |
| 没监听 `$PLUGIN_PORT` | 核心等 6 秒端口未就绪就判启动失败，并杀掉进程 |
| 忽略 SIGTERM | 3 秒后强杀，可能丢未落盘数据（Windows 上直接终止，无优雅窗口） |
| `bind: 0.0.0.0` 且未加鉴权 | 端口直接暴露给网络——终端类插件务必保持 `127.0.0.1` |
| 端口写死 | 用 `$PLUGIN_PORT`；写死会和端口池里其它插件撞车 |
| manifest 缺 `name`/`command` | 插件不会被登记 |
| **`name` 与目录名不一致** | 直接拒绝加载（0.3.12 起的硬校验） |
| **Windows 上 `command` 少写 `.exe`** | 0.3.15 起核心有兜底，但正规做法是让打包脚本写好后缀 |
| **以为 `auth: none` 能免登录** | 免面板登录只对核心白名单（目前仅 `mcp-agent` 的 `/mcp`）生效，第三方插件声明了也不会放行 |
| **Windows 卸载报 `Access is denied`** | 0.3.15 前的 bug（进程未退出就删目录），升级即可；现会等进程真正退出并重试删除 |
| **Windows 上 stop/restart 慢 3 秒** | 0.3.15 前的 bug（空等 SIGTERM 优雅窗口），现在 Windows 直接终止进程 |
| WebSocket 被拒 | 终端类 WS 需校验 Origin；参考 `plugins/terminal`（还要求网关注入的 `X-Panel-Plugin`） |
| **复制目录时符号链接没被复制** | 这是安全收紧（0.3.16 起）：递归复制不跟随链接、FIFO/socket/设备文件也会跳过，接口会返回 `skipped` 计数并在界面上提示 |
| **https-front 自签证书被重签** | 仅当「没有 SAN / 24h 内到期 / 不可解析」时重签，重签前会把旧文件备份成 `cert.pem.bak-<时间戳>`；本机 IP 变化**不会**再触发重签 |
| **mcp-agent 配置页看不到令牌、密码栏是空的** | 令牌默认折叠（点「显示」才展开）；管理员密码以 AES-GCM 加密存为 `admin_password_enc`，页面上永远不回显明文 |
| **终端出现满屏 `WWWW...` 白字 / 滚动条消失** | `plugins/terminal/web/lib/xterm.css` 曾是 57 字节错误占位文件，0.5.1 已换成正确的 xterm 5.5.0 CSS，并补了可见滚动条样式 |
| **终端默认落在 `plugins/terminal` 目录** | systemd 服务常无 `HOME`；`defaultHome()` 现按 `os.UserHomeDir()` → `user.Current().HomeDir` → `/root` 兜底解析当前用户家目录，root 为 `/root` |
| **docker compose 探测拖过 6 秒冷启动窗口** | Python 版 `docker-compose` 的 `version` 约 3.8 秒；现先启动 HTTP 监听、再异步探测 compose 形态（探测完成前按 v2 处理），探测结果写插件日志 |

### 5.11 安全须知

- 面板与插件都以**面板进程的权限**（通常 root）运行，进程隔离 ≠ 安全沙箱：**安装任意插件 ≈ 交出 root**。
- 插件默认只监听 `127.0.0.1`，外部流量必须走面板网关（需登录）；不要把 `bind` 改成 `0.0.0.0` 图省事。
- **免面板登录是白名单机制**：只有 `noAuthPlugins`（`internal/api/server.go`）里列出的插件、
  且请求打到 `/p/<name>/mcp` 时，才跳过面板登录；此时插件**必须**自己校验 `Authorization: Bearer <token>`。
  第三方插件不要指望靠 `auth: none` 变成公开端点。
- **请求头是网关注入的**：`X-Panel-Plugin`、`X-Forwarded-Host`、`X-Forwarded-Proto` 由网关注入/覆盖，
  客户端自带的 `X-Forwarded-For` 会被剥离，插件拿到的来源是真实对端。反过来说：**只有经网关**才有这些头，
  如果有人绕过网关直连插件端口，这些头一律不可信。
- **核心 API 请求体上限 64 KiB**（`limitAPIBody`）：新增 `/api/*` 接口不要假设能收大包；需要上传文件请放在插件侧 `/p/*` 路由。
- **客户端 IP 与会话吊销**：需要来源 IP 时统一用 `s.clientIP(r)`，不要自己读 `X-Forwarded-For`；
  改密与强制全量下线必须用 `RevokeOtherSessionsIncludingAPI`，别误用放过 API 会话的 `RevokeOtherSessions`。
- 插件页面渲染用户可控内容（文件名、日志等）时必须转义，避免 XSS。
- 分发插件包时提供 SHA256，安装方校验后使用。

### 5.12 SDK 兼容性实测（v0.3.15）

v0.3.15 用一个**从零写的第三方插件**（独立 go module、零依赖、只依赖标准库）跑通了整套契约，
下面每条都是实测结论，不是设计意图：

| 验证项 | 结果 |
|---|---|
| 编译独立插件并在 `plugins/<name>/bin/` 落盘 | ✅ `go build` 零依赖通过 |
| 启动时自动登记（拷贝即安装） | ✅ 日志 `自动登记插件（拷贝即安装） plugin=sdkdemo version=1.0.0` |
| `name` 与目录名不一致时被拒绝 | ✅ `跳过无法识别的插件目录`，且不出现在 `/api/plugins` |
| 菜单注入（`menus[].title/icon/path/section`） | ✅ `/api/plugins` 返回完整菜单对象，侧边栏可见 |
| 未登录访问 `/p/<name>/` | ✅ 401 JSON（面板登录校验生效） |
| 登录后访问插件页面 | ✅ 200 `text/html`，冷启动约 0.5–1.0 秒 |
| 插件自定义 API | ✅ `/p/<name>/api/ping` 200，`path` 已被改写成 `/api/ping` |
| 注入头的正确性 | ✅ `x_panel_plugin=sdkdemo`、`x_forwarded=<面板 host>` |
| 五个环境变量 | ✅ `PLUGIN_PORT`/`PLUGIN_BIND`/`PLUGIN_NAME`/`PANEL_HOME`/`IOTAPANEL_VERSION` 全部正确 |
| 空闲退出（`IDLE_TIMEOUT=5s`） | ✅ 空闲 12 秒后 `running=false`；再访问自动冷启动（约 0.16 秒） |
| `stop` / `start` API | ✅ 均 200 |
| 插件日志接口 | ✅ 返回日志文本，含插件启动行 |
| 卸载 | ✅ 目录与数据库记录都被清除（Windows 上也能删干净，见 5.10） |

复现方式（不依赖任何测试框架）：

```bash
# 1. 按 5.2/5.4 建一个插件目录，编译出 bin/<name>
# 2. 放进 PANEL_HOME/plugins/<name>/
# 3. PANEL_HOME=/tmp/sdk LISTEN_ADDR=127.0.0.1:18799 ./bin/panel
# 4. 令牌初始化 → 登录 → 打开 http://127.0.0.1:18799/p/<name>/
```

---

## 6. 核心开发指南（改框架）

### 6.1 新增一个 API 端点（手把手）

以新增 `GET /api/hello` 为例：

1. **写 handler**（`internal/api/` 下，可加到任意文件）：

```go
// internal/api/hello.go
package api

import "net/http"

// handleHello 示例端点。
func (s *Server) handleHello(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"hello": "world"})
}
```

2. **注册路由**（`internal/api/server.go` 的 `Handler()` 里，加一行）：

```go
	mux.HandleFunc("GET /api/hello", s.auth(s.handleHello)) // 需要登录
	// 不需要登录的（如向导接口）就不包 s.auth
```

3. **前端调用**（`internal/embed/web/js/app.js`）：

```javascript
const data = await api('/api/hello'); // api() 是封装好的 fetch（带 cookie、报错处理）
```

4. 重新构建 + 验证：

```bash
./build.sh && PANEL_HOME=/tmp/mp-dev ./bin/panel
curl -b <cookie> http://127.0.0.1:8787/api/hello
```

### 6.2 新增一个设置项

1. 存取：`db` 的 `settings` 表，`s.db.GetSetting("my_key")` / `s.db.SetSetting("my_key", v)`。
2. 接口：在 `handleSettingsGet` 返回值里加字段；在 `handleSettingsPut` 解析并校验。
3. 前端：`renderSettings()` 加对应控件，PUT 时带上字段。

### 6.3 构建 / 打包 / CI

**`./build.sh`**（bash，Windows 用 Git Bash）

1. 清空 `internal/embed/plugins/`；
2. 遍历 `plugins/`（可用 `PLUGINS="hello mcp-agent"` 只编子集），`go build -trimpath -ldflags="-s -w"` → gzip → 只留 `.gz`；
3. **目标是 Windows 时自动补 `.exe`**：产出 `bin/<name>.exe`，并把内嵌 manifest 的 `command` 行改写成 `bin/<name>.exe`
   （不改写的话 Windows 上 exec 会报 `executable file not found`，插件页面固定 502）；
4. 编译核心 → `bin/panel`。

**官方插件名单唯一来源**：`scripts/plugins.sh` 的 `ALL_PLUGINS` 与 `plugin_list()`；`build.sh` 与 `package.sh` 都从它读取，不要在脚本里再抄一份。

**`./package.sh`**：按平台交叉编译并打包，版本号取自 `config.Version` 或 `--version`。

| 目标 | 内嵌插件 | 产物 |
|---|---|---|
| linux-amd64 / linux-arm64 | 10 个官方插件全含 | `dist/iotapanel-<v>-linux-<arch>.tar.gz` + `.sha256`，含 `install.sh` |
| darwin-amd64 / darwin-arm64 | 7 个（不含 firewall / database / docker） | 同上（无 `install.sh`） |
| windows-amd64 / windows-arm64 | 6 个（不含 `terminal` / firewall / database / docker） | 同上（无 `install.sh`） |

两个容易踩的点：

- 打包前会自检 `install.sh` / `build.sh` / `package.sh` 是否含 **CRLF**，含则直接中止。
  原因：`.gitattributes` 只约束 git 内部换行，管不到「工作区文件被原样 copy 进 tar」的情况；
  带 CRLF 的 `install.sh` 在 Linux 上会报 `set: pipefail: invalid option name`。
- 结尾「恢复本机平台产物」用 `go env GOOS/GOARCH` 判断，而不是 `uname`——否则在 Windows/macOS 开发机上
  会留下一个跑不起来的 Linux 二进制。

**CI**（`.github/workflows/build.yml`）：`./build.sh` → `go vet ./...` → `gofmt -l` 门禁 → `go test -race ./...`
→ 六目标交叉编译（linux/darwin/windows × amd64/arm64）。

**注意**：`internal/embed/plugins/` 是构建产物（gitignore），但目录里的 `.keep` 是**被跟踪的**——
没有它，干净 clone 后 `go build ./...` 会因为 `go:embed all:plugins` 找不到目录而直接失败。

### 6.4 测试

```bash
go test ./...                                  # 全量单元/集成测试
go test -count=1 ./internal/api ./internal/db  # 指定包
go test -race ./...                            # 并发/数据竞争检查（CI 会跑）
go test -tags e2e -count=1 -v ./internal/e2e/  # 端到端：真编译、真起进程、真走令牌
./scripts/e2e-plugins.sh                       # 官方插件冒烟（bash）
```

**可选的无头浏览器 UI 回归**：不在项目运行/构建依赖里，需要时可用 Playwright + Chromium headless shell
在隔离的临时 `PANEL_HOME` 上做真实 UI 回归（初始化、登录、主题、语言、10 个官方插件页、终端、移动端）。
开发机上已把浏览器放在 SSD `/mnt/usb/playwright-browsers`，通过 `PLAYWRIGHT_BROWSERS_PATH` 指向该目录即可，
不必把浏览器下载进仓库或写进 `package.json`。0.5.1 的一次回归为 52/52 通过。

现有测试覆盖（0.5.1.1）：

| 包 | 覆盖点 |
|---|---|
| `internal/auth` | 口令哈希新旧格式、令牌签发/校验/过期、JTI |
| `internal/db` | 用户/插件/会话 CRUD、`.bak` 回退、`.tmp` 清理、会话修剪、API 会话吊销 |
| `internal/api` | 初始化令牌流程、日志穿越、SSRF 校验、插件包解压防御、CSRF 同源、免登录白名单、受信反代客户端 IP、64 KiB 请求体上限、初始化进度内存兜底、安全策略保存错误、URL 安装事务/流式下载 |
| `internal/gateway` | 路径改写、XFF 剥离、502 脱敏、flush 间隔、编码路径（用真子进程假插件） |
| `internal/config` | 默认值、`.env` 优先、`PANEL_HOME` 二次定位、端口池校验、令牌幂等 |
| `internal/plugins` | 端口探测、日志轮转、端口分配、进程身份校验、manifest 校验、启动完成信号、卸载停止哨兵、ticker 等待 |
| `cmd/panel` | CLI 纯函数、`panel log -n`、帮助文本 |
| `plugins/*` | terminal 的 Origin/环境变量（不依赖宿主机 `TERM`）、resource-monitor 的归一化、mcp-agent 的令牌/超时/回环/工具注册表/版本一致性/配置损坏、https-front 的证书与脱敏/配置损坏、firewall 的回滚持久化/落盘警告、database 的 SQL 解析表驱动/模糊测试 |

### 6.5 发布流程（版本号 → 打包 → Release）

1. **升版本号**：`internal/config/config.go` 的 `Version`；同步 `README.md` / `README.en.md` 里的下载链接与
   `CHANGELOG.md` 顶部新增一节（写清「修复 / 变更 / 已知未做」）。
2. **自测**：`./build.sh && go vet ./... && go test ./... && go test -race ./... && go test -tags e2e ./internal/e2e/ && ./scripts/e2e-plugins.sh`。
3. **打包**：`./package.sh`（产物在 `dist/`，含 6 个 tar.gz + 6 个 `.sha256`，共 12 个文件）。
4. **打 tag + 推送**：

```bash
git add -A && git commit -m "fix(scope): ..."
git push origin main
git tag -a v0.5.1.1 -m "一句话说明本版重点"
git push origin v0.5.1.1
```

5. **发 Release**：把 `dist/` 下 12 个文件全部作为资产上传。
   GitHub **不允许同名资产重复上传**——如果要替换已经发布过的资产，必须先删旧资产再传（API：
   `DELETE /repos/{owner}/{repo}/releases/assets/{id}`，上传走 `uploads.github.com/.../assets?name=...`）。
6. 发布完**及时撤销**用过的 GitHub 令牌。

---

## 7. 常见问题 FAQ

**Q：面板起不来，提示端口占用？**
`LISTEN_ADDR` 被占用。换端口：`LISTEN_ADDR=127.0.0.1:8788 ./bin/panel`，或改 `.env`。

**Q：插件点了没反应 / 502？**
看插件日志 `logs/plugins/<name>.log`：最常见是入口路径错（`command` 相对插件目录）、没监听 `$PLUGIN_PORT`、或启动超时。

**Q：忘记管理员密码？**
用 `panel reset-password` 恢复：停服 → 生成强随机新密码写库并吊销全部会话 → 恢复原有服务状态 → 在终端打印新密码（面板原本未运行则不会启动）。不要手工删 `users` 数组，那会丢掉账户与插件配置。

**Q：日志无限变大？**
核心与插件日志超 20MB 会在启动时轮转（保留 `.1`）。长期运行的实例可自行加 cron 轮转。

**Q：怎么升级面板？**
下载新版安装包重复安装即可：只替换 `bin/panel`，`.env` / `panel.json` / 插件目录均保留。

**Q：`go test` 报 `pattern ./...: directory prefix . does not contain main module`？**
在仓库根目录（有 `go.mod`）执行；先跑 `./build.sh` 生成内嵌插件目录。

**Q：插件要对外提供 SMTP/Webhook 端口？**
把 manifest 的 `bind` 改为 `0.0.0.0`，插件自己监听对应端口；注意自行加鉴权，并知悉这会绕过面板网关。

**Q：改了核心代码但插件行为没变？**
官方插件在 `plugins/` 源码树，改完必须重跑 `./build.sh`（会重新编译并内嵌插件包），只 `go build` 核心不会带上新插件。

**Q：初始化向导要「初始化令牌」，去哪找？**

未初始化时它由核心自动生成，放在 `<PANEL_HOME>/etc/.env` 的 `PANEL_SETUP_TOKEN` 一行：

```bash
grep PANEL_SETUP_TOKEN /data/panel/etc/.env      # 换成你的安装目录
journalctl -u iotapanel -n 50 | grep setup_token # 或翻启动日志（只打印一次）
```

初始化完成后令牌立即作废；若面板数据被清空需要重新初始化，会重新生成新令牌。

**Q：HTTPS / MCP 客户端连不上，报 `net::ERR_CERT_AUTHORITY_INVALID`？**

这是 https-front 用「自签证书」时的必然结果：证书签发者（它自己）不在客户端的信任库里。三选一：

1. 把 `<PANEL_HOME>/etc/https-front/cert.pem` 导入客户端/系统的受信任根证书（0.3.15 起的证书带 SAN，
   覆盖本机 IP、主机名、localhost，导入后即可用 IP 访问）；
2. 换成真证书：`mode: cert` 指向 certbot 等签发的 `fullchain.pem`/`privkey.pem`，或用 `mode: acme` 配合域名；
3. 内网临时方案：面板改回 `LISTEN_ADDR=0.0.0.0:8787`，客户端用 `http://<IP>:8787/p/<插件>/mcp`（明文）。

**Q：Windows 上插件一直 502，日志里是 `executable file not found`？**

Windows 的 `exec` 只认 `.exe`。0.3.15 起核心会兜底尝试 `command + ".exe"`，但正规做法是：
内嵌打包时由 `./build.sh` 自动补后缀并改写 manifest；手工拷贝的插件请把 `command` 写成 `bin/xxx.exe`。

**Q：Windows 上卸载插件报 `Access is denied`？**

0.3.15 前的 bug：进程还没完全退出就删目录，Windows 锁文件导致失败。0.3.15 起会先轮询进程退出、
再带重试删除；旧版本升级即可。

**Q：Windows 上停止/重启插件要等 3 秒？**

0.3.15 前的 bug：Windows 没有可捕获的 SIGTERM，旧代码仍空等 3 秒优雅窗口。现在 Windows 直接终止进程。

**Q：设置了「空闲退出」但插件一直不退？**

先确认设置页的值（`/api/settings` 的 `idle_timeout_minutes`）优先于 `.env`；`keepalive: true` 的插件永远不退。
0.3.15 修了两个相关问题：从 0 改成非 0 时存量插件会补建计时器；计时器武装时扣除已空闲时间，
不会再出现「5 分钟设置拖成 10 分钟」。
0.5.1 进一步保护在途请求（WebSocket / SSE / 长任务）不被空闲退出误杀，认领的保活插件进程死亡可被检测。

---

## 8. 官方插件中心与内嵌插件更新

官方插件不是运行时从网络下载的，而是**构建期内嵌**进核心二进制：`plugins/<name>/` 源码 → `./build.sh` 编译并 gzip → `internal/embed/plugins/<name>/` → `go:embed` 进 `bin/panel`。

### 8.1 构建期：插件如何被内嵌

- `build.sh` 默认编译 `scripts/plugins.sh` 中 `ALL_PLUGINS` 的全部 10 个官方插件；可用 `PLUGINS="hello mcp-agent"` 只编子集（Windows 目标由 `package.sh` 显式传入）。
- 每个插件执行 `go build -trimpath -ldflags="-s -w"` → `gzip -9`，只保留 `.gz` 与 `manifest.yaml`；Windows 目标会把 manifest 的 `command` 改写为 `bin/<name>.exe`。
- `scripts/plugins.sh` 的 `plugin_list()` 按平台裁剪（`build.sh` 与 `package.sh` 共用）：
  - Linux：10 个全含；
  - macOS：7 个（不含 `firewall` / `database` / `docker`）；
  - Windows：6 个（再排除 `terminal`）。
- 新增官方插件时：
  1. 在 `plugins/<name>/` 放 `manifest.yaml`、源码和 `web/`（如有）；
  2. 把插件名加入 `scripts/plugins.sh` 的 `ALL_PLUGINS` 和 `plugin_list()` 中对应平台列表（不要在 `build.sh` / `package.sh` 里再抄一份）；
  3. `./build.sh` 后确认 `internal/embed/plugins/<name>/` 下生成了 `.gz` 和 manifest；
  4. `./package.sh` 确认各平台包内插件集正确；
  5. 更新 `README.md`、`README.en.md`、本文件附录与 `CHANGELOG.md`。
- `internal/embed/plugins/.keep` 是被 Git 跟踪的占位文件，保证干净 clone 上 `go:embed all:plugins` 有内容；清理内嵌目录时要重建它。

### 8.2 运行时：官方插件中心 API

- `GET /api/store`：列出内嵌官方插件目录；每项包含 `installed_version` 与 `update_available`（内嵌版本高于已安装版本时为 true）。初始化向导阶段也可用。
- `POST /api/store/{name}/install`：从内嵌目录一键安装/更新；更新时保留保活设置与安装时间，运行中的插件先停后启。
- `POST /api/store/install-url`：从 URL 安装外部 `.tar.gz`（可选 SHA256）；解包到临时目录、校验、原子替换，失败回滚。
- 相关代码：`internal/api/store.go`（URL 安装）、`internal/api/handlers.go`（内嵌安装/更新）、`internal/plugins/install.go`（目录项与版本字段）。
- 修改内嵌插件版本后，用户无需手工替换文件：插件页会显示可更新版本，点击更新即可。
- 不要手改 `internal/embed/plugins/`（构建产物，gitignore）；需要改插件时改 `plugins/<name>/` 源码后重新 `./build.sh`。

---

## 9. 贡献与 PR 流程

### 9.1 分支与审核规则

- `main` 受仓库规则集 `test` 保护：禁止删除、禁止强推、要求 PR。
- PR 合并需要 **1 个 approval**，并需要 **code owner review**；`.github/CODEOWNERS` 把 `*` 指向 `@plainfate`，因此 PR 需要维护者批准。
- 维护者 `plainfate` 拥有规则集 bypass，可直接推 `main`；其他有写权限的协作者和外部贡献者必须走 PR。
- 允许的合并方式：merge / squash / rebase；新 push 会使旧 approval 失效。
- 完整贡献指南见 [CONTRIBUTING.md](CONTRIBUTING.md)，英文版见 [CONTRIBUTING.en.md](CONTRIBUTING.en.md)。

### 9.2 推荐流程

1. 从 `main` 拉分支：`git switch -c fix/xxx`。
2. 修改代码/文档，保持改动聚焦。
3. 本地验证：
   ```bash
   gofmt -l .            # 应无输出
   go vet ./...
   go test ./...
   ./build.sh
   ```
   可选：`go test -tags e2e ./internal/e2e/`、`./scripts/e2e-plugins.sh`、Playwright UI 回归。
4. 提交：`git add -A && git commit -m "fix(scope): ..."`。
5. 推送分支并开 PR；写清改了什么、为什么、怎么验证、影响平台。
6. 等待维护者 review；按意见修改并重新跑测试。
7. 合并后删除临时分支（`git push origin --delete <branch>`）。

### 9.3 约定

- 许可证：Apache-2.0；提交即表示同意以该许可证发布。
- 不要提交密钥、令牌、`dist/`、`bin/`、`internal/embed/plugins/` 构建产物（`.keep` 除外）。
- 安全漏洞不要开公开 issue；使用 GitHub 仓库的 **Security → Report a vulnerability** 私下报告（界面不可用时直接联系维护者）。
- 用户可见的改动请同步 `CHANGELOG.md`；文档改动请同步中文/英文版本。
- 官方插件名单只改 `scripts/plugins.sh`（`ALL_PLUGINS` / `plugin_list()`），不要在 `build.sh` / `package.sh` 里再维护第二份。

---

## 10. MCP Agent 开发

`plugins/mcp-agent` 是一个常驻（`keepalive: true`）的 MCP 服务器插件，让 AI 客户端通过 MCP Streamable HTTP 读取/控制面板。

### 10.1 协议与端点

- 入口：`POST /p/mcp-agent/mcp`，经面板网关转发到插件的 `POST /mcp`。
- 协议：JSON-RPC 2.0 over HTTP；当前 `protocolVersion` 为 `2024-11-05`。
- 鉴权：`Authorization: Bearer <token>`；令牌保存在 `<PANEL_HOME>/etc/mcp-agent/token`（`0600`，首次启动生成，只在插件配置页显示，不写日志）。
- 插件 manifest 声明 `auth: none`：`/mcp` 绕过面板登录，只靠 Bearer 令牌；核心 `noAuthPlugins` 白名单目前只放行 `mcp-agent`。
- 配置页与 `GET/POST /api/config` 额外要求本机回环（`requireLoopback`），因为它们会回显令牌/凭据。
- `/mcp` 只接受 POST；`GET /mcp` 不会被配置页路由吞掉（配置页用 `GET /{$}` 精确匹配）。

### 10.2 工具与配置

`tools/list` 当前返回 6 个工具：

| 工具 | 作用 | 开关/备注 |
|---|---|---|
| `get_status` | 面板总体状态：管理员、插件数、运行中插件、监听配置 | 只读；`enable_read` |
| `list_plugins` | 列出已安装插件（名称/标题/版本/是否运行） | 只读；`enable_read` |
| `get_logs` | 读取核心日志末尾（`lines`，默认 80） | 只读；`enable_read` |
| `get_metrics` | CPU 负载、内存、磁盘、进程数 | 只读；`enable_read` |
| `plugin_action` | 启停/重启/保活：`action=start / stop / restart / keepalive` | 写；`enable_write`；需要 `admin_password` |
| `run_command` | 执行 shell 命令 | 默认关闭；`allow_shell: true` 才开放，高危 |

- 配置文件：`<PANEL_HOME>/etc/mcp-agent/config.yaml`。字段：`panel_addr`、`admin_user`、`admin_password`（首次保存后迁移为 `admin_password_enc`，AES-256-GCM，密钥来自 `JWT_SECRET`）、`enable_read`、`enable_write`、`allow_shell`。
- 写操作通过面板 API 登录，使用 **API 会话**，不会踢掉管理员网页会话；只读工具默认开启。
- 令牌/密码不要写进日志或提交到仓库；插件日志只记录令牌文件路径，不打印令牌值。

### 10.3 开发与测试

- 代码：`plugins/mcp-agent/main.go`、`config.go`、`panel_client.go`、`proc.go`、`tools.go`；测试按主题拆在 `*_test.go`（令牌校验、`tools/list`、回环限制、超时、进程树、配置加密、工具注册表等）。
- 单元测试：
  ```bash
  go test ./plugins/mcp-agent
  ```
- 手动自检（先启动插件并从配置页复制令牌）：
  ```bash
  curl -X POST http://127.0.0.1:8787/p/mcp-agent/mcp \
    -H "Authorization: Bearer <token>" \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
  ```
  应返回 6 个工具。
- 新增工具：在 `tools.go` 的 `mcpTools` 注册表加一项（名称/描述/inputSchema/权限/实现），`toolDefs()` 与 `callTool()` 会自动同步；写操作要明确配置开关与鉴权；补单测。`serverInfo.version` 必须与 `manifest.yaml` 的 `version` 一致（有测试守护）。
- 安全：`auth: none` 只应由自带强鉴权的插件声明；第三方插件声明 `auth: none` 不会自动进入核心白名单。公网部署必须 HTTPS。

---

## 11. 性能与资源基线

### 11.1 参考值

README 中的参考值（linux/arm64，Go 1.26 实测；不同平台、Go 版本与插件集会有差异）：

| 指标 | 参考值 | 说明 |
|---|---|---|
| 核心空闲常驻内存 | ~8MB | 仅核心进程，插件未启动 |
| 核心二进制 | ~18MB | 含内嵌前端与官方插件包 |
| 插件首次冷启动 | ~1–2s | 首次点击菜单/请求插件；受插件与主机影响 |
| 空闲退出 | 默认 5 分钟 | `IDLE_TIMEOUT` 可调；保活插件不退出 |

### 11.2 如何测量

- 核心 RSS：`ps -o pid,rss,cmd -p $(pgrep -x panel)`（RSS 单位 KB），或读 `/proc/$(pgrep -x panel)/status` 的 `VmRSS`。
- 二进制大小：`ls -lh bin/panel`。
- 冷启动：在已登录浏览器中打开插件菜单，或用带登录会话的请求访问 `/p/<插件>/`；首次请求包含拉起时间，第二次为已就绪时间。需要脚本化时，可用浏览器 Performance 面板或带 cookie 的 `curl` 计时；未登录请求不会拉起插件。
- 插件 RSS：`ps -o pid,rss,cmd -p $(pgrep -f 'plugins/.*/bin/')`，或从 `<PANEL_HOME>/etc/port-map.json` 取 PID 后测量。
- 空闲退出：设 `IDLE_TIMEOUT=10s`，请求插件后等待 >10s，确认插件进程消失；保活插件不会退出。
- 记录平台/架构、Go 版本、启用的插件、是否首次请求、是否缓存/磁盘状态；多次取中位数。
- 当前仓库没有内置 Go benchmark / pprof 端点；如需 CPU/内存剖析，可在开发分支临时加 `net/http/pprof` 或对核心/插件写 benchmark，再单独提交 PR。

---

## 12. 关于 AI 辅助开发（重要声明）

本项目在开发过程中**使用了 AI 编程助手协助**，并已在维护者审核下合并。具体范围与边界如下：

**AI 参与了什么**

- 代码审查与安全审计：对认证、CSRF、网关、插件安装、文件管理、终端等模块做逐条排查与修复建议；
- 缺陷修复与重构：例如插件冷启动去全局锁、安装/写盘原子化、自签证书补 SAN、跨平台 `.exe` 与进程管理差异；
- 测试补齐：单元测试、`gateway`/`config`/`cli` 从零补测，以及带 `e2e` 构建标签的端到端测试；
- 文档撰写：README、本开发文档、CHANGELOG、插件 SDK 说明与实测记录。

**没有委托给 AI 的部分**

- 最终的合并决定、版本发布与线上部署；
- 任何需要凭据的操作（GitHub 令牌、服务器密码）由维护者本人授权与掌控。

**使用者需要知道的**

1. **AI 写的代码同样可能有错。** 本项目不因为「有测试」就宣称无缺陷；请你自行审查、按需加固，
   尤其在生产环境部署前做一次独立的安全评估。
2. **提交历史里能看到痕迹。** 相关提交有明确的中文说明；发现问题欢迎开 issue。
3. **许可证不受影响。** 项目仍为 Apache-2.0，AI 辅助不改变任何授权条款（见 [LICENSE](LICENSE)）。

> 我们认为：把「用了 AI」写在明面上，比让人误以为这是一个纯人工逐行打磨的项目更诚实。
> 如果你对某处实现有疑问，欢迎直接来问「这段为什么这么写」——文档里每处关键取舍都写了理由。

---

## 附录：官方插件清单

下面是官方插件的现成参考实现，适合作为写新插件的模板。

| 插件 | 语言 | 亮点（值得抄的部分） |
|---|---|---|
| `hello` | Go | 最小插件骨架；`//go:embed` 前端；优雅退出 |
| `file-manager` | Go | 文件浏览/上传/下载/编辑；`FM_ROOT` 限制根目录；符号链接解析；相对路径 AJAX 范例 |
| `resource-monitor` | Go | 后台采集 + 原子快照（不再每请求 sleep）；按平台拆分采集实现 |
| `terminal` | Go | WebSocket + PTY 网页终端；Origin + 网关注入头校验；子进程环境变量白名单 |
| `terminal` 前端 | — | xterm 5.5.0 CSS（勿用占位文件）；`scrollback: 10000`、可见滚动条、A-/A+ 字号；systemd 无 `HOME` 时家目录兜底到当前用户（root `/root`） |
| `https-front` | Go | TLS 反代；自签（带 SAN）/已有证书/ACME 三种模式；证书热加载 |
| `mcp-agent` | Go | MCP Streamable HTTP；Bearer 令牌；命令超时与进程树回收；只读端点回环校验 |
| `cron` | Go | 管理系统 crontab：行尾标记区分面板/手工条目、人话时间描述与下次运行时间、立即运行一次 |
| `firewall` | Go | 四套后端（ufw/nft/iptables/firewalld）同一抽象；只用独立表/链、从不碰别人的规则；「预演 → 应用 → 30 秒不确认就自动回滚」；删放行 SSH 的规则要显式确认 |
| `database` | Go | 凭据 AES-GCM 加密落盘（读不到 `JWT_SECRET` 就拒绝保存）；只读 / 写 / 破坏性三级授权；恢复前自动先备份现网数据 |
| `docker` | Go | 只用 docker CLI + `--format '{{json .}}'`（不引 SDK）；删容器要手打名字；长任务后台执行 + 进度查询；compose 新旧命令启动时自动探测 |

> `docker` 的 compose 形态探测在 HTTP 监听后异步进行：Python 版 `docker-compose version` 可能耗时数秒，
> 同步探测会拖过面板 6 秒冷启动就绪窗口；探测完成前暂按 `docker compose`（v2）处理，完成后写日志确定结果。

### 各插件的外部依赖

官方插件都**不引重量级第三方库**，但有若干个依赖系统里的可执行文件。部署前对照这张表：

| 插件 | 依赖的系统命令 | 缺了会怎样 |
|---|---|---|
| `hello` | 无 | — |
| `file-manager` | 无 | — |
| `resource-monitor` | 无（各平台走各自的采集实现） | 非 Linux 平台显示「当前平台不支持」 |
| `terminal` | 无（用 creack/pty） | Windows 没有 PTY，页面提示改用 SSH |
| `https-front` | `openssl`（仅「自签证书」模式需要） | 没有就只能选「使用已有证书」 |
| `mcp-agent` | 无 | — |
| `cron` | `crontab` | 页面明确说明「没装 cron」与怎么装，不白屏 |
| `firewall` | `ufw` / `nft` / `iptables` / `firewall-cmd` 里至少一个；持久化时还要 `netfilter-persistent` | 一个都没有：降级为只读，只列本机监听端口；没有持久化工具：面板拒绝改 `/etc`，并告诉你可以怎么做 |
| `database` | `mysql`（或 `mariadb`）客户端、`mysqldump` | 提示装 `default-mysql-client`；没有客户端连不上任何库 |
| `docker` | `docker` CLI；compose 功能还需要 `docker compose`（v2 插件）或 `docker-compose`（v1 独立程序） | 提示「未安装或当前用户无 docker 权限」；两种 compose 会在启动时探测，日志里会写明选了哪个 |

> 发布包只把 `firewall` / `database` / `docker` 放进 **linux 行**：三者都能三平台编译，
> 但它们管的都是 Linux 才有的东西（iptables/nft、mysql 客户端、docker），
> Windows/macOS 上装了只会显示「当前平台不支持」——见 `docs/M3-design.md` §1.1。

> 防火墙未确认变更的回滚快照会持久化落盘，插件在 30 秒确认窗口内重启或崩溃后仍可自动回滚。
