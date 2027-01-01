# M3 设计稿：官方插件生态（0.4.0）

> 状态：**待评审**（评审通过后再动代码）
> 目标版本：0.4.0（与 0.3.16 的安全修复一起，择期发布）
> 范围：`cron`（定时任务）、`database`（数据库）、`firewall`（防火墙）、`docker`（Docker 管理器）
> 平台：**Linux-only**，Windows/macOS 上插件正常加载但页面明确显示「当前平台不支持」并给出替代方案

> 📌 **0.5.1 前端约定更新**：上面「待评审 / 目标版本」为 0.4.0 设计时的历史状态，四个插件已在 0.5.0 落地；
> 当前主题、双语与 UI 实现以本节 §1.5 及 [CHANGELOG.md](../CHANGELOG.md) 的 `[0.5.1]` 条目为准。

---

## 0. 一句话结论

四件都是「独立插件进程 + manifest 菜单 + 面板网关」的常规延伸，**不需要改核心架构**；
真正需要设计的是三件事：**危险操作的确认与回滚**、**审计日志的统一格式**、**系统能力缺失时的降级表达**。

预估工作量（含测试与文档）：`cron` 1 天、`firewall` 2 天、`database` 2–3 天、`docker` 1.5–2 天、核心审计页 0.5 天。

---

## 1. 通用约定（四件共用，先定死）

### 1.1 权限模型（已定：只读优先 + 二次确认 + 审计）

| 操作级别 | 表现 | 举例 |
|---|---|---|
| **只读** | 直接返回，不确认 | 列出 crontab 条目、`SELECT`、查看防火墙规则、`docker ps` |
| **写（可逆）** | 弹确认框 + 显示将执行的命令/影响，确认后执行 | 新增一条 crontab、启停容器、新增放行规则 |
| **破坏性** | 二次确认 + **要求输入目标名**（防手滑）+ 审计 | 删除 crontab 行、`DROP`/`DELETE`、删除容器、清理镜像 |
| **锁死风险** | 见 1.4 的自动回滚机制 | 改防火墙默认策略 |

### 1.2 审计日志（已定：独立 JSONL + 核心统一查看）

- 文件：`<PANEL_HOME>/logs/audit.jsonl`，一行一个 JSON 对象，**只追加**（`O_APPEND|O_CREATE`，行 ≤ 4KB 保证不会交错）。
- 写入方：各插件自己写（插件保持不依赖 `internal/*`，这份 20 行的写日志代码在四个插件里各有一份，可接受）。
- 读取方：核心设置页新增「审计日志」标签页（见 §6）。

字段（所有插件必须一致）：

```json
{
  "ts": "2026-11-30T21:59:00+08:00",
  "plugin": "firewall",
  "action": "rule.add",
  "level": "write",            // read | write | destructive
  "target": "allow 192.168.31.0/24 -> 22/tcp",
  "result": "ok",              // ok | failed | rolledback
  "detail": "backend=nftables, table=inet filter",
  "actor": "panel-user",        // 目前只有一个管理员；留给将来多用户
  "ip": "192.168.31.26"         // 面板侧记录的请求来源（网关注入 X-Forwarded-*，trustProxy 时可信）
}
```

- **禁止**写入任何凭据、密码、连接串、SQL 原文中的敏感值（只记 `db.query` + 语句前 80 字 + 是否被拦截）。
- 默认保留 30 天：核心读取时按 `ts` 过滤，超过 30 天的行由核心的日切任务忽略（不删文件，避免和插件抢写）。

### 1.3 平台能力探测（每个插件启动时做一次）

| 能力 | 探测方式 | 缺失时 |
|---|---|---|
| crontab | `command -v crontab` + `crontab -l` 是否可执行 | 页面提示「系统未安装 cron，可 `apt install cron`」，只读能力也关 |
| MySQL | `command -v mysql` / `systemctl list-unit-files mysql*` | 提供「安装」按钮（`apt-get install -y mariadb-server`），失败把 apt 输出尾部给用户 |
| 防火墙后端 | 依次探测 `ufw` → `nft` → `iptables` → `firewall-cmd` | 页面提示「未检测到受支持的防火墙」，只读展示 `ss -ltn` |
| Docker | `docker version --format '{{.Server.Version}}'` | 页面提示「未安装或当前用户无 docker 权限」 |

> 探测结果缓存 30 秒（系统里装东西后不必重启插件）。

### 1.4 「锁死风险」的统一机制：预演 + 30 秒自动回滚（firewall 用，docker 的 compose 重建也复用）

1. 用户提交变更 → 插件**先备份当前状态**（防火墙导出规则集、compose 保存 `docker compose config`）；
2. 应用变更 → 立即返回 `{rollback_id, expires_at}`；
3. 页面弹倒计时条：「**30 秒内点『保持生效』，否则自动恢复**」；
4. 超时未确认 → 自动回滚并写审计 `result=rolledback`；
5. 确认接口幂等，重复提交只生效一次。

### 1.5 前端约定

- 每个插件自带一份 CSS/JS（已定），但**必须**用面板同一套 CSS 变量（颜色 `--bg/--panel/--border/--text/--muted/--accent/--ok/--warn/--danger`，
  以及字号/间距/圆角 token `--fs-*`/`--space-*`/`--radius*`），保证换主题与深浅模式时颜色、字号、间距、圆角一致。
- **主题必须跟着面板走（0.5.1 起全部 10 个官方插件页统一遵守）**：插件页面在 iframe 里，读不到父页面的 CSS 变量，
  但同源可共享核心提供的文件。正确做法是在页面 `<head>` 直接引用共享主题文件，不再各插件复制色板：

  ```html
  <link rel="stylesheet" href="/css/panel-theme.css">
  <script src="/js/panel-theme.js"></script>
  ```

  - `internal/embed/web/css/panel-theme.css` 定义 **5 套主题 × 浅/深两种外观模式**：
    `sage`（鼠尾草绿）、`ocean`（睡莲蓝）、`rose`（玫瑰园）、`lilac`（丁香紫）、`mono`（黑白简约，纯灰度），
    属性写在 `<html>` 上：`data-theme` 与 `data-mode=light|dark`。
  - `internal/embed/web/js/panel-theme.js` 读取 `localStorage` 的 `mp-theme` / `mp-mode`，并监听 `storage` 事件与父页面
    `postMessage`（`type: 'mp-theme'`），核心设置页切换主题或外观模式后 iframe 即时跟随。
  - **禁止**在插件页写死配色或深色兜底值（应始终使用共享 token）。
  > 这条是踩坑记：cron 第一版用了 `#0f1115` 兜底，结果在浅色面板里像换了个主题，被用户投诉；
  > 0.5.1 的共享 `panel-theme.css/js` 彻底消除了各页色板不一致的问题。
- 所有 AJAX 用相对路径（`api/...`），与现有插件一致。
- **中英文双语（0.5.1 起全部 10 个官方插件页统一遵守）**：
  - 在 `<head>` 定义 `window.PLUGIN_I18N = { 'zh-CN': {...}, 'en': {...} }`，然后引入共享脚本
    `<script src="/js/panel-plugin-i18n.js"></script>`（对应实现 `internal/embed/web/js/panel-plugin-i18n.js`）。
  - 静态文本加 `data-i18n` / `data-i18n-ph` / `data-i18n-title` / `data-i18n-aria`；动态文本用
    `MPI18N.t('key', vars)`，并监听 `document` 的 `mpi18n:change` 事件重绘；字典缺项回退 `zh-CN`。
  - **语言同步**：语言来自面板设置写入的 `localStorage('mp-lang')`（`zh-CN` / `en`）；父页面
    `js/app.js` 在切换语言与打开 iframe 时通过同源 `postMessage({ type: 'mp-lang', lang })` 同步，
    插件脚本同时监听 `storage` 事件，保证同源标签页/iframe 一致。
  - **边界**：后端返回的动态文案（如 cron 的人话时间、部分错误/警告）仍可能保持中文，字典只覆盖前端文案。
  - **插件名/菜单名的英文**：manifest 支持 `title_en` / `description_en` / `menus[].title_en`；
    核心 `/api/plugins` 与 `/api/store` 会返回英文字段，侧边栏、插件中心、抽屉与初始化向导按界面语言选择显示。
- **共享 UI 脚本**：引入 `<script src="/js/panel-plugin-ui.js"></script>`
  （`internal/embed/web/js/panel-plugin-ui.js`），提供 `MPUI.toast(msg, kind)` 与
  `MPUI.copyText(value)`，并让 `[data-copy]`、`code`、`.cmd`、`pre` 支持点击复制 + 中英文 toast 反馈；
  代码块/命令预览不再出现「看起来像按钮却点了没反应」的控件。加载中/处理中应禁用并提示、失败可重试，
  同时兼顾移动端触控与窄屏布局。
- 表格/表单/确认弹窗/倒计时条各自实现，但交互统一：确认弹窗必须显示「将执行什么」，倒计时条必须有「保持生效」主按钮。
- UI 基线以共享主题 token 为准（默认 sage 浅色：白色卡片 + 暖米底色 + 鼠尾草绿主色 + 圆角 12px + 轻阴影），
  并满足移动端响应式与无障碍要求（键盘可达、对话框语义、toast `aria-live`）。
  > 0.5.1 后续优化把 `--radius-sm` / `--radius` / `--radius-lg` 调到 10 / 14 / 18px，并新增 `--shadow-sm` / `--shadow-lg`；
  > 具体数值以 `css/panel-theme.css` 为准。
- **0.5.1 官方插件中心**：面板「插件」页通过 `GET /api/store` 展示内嵌官方插件目录（`installed_version` / `update_available`），
  一键安装/更新走 `POST /api/store/{name}/install`（保留保活设置与安装时间，运行中先停后启）；
  `plugins/firewall` 的未确认变更回滚快照持久化，插件重启/崩溃后仍可自动回滚。

### 1.6 测试约定

- 每个插件至少：纯函数单测（解析、校验、命令生成）+ handler 级测试（httptest + 假数据源）。
- **命令生成必须与执行分离**：`planXxx()` 返回 `[]string` 命令参数，`runXxx()` 执行；单测只测 `planXxx`，这是「双确认 + 命令预览」能被测试覆盖的前提。
- 每个插件加一个 `scripts/e2e-<name>.sh` 冒烟（可以在临时容器/临时目录里跑，不碰真系统）。
- 真机验证顺序：本地隔离（假源/临时命名空间）→ 174 小范围 → 全量。

---

## 2. 插件一：`cron`（定时任务）—— 样板插件

### 2.1 目标 / 非目标

- 目标：查看与管理系统 crontab（`root` 用户与 `/etc/cron.d/*`），支持新增/编辑/删除/启停单条、手动执行一次、查看最近执行结果。
- 非目标：不实现「面板自己的调度器」（已定用系统 crontab）；不替代 systemd timer；不做 cron 语法 IDE。

### 2.2 数据来源与写入策略

| 来源 | 读写 | 说明 |
|---|---|---|
| `crontab -l`（root） | 读写 | 通过 `crontab -` 整体替换（**必须保留非本插件管理的行**） |
| `/etc/cron.d/*` | 只读（v1） | 只展示，改动引导用户去编辑文件（避免与包管理器冲突） |
| `/var/log/syslog` 或 `journalctl -u cron` | 只读 | 「最近执行结果」只做 grep 展示，不承诺完整 |

写入策略：**整份读 → 在内存里按行编辑 → 语法校验 → 写临时文件 → `crontab <file>` → 回读比对**；
失败则把原内容写回。每行附带稳定 ID（`# iota:<uuid>` 注释行，见下）。

### 2.3 条目模型

crontab 原生没有 ID，本插件用**行尾注释**标记自己管理的条目：

```
*/5 * * * * /usr/local/bin/backup.sh >> /var/log/backup.log 2>&1  # iota:9f3c1a2b
```

- 有 `# iota:<id>` 的行 = 面板管理的条目（可编辑/删除/启停）；
- 没有标记的行 = 「外部条目」，只读展示，删除时必须额外确认（并提示「这是手工添加的条目」）。
- 「启停」= 把该行注释掉（`# iota-disabled:<id> ...`），而不是删除。

### 2.4 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `api/entries` | 列出条目：`[{id, schedule, command, comment, managed, enabled, source}]` |
| POST | `api/entries` | 新增：`{schedule, command, comment}` → 校验语法后写入 |
| PUT | `api/entries/{id}` | 修改 `{schedule?, command?, enabled?}` |
| DELETE | `api/entries/{id}` | 删除（`managed=false` 需带 `?force=1`） |
| POST | `api/entries/{id}/run` | 立即执行一次（只允许 `managed=true`，命令原样交给 `/bin/sh -c`，**带 30 秒超时 + 输出截断**） |
| GET | `api/logs?tail=100` | 最近执行记录（grep cron 日志，只读） |
| GET | `api/health` | 平台能力：`{supported:true, cron_version:"..."}` |

校验：`schedule` 用 5 段 cron 表达式解析器（自写约 80 行，支持 `* / , -` 与 5 个字段）；`command` 长度 ≤ 1024、禁止换行（防注入多行）。

### 2.5 界面线框

```
┌ 定时任务 ─────────────────────────────────────────────────────────────┐
│ 系统 cron 可用 · 当前共 7 条（面板管理 4 / 外部 3）        [刷新] [新增]│
├───────────────────────────────────────────────────────────────────────┤
│ ☑ 启  每 5 分钟   */5 * * * *   /usr/local/bin/backup.sh     [运行][编辑]│
│ ☑ 启  每天 03:00  0 3 * * *     /opt/x/clean.sh              [运行][编辑]│
│ ☐ 停  每小时      @hourly       /opt/y/poll.sh（已停用）      [启用][编辑]│
│ ── 外部条目（手工添加，只读）─────────────────────────────────────────  │
│ ·     每周一      0 4 * * 1     /usr/bin/apt-get update       [查看]     │
├───────────────────────────────────────────────────────────────────────┤
│ 最近执行：11-30 03:00 backup.sh 成功 · 11-30 03:00 clean.sh 失败(exit 2)│
└───────────────────────────────────────────────────────────────────────┘
```

新增弹窗：常用预设（每 N 分钟 / 每小时 / 每天 HH:MM / 每周几 / 每月几日）+ 「自定义表达式」，下方**实时回显人话**（`*/5 * * * *` → 「每 5 分钟」）与「将写入的行」。

### 2.6 风险

| 风险 | 缓解 |
|---|---|
| 覆盖用户手工条目 | 整份读改写 + 保留未知行 + 写入后回读比对 + 变更前备份到 `logs/cron-backup-<ts>.txt` |
| 命令注入 | 命令作为单条 crontab 行的内容已天然支持 shell；风险在**面板用户本身**——因此命令由管理员输入，审计记录完整命令 |
| 时区/环境差异 | 页面显式提示 cron 使用系统时区与最小 PATH；`run` 功能用 `/bin/sh -lc` 保证与 cron 环境接近 |
| 长期跑飞 | 「运行一次」有 30 秒超时；不做常驻 |

---

## 3. 插件二：`database`（数据库，MySQL/MariaDB 先行）

### 3.1 目标 / 非目标

- 目标：安装/启停 MariaDB 或 MySQL、管理连接、浏览库表、执行 SQL（只读默认）、导出备份与恢复。
- 非目标：不做集群/主从、不做慢查询分析、不做用户权限矩阵（v2 再说）。

### 3.2 安装与启停（已定：连安装一起做）

| 动作 | 实现 | 风险控制 |
|---|---|---|
| 检测 | `command -v mysql` + `systemctl list-unit-files 'mysql*' 'mariadb*'` | — |
| 安装 | `apt-get install -y mariadb-server`（只允许这两个包名，硬编码白名单） | 显示将执行的命令；输出落审计；失败回传 apt 尾部 |
| 启停 | `systemctl start/stop/enable/disable <unit>`（unit 从检测结果取，不接受任意字符串） | 破坏性级别（停机影响业务）→ 二次确认 |
| 状态 | `systemctl is-active` + 版本 + 数据目录 + 端口监听 | 只读 |

> 安装/启停要做成「**可配置开关**」：默认开启，但页面首次进入时明确提示「本插件会调用 apt 与 systemctl」，
> 用户可关掉（只留连接与查询）。

### 3.3 连接管理

- 多条连接，字段：`name, host, port, user, password, database, charset`。
- **密码用与 mcp-agent 相同的方式加密**：`key = SHA256("database-plugin-v1" + JWT_SECRET)`，AES-256-GCM，
  存 `<PANEL_HOME>/etc/database/config.yaml` 的 `password_enc`；读不到 `JWT_SECRET` 时**拒绝保存**。
- 页面永不回显密码（只显示 `password_set: true`）。
- 连接测试：`SELECT 1`，超时 5 秒。

### 3.4 查询与浏览

| 功能 | 实现 | 安全边界 |
|---|---|---|
| 库/表浏览 | `SHOW DATABASES` / `SHOW TABLES` / `SHOW COLUMNS` | 只读连接也允许 |
| 数据预览 | `SELECT * FROM <db>.<table> LIMIT 100` | 表名做标识符校验（`^[A-Za-z0-9_$]+$`），不拼接用户原串 |
| 执行 SQL | 单条语句（分号切分但只执行第一条，明确提示） | **默认只读模式**：语句首关键字白名单（SELECT/SHOW/DESC/EXPLAIN）；写模式需在页面显式切换，且每次执行二次确认 |
| 危险语句 | `DROP/TRUNCATE/DELETE/UPDATE/ALTER` | 写模式 + 输入库名确认 + 审计 `level=destructive` |
| 备份 | `mysqldump --single-transaction --routines --triggers` 输出到 `<PANEL_HOME>/backups/<db>-<ts>.sql.gz` | 只允许写到固定目录；大小上限 2GB；完成后给下载链接（走面板登录） |
| 恢复 | `mysql < file` | 破坏性，必须输入库名确认；恢复前自动做一次备份 |

> 不引 MySQL 驱动（避免给插件加 `go-sql-driver/mysql` 依赖并增加攻击面）——**统一走 `mysql` CLI**，
> 用 `--batch --raw --skip-column-names` 解析结果。代价是必须依赖客户端存在（安装步骤会顺带装 `default-mysql-client`）。

### 3.5 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `api/env` | `{installed, version, unit, running, port, datadir}` |
| POST | `api/env/install` | 安装（白名单包名），流式进度或轮询 `api/env/jobs/{id}` |
| POST | `api/env/{start\|stop\|restart}` | 启停 |
| GET/POST/PUT/DELETE | `api/connections[/{id}]` | 连接 CRUD（密码加密） |
| POST | `api/connections/{id}/test` | `SELECT 1` |
| GET | `api/schema?conn=&db=` | 库/表/列 |
| POST | `api/query` | `{conn, sql, mode:"read"\|"write", confirm?}` |
| POST | `api/backup` | `{conn, db}` → `{job_id}` |
| GET | `api/backups` / `api/backups/{file}` | 列表 / 下载 |
| POST | `api/restore` | `{conn, db, file, confirm_db}` |

### 3.6 界面线框

```
┌ 数据库 ───────────────────────────────────────────────────────────────┐
│ 环境：MariaDB 10.11 已安装 · 运行中 · 3306                      [重启]│
│ 连接：[本地 root ▾] [新建连接]                       [只读模式 ☑]      │
├──────────────┬────────────────────────────────────────────────────────┤
│ 库            │ 表 / 数据预览                                          │
│ ▸ information…│ ┌ users ──────────────────────────────────────────────┐│
│ ▾ app_db      │ │ id | name  | email            | created_at          ││
│   · users     │ │ 1  | alice | a@example.com    | 2026-11-01 …        ││
│   · orders    │ └─────────────────────────────────────────────────────┘│
│ ▸ logs        │ SQL： ┌───────────────────────────────────────────────┐│
│               │       │ SELECT * FROM users LIMIT 10                  ││
│               │       └───────────────────────────────────────────────┘│
│               │ [执行] [解释] [备份此库]      结果 42 行 · 12ms         │
└──────────────┴────────────────────────────────────────────────────────┘
```

---

## 4. 插件三：`firewall`（防火墙）

### 4.1 目标 / 非目标

- 目标：自动探测后端（ufw / nftables / iptables / firewalld）并**只操作其中一套**；管理「端口放行/拒绝、来源 IP 限制」；规则持久化；**30 秒自动回滚**。
- 非目标：不做 NAT/端口转发（v2）、不做应用层识别、不做多后端同时管理。

### 4.2 后端适配层

统一抽象（每个后端一个 `backend_<name>.go`）：

```go
type Rule struct {
    ID       string // 稳定标识（按 spec 哈希）
    Action   string // allow | deny
    Proto    string // tcp | udp | any
    Port     string // "22" | "1000:2000" | ""
    Source   string // "" = 任意 | IP/CIDR
    Comment  string
    Managed  bool   // 是否本插件创建
}
type Backend interface {
    Name() string
    List(ctx) ([]Rule, error)
    PlanAdd(Rule) ([]string, error)   // 只生成命令，不执行（供预览与单测）
    PlanDelete(id string) ([]string, error)
    Apply(ctx, cmds [][]string) error
    Snapshot(ctx) ([]byte, error)     // 备份当前规则集
    Restore(ctx, []byte) error
    Persist(ctx) error                // 写持久化
    DefaultPolicy(ctx) (in, out string, err error)
    SetDefaultPolicy(ctx, in, out string) error
}
```

| 后端 | 命令 | 持久化 |
|---|---|---|
| ufw | `ufw allow/delete allow/status numbered` | ufw 自带 |
| nftables | `nft list ruleset` / `nft add rule …`（**只操作 `inet iotapanel` 表**，绝不碰别人的表） | `netfilter-persistent save` 或 `nft list ruleset > /etc/nftables.conf` |
| iptables | `iptables -S` / `-I INPUT`（**只操作 `IOTAPANEL` 自定义链**，跳转挂到 INPUT 首部一次） | `netfilter-persistent save` |
| firewalld | `firewall-cmd --list-all/--add-port` | firewalld 自带 |

> 关键设计：**nftables/iptables 都用自己的表/链**，这样「面板的规则」与「系统里既有的规则」互不覆盖，
> 也就能做到「删掉面板的规则 = 精确还原」，而不是把整套规则集重写一遍。

### 4.3 锁死防护（三层）

1. **命令预览**：任何写操作先 `Plan*` 返回命令列表，页面展开显示「将执行」；
2. **30 秒自动回滚**：应用前 `Snapshot()`，应用后启动 30 秒定时器（插件内 goroutine），未收到确认就 `Restore()`；
3. **当前 IP 保护**：如果检测到「将要删除的规则正是允许当前管理 IP 的规则」，直接拒绝并提示（可 `force` 覆盖，需输入 `force`）。

### 4.4 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `api/status` | `{backend:"nftables", default_in:"drop", default_out:"accept", rules_count, ssh_port_protected}` |
| GET | `api/rules` | 规则列表（含 `managed`、命中计数） |
| POST | `api/plan` | `{op:"add"\|"delete", rule:{…}}` → `{commands:[…], warning:"…"}`（**不执行**） |
| POST | `api/apply` | `{op, rule}` → `{rollback_id, expires_in:30, commands}` |
| POST | `api/apply/{rollback_id}/confirm` | 保持生效 |
| POST | `api/rollback/{rollback_id}` | 立即回滚 |
| PUT | `api/default-policy` | `{in:"drop", out:"accept"}`（高危险，需 `confirm:"yes"` + 输入当前 SSH 端口） |
| POST | `api/persist` | 落盘持久化 |

### 4.5 界面线框

```
┌ 防火墙 ───────────────────────────────────────────────────────────────┐
│ 后端：nftables（表 inet iotapanel）· 默认入站 drop · 出站 accept      │
│ ⚠ 检测到 SSH 端口 22 当前放行，删除它将断开你现在的连接              │
├───────────────────────────────────────────────────────────────────────┤
│ 动作   协议  端口        来源              命中   管理  操作           │
│ 放行   tcp   22         任意              1.2k   面板  [删除]         │
│ 放行   tcp   8443       任意              312    面板  [删除]         │
│ 拒绝   tcp   3306       任意              0       手工  [接管]         │
│                                                  [新增规则]           │
├───────────────────────────────────────────────────────────────────────┤
│ 将执行：nft add rule inet iotapanel input tcp dport 8080 accept       │
│                                        [仅预览] [应用并进入倒计时]     │
└───────────────────────────────────────────────────────────────────────┘
```

倒计时条：

```
┌──────────────────────────────────────────────────────────────────────┐
│ 规则已应用。30 秒内点「保持生效」，否则自动回滚     ⏳ 23s             │
│                                    [保持生效]  [立即回滚]             │
└──────────────────────────────────────────────────────────────────────┘
```

---

## 5. 插件四：`docker`（Docker 管理器）

### 5.1 目标 / 非目标

- 目标：容器（列表/启停/重启/日志/详情/删除）、镜像（列表/拉取/删除）、卷与网络（浏览/删除空卷）、
  **compose 项目（列表/整体启停/重建/查看 compose 文件）**。
- 非目标（已定）：**不做 exec**（等于绕过面板所有权限边界）；不做 Swarm/K8s。

### 5.2 实现方式

- 用 **docker CLI + `--format '{{json .}}'`**，不引 `docker/docker` SDK（依赖树过大、CVE 面大）。
- 所有命令走 `planXxx()` → `[]string`，与 §1.6 一致，便于预览与单测。
- compose：`docker compose -f <file> ps --format json` / `up -d` / `restart` / `down`。
  项目目录必须限制在 `<PANEL_HOME>/compose/` 或用户显式登记过的路径白名单（防任意文件路径）。

### 5.3 删除与清理的确认

| 操作 | 确认方式 |
|---|---|
| 停止/重启容器 | 二次确认弹窗 |
| 删除容器 | **输入容器名**确认 + 审计 `destructive` |
| 删除镜像 | 输入 `镜像:tag` 确认；被容器占用时给明确错误 |
| 清理 `docker system prune` | **不提供一键 prune**；只允许「删除指定悬空镜像」并逐条列出 |
| compose `down` | 二次确认 + 提示「会删除该项目所有容器（卷是否保留见选项）」 |

### 5.4 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `api/info` | 版本、容器总数、运行数、镜像数、磁盘占用 |
| GET | `api/containers?all=1` | 列表（名称/镜像/状态/端口/创建时间） |
| GET | `api/containers/{id}` | 详情（inspect 精简版） |
| GET | `api/containers/{id}/logs?tail=200` | 日志（尾部读取，**有大小上限**） |
| POST | `api/containers/{id}/{start\|stop\|restart}` | 启停 |
| DELETE | `api/containers/{id}?confirm=<name>` | 删除 |
| GET | `api/images` / POST `api/images/pull` / DELETE `api/images/{id}?confirm=<ref>` | 镜像 |
| GET | `api/volumes` / DELETE `api/volumes/{name}?confirm=1` | 卷（仅允许删除未使用的） |
| GET | `api/networks` | 网络（只读） |
| GET | `api/compose` | 项目列表 |
| POST | `api/compose/{project}/{up\|down\|restart}` | 项目操作 |

### 5.5 界面线框

```
┌ Docker ───────────────────────────────────────────────────────────────┐
│ 29.1.3 · 容器 8（运行 6）· 镜像 21 · 占用 3.9 GB        [拉取镜像]    │
├───────────────────────────────────────────────────────────────────────┤
│ 容器名           镜像              状态      端口        操作          │
│ workbuddy-manager  ghcr.io/…:latest  Up 2d   7864→7864  [日志][停][删]│
│ workbuddy2api      ghcr.io/…:latest  Up 2d   -         [日志][停][删]│
├───────────────────────────────────────────────────────────────────────┤
│ Compose 项目：                                                     │
│  ▸ workbuddy  (/mnt/usb/compose/workbuddy)  2 服务运行  [重启][停止]  │
├───────────────────────────────────────────────────────────────────────┤
│ 日志（workbuddy-manager）                               [跟随][清屏] │
│ 2026-11-30 21:xx INFO …                                              │
└───────────────────────────────────────────────────────────────────────┘
```

---

## 6. 核心侧改动（0.4.0 唯一需要改核心的地方）

1. **设置页新增「审计日志」标签页**：
   - `GET /api/audit?plugin=&level=&result=&from=&to=&limit=200` → 读 `logs/audit.jsonl`（尾部读取，最多 2000 行）；
   - `GET /api/audit/export?…` → 导出 CSV（`text/csv`，带 `Content-Disposition`）；
   - 前端：筛选下拉（插件/级别/结果）+ 时间范围 + 表格 + 导出按钮；只读，不提供删除。
2. **i18n**：新增文案走 `i18n.js`（中/英两套）。
3. 其余（菜单注入、插件网关、冷启动）**不需要改**。

> 审计读取实现放 `internal/api/audit.go`，复用 `plugins.TailFile` 的尾部读取思路，避免整文件读入。

---

## 7. 里程碑与验收

| 阶段 | 交付 | 验收 |
|---|---|---|
| M3-1 `cron` | 插件 + 单测 + e2e 脚本 | 本地：新增/编辑/删除/停用四条路径可用；外部条目只读；语法错误被拦；审计有记录 |
| M3-2 `firewall` | 插件 + 后端抽象 + 回滚 | 本地：`plan` 与 `apply` 分离可测；nftables 表名隔离；模拟「删 SSH 规则」被拒；30 秒回滚真跑一次（用非关键端口） |
| M3-3 `database` | 插件 + 加密凭据 + 备份恢复 | 本地：连接测试、只读查询、写模式拦截、备份/恢复；凭据以 `password_enc` 落盘 |
| M3-4 `docker` | 插件 + compose | 本地：容器列表/日志/启停；删除需输入名字；compose 项目列表与重启 |
| M3-5 核心审计页 | 后端 + 前端 | 四个插件产生的审计都能被筛出来并导出 CSV |
| M3-6 文档与真机 | README/DEVELOPMENT/CHANGELOG + 174 验证 | 见 §8 |

## 8. 真机验证计划（174，生产机）

1. **只读优先**：四个插件先只启用只读能力，确认页面数据正确（`docker ps`、`crontab -l`、规则列表、`SELECT 1`）。
2. **cron**：新增一条 `*/5 * * * * echo iota-test` → 等 5 分钟看 syslog → 删除；确认原有条目未被动。
3. **docker**：只做「查看 + 重启一个非关键容器（如 workbuddy2api 前先问用户）」；**不删任何容器**。
4. **firewall**：**先不动 174**，在本地用 nftables 独立表演练；确认无误后，在 174 上只新增一条「放行一个未使用端口」并 30 秒内确认，再删除。
5. **database**：只做连接与 `SELECT`（不安装、不启停），因为 174 上没有数据库服务。

> 任何一步失败：回滚脚本 + 审计记录 + 不继续下一步。

## 9. 风险清单

| 风险 | 影响 | 缓解 |
|---|---|---|
| 防火墙误操作锁死 SSH | 高 | 三层防护（§4.3）+ 真机只做无害规则 + 保留一个独立 SSH 会话 |
| docker 删除生产容器 | 高 | 删除需输入名字；compose `down` 二次确认；审计 |
| 数据库写模式误执行 | 高 | 默认只读、写模式显式切换、破坏性语句要输入库名 |
| crontab 覆盖手工条目 | 中 | 整份读改写 + 保留未知行 + 变更前备份 |
| 依赖系统二进制（mysql/nft/crontab） | 中 | 启动探测 + 页面明确说明 + 安装白名单包 |
| 四个插件前端各写一份导致风格漂移 | 中 | 统一 CSS 变量 + 交互规范（§1.5），以 cron 为样板 |

## 10. 评审结论（2026-11-30 已确认）

1. **firewall 不做 NAT/端口转发**：v1 只做「放行 / 拒绝 + 来源 IP 限制」，转发留到 v2。
2. **database 只做 MySQL/MariaDB**：PostgreSQL 只在接口层预留（engine 字段），不实现。
3. **docker 允许删除容器/镜像**：但必须手动输入容器名/镜像标签确认，并记审计（level=destructive）。
4. 交互原则：**人性化、好用优先**——能用人话就别用术语，能预填就别让人手敲，出错要给下一步怎么做。
