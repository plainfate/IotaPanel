# 更新日志

本文件记录 IotaPanel 的版本变更。格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号通常遵循 `主版本.次版本.修订号`；紧急补丁使用第四位（如 `0.5.1.1`）。

## [0.5.1.1] - 2027-01-02

### 修复（Fixed）

- **插件安装/更新**：URL 安装改为流式落盘并边下边校验 SHA256；文件替换与数据库登记失败会回滚旧版本；安装日志中的 URL 会去掉查询串和用户信息。
- **并发与重启**：内嵌插件安装等待冷启动完成改用启动信号，不再持锁轮询；面板重启先刷新响应再异步重启，移除固定 500ms 等待。
- **构建脚本**：`build.sh` / `package.sh` 共用 `scripts/plugins.sh` 单一插件清单；`package.sh` 读不到版本号时直接报错，不再静默使用旧版本。
- **初始化/登录/设置**：初始化进度落库失败时使用内存进度兜底；密码哈希升级、最后登录时间、单会话踢人、退出吊销、安全策略保存等失败不再静默；安全策略保存失败会返回错误。
- **配置与令牌**：HTTPS 网关、MCP Agent 配置损坏时不再静默当默认值；MCP 访问令牌随机源失败时拒绝启动。
- **安装/卸载与回滚**：安装回滚失败如实报告；卸载能区分“插件未在运行”和真实停止失败；防火墙回滚记录落盘失败会在接口返回警告。
- **等待逻辑**：端口就绪、进程退出、ACME 续期、CLI 重启等等待改用 ticker/超时控制，移除生产代码中的固定 `time.Sleep`。
- **数据库**：主文件损坏且改名留存失败时，警告如实说明。

### 变更（Changed）

- **MCP Agent**：工具定义、权限和实现合并到 `tools.go` 单一注册表；`serverInfo.version` 与 manifest 统一为 `0.1.1`，并加一致性测试。
- **数据库 SQL 解析**：`firstStatement` 拆成引号/行注释/块注释扫描小函数；新增表驱动与模糊测试，锁定原有行为。
- **前端共享脚本**：新增 `panel-shared.js`（`esc` / `api` / `pageToast`），插件页与核心主界面复用；`panel-plugin-ui.js` 只负责复制与浮动提示；界面、文字、交互不变。
- **长文件拆分**：核心 `handlers.go` / `server.go` / `manager.go`，以及 https-front、firewall、docker、file-manager、mcp-agent、database、cron、resource-monitor 按职责拆成小文件；docker、mcp-agent、database、firewall 的大测试按主题拆分。
- **版本**：面板版本升至 `0.5.1.1`；官方插件版本保持不变（本次为内部重构，插件中心不会提示插件更新）。

### 测试（Tests）

- 新增初始化进度兜底、HTTPS 网关配置损坏、MCP 配置损坏、MCP 工具注册表/版本一致性、SQL 解析表驱动/模糊测试等测试。
- 完整 `go test ./...`、`go test -tags e2e ./internal/e2e/`、`scripts/e2e-plugins.sh`、关键包 `go test -race` 均通过。

### 已知未做

- 官方插件版本号未递增；已安装用户通过插件中心不会看到插件更新，本次随面板核心一起更新的内嵌插件需要重新安装或等待后续插件版本递增。
- 本轮未跑 Playwright 无头浏览器 UI 回归（使用完整测试、端到端测试、插件冒烟和关键包 race 覆盖）。

### 文档与仓库

- 移除仓库内的 `promo.html` 及 README/DEVELOPMENT 中的引用；宣传页只保留在 PanelBlog。
- 移除 README 中已失效的社区插件仓库/插件列表入口，并注明当前官方插件位置。
- 添加 `.github/CODEOWNERS`，PR 合并到 `main` 需维护者审核。
- 同步补全 `README.en.md` 的安装/打包、日常使用、HTTPS、对比、项目结构、路线图与 MCP Agent 教程；更新 `package.sh` 版本示例和 README 打包表。
- 补全 `DEVELOPMENT.md`：新增官方插件中心与内嵌更新、贡献与 PR 流程、MCP Agent 开发、性能与资源基线章节；修正打包/发布数字与 Go 版本说明。
- 新增 `CONTRIBUTING.md` / `CONTRIBUTING.en.md` 与 `DEVELOPMENT.en.md`；同步 `README.md` / `README.en.md` 的文档链接。
- 本轮同步更新 `README.md` / `README.en.md` 的当前版本、下载链接与 0.5.1.1 更新说明；`DEVELOPMENT.md` / `DEVELOPMENT.en.md` 补充共享前端脚本、插件清单单一来源、MCP 工具注册表、拆分后的文件结构与测试命令；`CONTRIBUTING.md` / `CONTRIBUTING.en.md` 补充并发测试与插件清单说明。

## [0.5.1] - 2027-01-01

### 新增（Added）

- **主题系统升级**：新增第 5 套主题「黑白简约」（`mono`，纯灰度），并为全部 5 套主题提供浅色 / 深色（`data-mode=light/dark`）变体；设置页可选主题与外观模式。
- **共享主题文件**：新增 `internal/embed/web/css/panel-theme.css` 与 `internal/embed/web/js/panel-theme.js`，核心面板与**全部 10 个官方插件页**统一使用同一套主题 token（此前只有 4 个插件跟随），主题切换后 iframe 即时跟随。
- **官方插件中心**：面板「插件」页新增官方插件中心，可一键安装内嵌官方插件；已安装插件显示已安装版本与可更新版本，支持一键更新（保留保活设置与安装时间，运行中的插件先停后启）。后端 `GET /api/store` 增加 `installed_version` 与 `update_available` 字段。
- **新命令 `panel reset-password`**：忘记密码时停服 → 生成强随机新密码 → 写库并吊销全部会话 → 恢复服务 → 在终端打印新密码；面板未运行时不会顺手启动。

### 变更（Changed）

- **UI 统一**：核心面板与插件页统一字号、间距、圆角、按钮与卡片；补齐移动端响应式适配。
- **官方插件版本递增**：10 个官方插件 manifest 版本统一 +1（0.1.0 → 0.1.1，hello 0.2.0 → 0.2.1），已安装用户可在官方插件中心看到并一键更新到带新主题的版本。
- **无障碍与登录/初始化页**：改进键盘可达性、对话框语义与 toast `aria-live`；修复登录/初始化页表单 POST、`noscript`、失败出口与 `autocomplete`。

### 修复（Fixed）

- **受信反代 IP 识别**：`PANEL_TRUST_PROXY=1` 时按真实客户端 IP 识别（登录锁定 / 会话记录 / 访问日志不再退化成共享桶），直连模式仍忽略代理头防伪造。
- **核心 API 请求体上限**：`/api/*` 请求体限制为 64 KiB（超限 413）；插件网关 `/p/*` 不受此限，大文件上传由插件自行限制。
- **API 会话吊销**：改密与「下线全部会话」同时吊销 API 会话（MCP Agent 等）；`GET /api/account/sessions` 增加 `api` 标记。登录互踢语义保持不变。
- **插件运行时**：预留插件端口避免并发冷启动撞端口；在途请求（WebSocket / SSE / 长任务）不再被空闲退出误杀；认领的保活插件进程死亡可被检测；`SetIdle` 能重设 / 关闭既有计时器；非 systemd 重启等待旧进程退出。
- **防火墙回滚**：未确认变更的快照持久化，插件重启 / 崩溃后仍能自动回滚。
- **测试与 CLI**：`plugins/terminal` 的环境变量测试不再依赖宿主机 `TERM`；修复若干 CLI 问题。

### 后续优化（本轮补充，仍属 0.5.1）

#### 新增（Added）

- **官方插件中英文双语（全部 10 个）**：新增共享脚本 `internal/embed/web/js/panel-plugin-i18n.js`（插件页字典 `window.PLUGIN_I18N` + `data-i18n*` 属性 + `MPI18N.t()`，语言取面板设置的 `localStorage('mp-lang')`，父页面通过 `postMessage` / 同源 `storage` 事件同步）与 `internal/embed/web/js/panel-plugin-ui.js`（`MPUI.toast` / `MPUI.copyText`，统一点击复制与轻提示）。terminal / cron / docker / database / firewall / file-manager / resource-monitor / mcp-agent / https-front / hello 全部接入；设置页增加语言提示「插件页会跟随这里的语言切换中英文」。后端返回的动态文本（如 cron 的人话时间、部分错误/警告）仍可能保持中文。
- **插件 manifest 英文元信息**：manifest 支持 `title_en` / `description_en` / `menus[].title_en`；核心 API（`/api/plugins`、`/api/store`）返回英文标题与描述，侧边栏、插件中心、抽屉与初始化向导按界面语言选择显示。10 个官方插件均已补齐英文标题/描述与英文菜单名。
- **插件人性化交互**：代码块/命令预览点击复制并 toast 反馈；加载中/处理中禁用按钮与状态提示、失败可重试；移动端触控与窄屏布局；终端新增 A-/A+ 字号调整；mcp-agent 令牌可点击展开/复制；database 新增「复制 SQL」「复制结果」；firewall 新增「复制全部命令」；resource-monitor 图表悬停/触控数值提示。
- **关于页信息**：新增 GitHub 仓库地址 `https://github.com/plainfate/IotaPanel`、中文「觉得好用的话给我点一个 star」及英文翻译、`By PlainFate`。
- **主题质感**：新增 `--shadow-sm` / `--shadow-lg`，适度加大 `--radius-sm` / `--radius` / `--radius-lg`（10 / 14 / 18px），卡片与商城卡片增加过渡与悬停层次，设置卡片与关于卡片增加边框过渡，页面留白略增。

#### 变更（Changed）

- **终端滚动与显示**：`scrollback` 从 5000 提升到 10000，并增加可见的滚动条样式。

#### 修复（Fixed）

- **终端 `xterm.css`**：`plugins/terminal/web/lib/xterm.css` 原为 57 字节错误占位文件，导致字符测量元素 `WWWW...` 暴露（满屏白字）且滚动条消失；已替换为正确的 xterm 5.5.0 CSS。
- **终端默认目录**：systemd 无 `HOME` 环境变量时原本落到插件目录（`plugins/terminal`），现解析到当前用户家目录（root 为 `/root`）。
- **docker compose 冷启动**：compose 形态探测改为「先监听 HTTP、再异步探测」，避免 Python 版 `docker-compose` 的 `version`（本机实测约 3.8 秒）拖过面板 6 秒冷启动窗口导致插件启动失败。

> 无头 UI 回归：使用 Playwright + Chromium headless shell（浏览器安装在 SSD `/mnt/usb/playwright-browsers`），在临时 `PANEL_HOME` 上跑真实初始化 / 登录 / 主题 / 语言 / 10 插件页 / 终端 / 移动端回归，52/52 通过；Playwright 仅用于可选开发回归，不是项目运行依赖。

## [0.5.0] - 2026-12-06

### M3 首个插件：`cron`（定时任务）

- 新增 `plugins/cron`：查看 / 新建 / 编辑 / 启用停用 / 删除 / 立即运行一次 / 查看执行记录，全部围绕系统 crontab。
- **不会动别人的任务**：面板写入的条目带行尾标记 `# iota:<id>`；没有标记的手工条目（手工编辑、其它工具添加）只读展示，保存时原样保留。
- **停用 = 整行注释**，随时可恢复；每次写入前把旧内容备份到 `logs/cron-backups/`（保留最近 20 份）。
- **说人话**：时间用「每 5 分钟 / 工作日 06:30 / 每月 1 日 00:00」展示，并算出下次运行时间；新建时可选常用频率，边填边校验。
- 写操作记审计（`logs/audit.jsonl`），格式与 M3 设计稿一致。
- 系统没有 cron 时页面明确说明原因与安装方法，而不是报错白屏。
- 界面配色与面板一致：把面板的四套莫奈色板搬进插件页并按 `mp-theme` 选中（iframe 读不到父页面变量，
  原先用深色兜底导致整页发黑）。
- 已在 174（arm64 + 真实 crontab）实测：新增 / 列表 / 停用 / 删除 / 立即运行、审计与备份全部正常，测试后 crontab 已还原。

### M3 三个系统类插件：`firewall` / `database` / `docker`

- 新增 `plugins/firewall`（防火墙）：自动探测 `ufw` / `nft` / `iptables` / `firewalld` 并只操作其中一套，
  用自己的独立表（`inet iotapanel`）或独立链（`IOTAPANEL` / `IOTAPANEL_OUT`），**从不 flush 别人的规则**。
  危险操作走「预演 → 应用 → 30 秒内不确认就自动回滚」；删掉正在放行 SSH 端口的规则必须显式确认；
  持久化只交给系统自己的工具（`netfilter-persistent` 等），面板不替你改写 `/etc` 下的规则文件。
- 新增 `plugins/database`（数据库，MySQL/MariaDB）：连接管理（密码用与 mcp-agent 同源的 AES-GCM 加密落盘，
  读不到 `JWT_SECRET` 就拒绝保存而不是退回明文）、库/表浏览、查询（默认只读；写模式要显式切换，
  DELETE/DROP 这类破坏性语句还要输入目标库名）、备份与恢复（恢复前自动先备份一份现网数据）。
- 新增 `plugins/docker`（Docker 管理器）：容器 / 镜像 / 卷 / 网络 / compose 项目的查看与启停，
  删除容器必须手打容器名，**不提供一键 `system prune`**；长任务（拉镜像、compose up/down）后台执行并可查进度。
- 真机验证（174，arm64）：
  - `docker`：拉 `hello-world`、建临时容器、启动/看日志/按名字删除；对正在跑的业务容器发删除请求被正确拦住。
  - `firewall`：在 nft 后端新增放行规则 → 确认保持 → 手动回滚 → 超时自动回滚，系统原有规则与 SSH 连接全程未受影响。
  - `database`：连真实 MariaDB 10.11，跑通连接测试 / 库表浏览 / 只读查询 / 只读模式拦截 / 写模式库名确认 / 备份 / 恢复。
- 真机暴露并修掉的四处问题（本地单测都没覆盖到）：
  - `firewall` iptables 后端：机器上同时挂着 `iptables-legacy` 与 nft 时，`iptables -S <链>` 对**不存在的链**
    回的是 `incompatible` 而不是 `No chain/...`，旧实现当成致命错误，一条链就让整个插件（连只读列表）都用不了。
  - `firewall` nft 后端：`nft -a` 的链声明行是 `chain input { # handle 1`，旧解析把这整串当链名，
    导致删除命令拼成 `nft delete rule ... 'input { # handle 1' handle 3`，删规则 100% 语法错误。
  - `docker`：硬编码 `docker compose`，在只有 Python 版 `docker-compose` 的老发行版（如 174）上整套 compose 功能不可用；
    改为启动时探测，两种命令都能用，确认弹窗里也显示真正会执行的那条命令。
  - `database`：`mysqldump` 被塞了 MySQL 专有的 `--connect-timeout`，MariaDB 的 mysqldump 不认，
    备份直接失败（`unknown variable 'connect-timeout=5'`）；连接超时改为只加给 `mysql` 客户端。
- 打包：`build.sh` 与 `package.sh` 的 `PLUGINS` 收入这三个插件，**只进 `linux-*` 行**
  （三者都能三平台编译，但管的都是 Linux 才有的东西，Windows/macOS 上装了只会显示「当前平台不支持」）。
- `plugins/*/logs/` 加入 `.gitignore`：插件在 `PANEL_HOME` 没配好时会把审计日志写进自己的包目录，那是运行时产物。

### 文档

- 新增 `docs/M3-design.md`：0.4.0 四个插件（cron / firewall / database / docker）的详细设计，含 API 表、界面线框、锁死防护与真机验证计划。

## [0.3.16] - 2026-11-30

### 安全（独立批判审查后的修复）

- **P0：`GET /p/mcp-agent/mcp` 免登录泄露 Bearer 令牌**。0.3.15 为了兼容「用 GET 开 SSE 流」的客户端
  把免登录范围放开到 GET/DELETE，而该插件的配置页用 `GET /` 通配注册、页面里带着令牌——
  结果任何人一次未授权的 GET 就能读走令牌，再用它调用所有 MCP 工具（`allow_shell` 打开时等于远程命令执行）。
  修复：网关恢复「仅 POST 免登录」；插件配置页改为精确匹配 `GET /{$}`，`/mcp` 只接受 POST；
  补回归测试（未授权 GET 必须是 401，且响应体不得包含页面内容）。
- **P0：mcp-agent 明文保存面板管理员密码**。改为用 `PANEL_HOME/etc/.env` 的 `JWT_SECRET` 派生密钥做 AES-GCM 加密落盘，
  旧版明文配置会被自动迁移；读不到密钥时拒绝保存而不是退回明文。
- **P1：Windows 认领残留插件进程不校验身份**。`ownsPlugin` 在 Windows 上原本只判断「PID 存活」，
  核心重启认领 `port-map.json` 时若 PID 被复用，会把流量代理给无关进程。现在调用
  `kernel32!QueryFullProcessImageNameW` 校验映像路径确实位于插件目录内，取不到路径则拒绝认领。
- **P1：`/api/setup/status` 曾对匿名请求放行**（为修「进度条卡死」而开的例外），会泄露插件安装进度与错误串。
  现在 `status` 重新要求向导通行证；新增公开只读 `/api/setup/progress`，只回 `complete`/`failed` 两个布尔值，
  初始化结果同时落库，建号后通行证失效也不会让进度条卡死。
- **P1：明文 + 全网卡监听时增加一次显式风险确认**。默认配置就是这种状态，启动日志里的 WARN 太容易被忽略；
  现在首次打开主界面/登录页会先看到确认页（写明「同网段可嗅探密码、会话与初始化令牌」），
  确认一次后写库不再打扰；只监听回环、或配置了 `PANEL_TRUST_PROXY` 的场景不会触发。
- file-manager 递归复制不再跟随符号链接；破坏性操作执行前用真实路径二次校验是否仍在 `FM_ROOT` 内（Linux 侧用 `O_NOFOLLOW`）。
- https-front 自签证书重签前先备份旧证书；重签条件收窄为「完全没有 SAN / 即将过期」，本机 IP 变化不再触发重签。
- db 写盘在 `rename` 后对父目录 `fsync`（Unix），补齐「原子写盘」的最后一环。

### 修复

- **Windows 上卸载插件失败（`Access is denied`）**：`Uninstall` 原先发完终止信号就立刻删目录，
  而 Windows 在进程完全退出前会锁住 `.exe`，导致「数据库记录删了、目录还在」。
  现在先轮询进程真正退出（最多 5 秒），再带重试删除。
- **空闲退出可能拖成 2 倍窗口**：空闲计时器按完整 `IDLE_TIMEOUT` 起跳，到点才发现刚有访问又顺延一轮，
  最坏情况下「5 分钟空闲退出」变成 10 分钟，与设置页承诺不一致。现在武装计时器时扣除已空闲的时间。
- **Windows 上 stop/restart 固定多等 3 秒**：Windows 没有可捕获的 `SIGTERM`，旧代码仍空等优雅窗口后
  才 `Kill`。现在 Windows 直接终止进程，停止操作即时返回。

### 文档

- `DEVELOPMENT.md` 按 v0.3.15 实际行为重写：初始化令牌流程、三平台差异与实测矩阵、插件 SDK 契约
  （manifest 校验规则、环境变量白名单、`command` 直接 exec 的含义）、打包分发校验规则、发布流程；
  并新增「插件 SDK 兼容性实测」与 **「关于 AI 辅助开发」声明**两节。
- `README.md` / `README.en.md` 增加 AI 辅助开发声明。

## [0.3.15] - 2026-11-29

修两个「客户端连不上 MCP」的实症。

### 修复

- **自签证书现在带 SAN**：`selfsigned` 模式生成的证书会把本机所有在用地址、回环地址、主机名与配置里填的域名写进 `subjectAltName`；若检测到旧版生成的无 SAN 证书，会自动重签。
  此前证书只有 `CN=IotaPanel HTTPS`，而 Chromium / Node / .NET 等客户端早已不回退到 CN 校验，即使把证书导入系统信任库也会报 `net::ERR_CERT_AUTHORITY_INVALID`。MCP 客户端（Cherry Studio 等）因此完全连不上，错误信息也只有一句证书错误，看不出根因。
- **MCP 端点放开 GET / DELETE**：`/p/<插件>/mcp` 的免面板登录范围按 MCP Streamable HTTP 的实际用法放开为 POST（消息）、GET（SSE 流）、DELETE（结束会话），仍然要求插件自己的 Bearer 令牌。
  0.3.14 只放行 POST，客户端若用 GET 开流会拿到 401「未登录」。

## [0.3.14] - 2026-11-29

这一版以「安全加固 + 三平台可用 + 体验修补」为主，没有新增功能模块。

> 版本号说明：本版接续 **Go 实现线**（v0.3.11 之后）。仓库里另有 0.3.12 / 0.3.13 两个标签与 0.4.x 一组版本，属于并行的 Rust 重写实验线，与本版不是同一条代码线，因此没有沿用它们的编号。

### 安全

- **首次初始化需要一次性令牌**：面板未建号时自动生成 `PANEL_SETUP_TOKEN`（写入 `etc/.env`，启动日志只打印一次且**不写日志文件**）。
  向导页必须先校验令牌才可建号，初始化完成后令牌立即作废。堵住「任何能连上端口的人在管理员打开浏览器之前抢先建号夺权」。
  令牌校验本身带失败锁定（按来源 IP）。
- **`.env` 不再污染进程环境**：改为只读入内存映射；插件子进程只拿到白名单环境变量，
  `JWT_SECRET` 不再出现在任何一个插件的 `os.Environ()` 里（内置终端里敲 `env` 也看不到）。
- **插件日志接口防路径穿越**：插件名走白名单校验 + 数据库存在性校验，改为尾部定长读取（400 行 / 512KB）。
- **远程安装插件**：拒绝内网/保留地址（拨号级校验，防 DNS rebinding）、重定向限 3 次、明文 http 必须带 SHA256、
  包内顶层目录名必须与 manifest 的 `name` 一致、先解到临时目录再原子替换（失败回滚）。
  解压只接受普通文件（拒绝符号链接），并改为流式落盘，不再把整包读进内存。
- **登录限流补全 IP 维度**：此前的「IP 总量」计数只在单账号触发锁定时才累加，随机用户名喷洒可完全绕过；
  现在两条失败分支都无条件计数，并保留「IP|用户名」精确桶。
- **CSRF 纵深防御**：保留 Origin 同源校验，并在 Origin 缺失时用 `Sec-Fetch-Site` 兜底。
- **免面板登录的插件端点收紧**：仅白名单插件（`mcp-agent`）、仅 `POST /p/<name>/mcp` 免登录，
  第三方插件声明 `auth: none` 不再自动获得免登录能力。
- **网关与 HTTPS 前端不再回显内部错误**：对外只给「固定文案 + 诊断编号」，细节只进日志。
  网关同时剥离客户端伪造的 `X-Forwarded-For`，`Path`/`RawPath` 成对改写。
- **终端插件**要求网关注入的 `X-Panel-Plugin` 头 + Origin 校验，且子进程环境变量走白名单。

### 修复

- **配置目录重定向失效**：`.env` 里的 `PANEL_HOME` 指向新目录时，后续配置项仍从旧目录读取（重读分支是死代码），已改为两阶段读取。
- **插件冷启动期间全站阻塞**：`Manager.Start` 原本持全局锁跨越 manifest 解析、端口探测与 `fork/exec`，
  现在锁只保护内存表，磁盘与进程操作全部移到锁外；并发冷启动仍只拉起一次（等待同一结果）。
- **空闲退出策略改不生效**：把空闲时间从 0 改成 N 分钟时，已在运行的插件不会被装上计时器，只能重启核心；
  现在改设置会为存量插件补建计时器，`Idle` 也用原子量保存（消除数据竞争）。
- **数据竞争**：设置页修改的空闲时间/监听地址不再直接写共享 `Config`；mcp-agent 的面板 cookie 缓存加锁并单飞重登。
- **内嵌插件安装仍是「先删后装」**：中途失败会把可用版本清空，已改为解到临时目录 + 备份 + 原子替换 + 失败回滚。
  同时只给 manifest 声明的入口文件加执行位。
- **保存数据库存在「主文件消失」窗口**：先写 `.tmp` 并 `fsync`，再备份旧文件，最后 `rename`；
  损坏的主文件会另存为 `.panel.json.corrupt`，不再被下一次保存覆盖。
- **退出路径不干净**：先关 HTTP 入口、再并行停插件（原来串行，每个最多 3 秒）、最后显式落盘数据库
  （`os.Exit` 不会执行 `defer`，之前「改完设置就重启」可能丢设置）。
- **端口映射静默失败**：`port-map.json` 解析/写盘错误不再被吞；损坏文件另存 `.corrupt`；
  核心重启认领残留进程时新增「进程镜像是否真属于该插件」校验，并把认领时间回填为原始启动时间。
- **日志读取**：核心日志与插件日志统一走尾部定长读取，不再整文件读入内存。
- **Windows 进程存活判断**：`processAlive` 原本恒为 true，导致每次停止都要空等 3 秒且可能对已退出的 PID 发信号；
  改用 `GetExitCodeProcess`，并用进程创建时间做 PID 复用防护。
- **`panel stop/restart` 误杀同名进程**：除进程名外再核对 `/proc/<pid>/exe` 与自身二进制是否同一文件。
- **mcp-agent**：`get_logs` 改尾部定长读取；命令超时改为杀整个进程树（unix 进程组 / Windows `taskkill /T`）；
  对外错误串裁掉安装目录绝对路径；配置页与 `/api/config` 只允许本机回环访问；令牌不再明文进日志。
- **https-front**：`cert` 模式证书支持热加载（按 `mtime+size` 指纹，续期后无需重启），加载失败回退上次成功证书；
  ACME 模式在「剩余天数 < 30 且缓存未更新」时给出续期疑似失败警告；证书相关错误串不再带绝对路径。

### 新增

- `CHANGELOG.md`（本文件）、`README.en.md`（英文说明）。
- `internal/e2e/e2e_test.go`：带 `e2e` 构建标签的端到端测试（起真进程、走令牌初始化、逐插件验证页面可达）。
- `scripts/e2e-plugins.sh`：Linux/macOS/Git Bash 可用的冒烟脚本。
- 单元测试：`internal/gateway`、`internal/config`、`cmd/panel` 从零补测；
  `plugins/https-front`、`plugins/mcp-agent` 补安全回归测试。

### 变更

- **三平台打包口径统一**：`package.sh` 的 Windows 包不再是「只有 hello」——除 `terminal`（Windows 无 PTY）外，
  其余五个插件均可编入；`darwin` 包纳入 `terminal`。
  `package.sh` 结尾「恢复本机平台产物」改用 `go env GOOS/GOARCH`，在此之前 Windows/macOS 开发机上会被恢复成 Linux 二进制。
- `install.sh` 支持 `--sha256`；单文件下载会尝试同目录 `.sha256`，取不到时明确告警；
  安装完成提示中给出初始化令牌的取法。
- `.gitignore` 覆盖根目录构建产物；`internal/embed/plugins/` 保留 `.keep`，
  干净 clone 后 `go build ./...` 不再因 `go:embed` 目录缺失而失败。
- 界面：补齐中英双语的缺漏文案（抽屉、表头、向导首步等）；运行时长改为「N 天 N 小时 / N 分 N 秒」；
  插件详情支持 Esc 关闭；打开插件页前先确保进程就绪，失败时直接在遮罩上给出原因；
  用户名改为页面内行内编辑（不再用 `prompt()`）；列表显示「已接管」标记。

### 已知未做

- 运行 `go test -race` 需要 C 编译器（cgo），CI 上会跑；本机开发环境无 gcc 时请依赖 CI。
- `Config`/`plugins.Manager` 中若干重复小工具（`writeJSON`、`envOr`、`mimeType`）仍各插件各一份：
  插件刻意保持可独立分发，不引 `internal/*` 依赖，因此没有合并。
- 数据库仍是单文件 JSON + 原子写盘（无 flock、无并发多进程保护），单管理员单进程场景下够用。
- `panel start/stop/restart/status/log` 这套 CLI 只在 Linux/macOS 可用（依赖 `pgrep` / `nohup` / `systemctl` / `/proc`）；
  Windows 上请直接运行 `bin\panel.exe`（无服务管理能力）。

## [0.3.11] - 2026-08-25

- 修复：密码在其他地方被修改后，登录页不再无限跳转（`loggedIn` 会回查数据库的吊销状态）。

## 更早的版本

见仓库提交历史。
