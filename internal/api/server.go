// SPDX-License-Identifier: Apache-2.0
//
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package api 提供面板 REST API 与前端页面路由。
package api

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"iotapanel/internal/config"
	"iotapanel/internal/db"
	"iotapanel/internal/gateway"
	"iotapanel/internal/plugins"
)

type ctxKey int

const sessionKey ctxKey = 0

// setupCookieName 是「初始化向导通行证」cookie：用向导令牌经 HMAC 派生，
// 故 cookie 内不含明文令牌，且换一次 JWT_SECRET 即全部失效。
const setupCookieName = "mp_setup"

// setupCookieTTL 向导通行证有效期（初始化全程足够）。
const setupCookieTTL = 2 * time.Hour

type Server struct {
	cfg      *config.Config
	db       *db.DB
	mgr      *plugins.Manager
	gw       *gateway.Gateway
	prog     *setupProgress
	guard    *loginGuard // 登录失败锁定
	setupGrd *loginGuard // 向导令牌校验失败锁定
	setupMu  sync.Mutex  // 保护 setupToken 的并发读写（初始化完成时作废）
	setupTok string      // 当前向导令牌（初始化完成后置空）
	// installMu 串行化内嵌插件的安装/更新：两个并发请求（双击、两个标签页、
	// 初始化流程与插件中心同时装同一个插件）若同时停插件、替换目录、登记数据库，
	// 会互相踩到「停止运行中的插件失败」或半更新的状态。
	installMu sync.Mutex
	start     time.Time
	log       *slog.Logger

	// 设置页可改的两项放在自己这里加锁保护：
	// cfg 是指向启动配置的共享指针，直接在请求线程里改它，就与其它请求线程的读取
	// 构成数据竞争（go test -race 会抓到，线上表现为偶发读到半个值）。
	settingsMu sync.RWMutex
	idle       time.Duration
	listenAddr string
}

func NewServer(cfg *config.Config, database *db.DB, mgr *plugins.Manager, logger *slog.Logger) *Server {
	return &Server{
		cfg:        cfg,
		db:         database,
		mgr:        mgr,
		gw:         gateway.New(mgr, cfg.TrustProxy, logger),
		prog:       &setupProgress{},
		guard:      newLoginGuard(),
		setupGrd:   newLoginGuard(),
		setupTok:   cfg.SetupToken,
		start:      time.Now(),
		log:        logger,
		idle:       cfg.IdleTimeout,
		listenAddr: cfg.ListenAddr,
	}
}

// IdleTimeout 返回当前空闲退出时间（设置页可改，立即生效）。
func (s *Server) IdleTimeout() time.Duration {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.idle
}

// setIdleTimeout 记录新的空闲退出时间（持久化由调用方负责）。
func (s *Server) setIdleTimeout(d time.Duration) {
	s.settingsMu.Lock()
	s.idle = d
	s.settingsMu.Unlock()
}

// ListenAddr 返回当前监听地址（设置页可改，重启后生效）。
func (s *Server) ListenAddr() string {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.listenAddr
}

// setListenAddr 记录新的监听地址（持久化由调用方负责）。
func (s *Server) setListenAddr(addr string) {
	s.settingsMu.Lock()
	s.listenAddr = addr
	s.settingsMu.Unlock()
}

// currentSetupToken 读取当前向导令牌（初始化完成后为空）。
func (s *Server) currentSetupToken() string {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	return s.setupTok
}

// clearSetupToken 在初始化完成后作废向导令牌（内存与 .env 同步清空）。
func (s *Server) clearSetupToken() {
	s.setupMu.Lock()
	s.setupTok = ""
	s.setupMu.Unlock()
	if err := config.InvalidateSetupToken(s.cfg.Home); err != nil {
		s.log.Warn("清理初始化令牌失败（面板已初始化，该令牌不再生效）", "err", err)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.auth(s.handleStatus))
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /api/me", s.auth(s.handleMe))
	mux.HandleFunc("GET /api/account", s.auth(s.handleAccount))
	mux.HandleFunc("POST /api/account/username", s.auth(s.handleUsernameChange))
	mux.HandleFunc("POST /api/account/password", s.auth(s.handleAccountPassword))
	mux.HandleFunc("GET /api/account/sessions", s.auth(s.handleSessionsList))
	mux.HandleFunc("POST /api/account/sessions/revoke", s.auth(s.handleSessionRevoke))
	mux.HandleFunc("POST /api/account/sessions/revoke-all", s.auth(s.handleSessionsRevokeAll))
	mux.HandleFunc("GET /api/security", s.auth(s.handleSecurityGet))
	mux.HandleFunc("PUT /api/security", s.auth(s.handleSecurityPut))
	// 初始化向导：state / verify / progress 公开（只报是否已初始化、校验令牌、报是否结束），
	// 其余一律须持有向导通行证 cookie（见 setupAuth），杜绝“抢先建号夺权”。
	mux.HandleFunc("GET /api/setup/state", s.handleSetupState)
	mux.HandleFunc("POST /api/setup/verify", s.handleSetupVerify)
	mux.HandleFunc("GET /api/setup/progress", s.handleSetupProgress)
	mux.HandleFunc("POST /api/setup/start", s.setupAuth(s.handleSetupStart))
	mux.HandleFunc("GET /api/setup/status", s.setupAuth(s.handleSetupStatus))
	mux.HandleFunc("GET /api/plugins", s.auth(s.handlePluginsList))
	mux.HandleFunc("POST /api/plugins/{name}/start", s.auth(s.handlePluginStart))
	mux.HandleFunc("POST /api/plugins/{name}/stop", s.auth(s.handlePluginStop))
	mux.HandleFunc("POST /api/plugins/{name}/restart", s.auth(s.handlePluginRestart))
	mux.HandleFunc("POST /api/plugins/{name}/keepalive", s.auth(s.handlePluginKeepalive))
	mux.HandleFunc("GET /api/plugins/{name}/log", s.auth(s.handlePluginLog))
	mux.HandleFunc("DELETE /api/plugins/{name}", s.auth(s.handlePluginDelete))
	mux.HandleFunc("GET /api/store", s.handleStoreList) // 未初始化时对向导开放
	mux.HandleFunc("POST /api/store/{name}/install", s.auth(s.handleStoreInstall))
	mux.HandleFunc("POST /api/store/install-url", s.auth(s.handleStoreInstallURL))
	mux.HandleFunc("GET /api/settings", s.auth(s.handleSettingsGet))
	mux.HandleFunc("PUT /api/settings", s.auth(s.handleSettingsPut))
	mux.HandleFunc("GET /api/log", s.auth(s.handleLog))
	mux.HandleFunc("POST /api/system/restart", s.auth(s.handleSystemRestart))
	// 明文全网卡监听的「风险已知晓」确认：登录前就要能点，所以不挂 s.auth；
	// 它只写一个「已确认」标记，不改任何安全配置，被谁点都无害。
	mux.HandleFunc("POST /api/system/ack-insecure", s.handleAckInsecure)
	// 插件网关：/p/<插件名>/* 支持任意方法（GET 页面、POST 插件 API 等）
	mux.Handle("/p/", http.HandlerFunc(s.handlePluginGateway))
	mux.HandleFunc("/", s.handleUI)
	// 顺序：请求体限制（最外层）→ 安全响应头 → 访问日志 → CSRF 校验 → 路由
	return s.limitAPIBody(s.logRequests(s.securityHeaders(s.csrfCheck(mux))))
}

// maxAPIBodyBytes 是核心 API 的请求体上限（64 KiB）。
//
// 登录等接口在认证之前就会解码 JSON，若不设上限，匿名请求可以提交超大请求体
// 把只有 48MB 堆上限的核心撑爆（实测 32MB 请求体会被完整读入）。
// 插件网关（/p/）不在此列：文件上传等大流量走那里，由插件自行限制。
const maxAPIBodyBytes = 64 << 10

// limitAPIBody 给 /api/ 路径的请求体加大小上限，超限直接 413。
func (s *Server) limitAPIBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > maxAPIBodyBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求体过大（上限 64 KiB）"})
			return
		}
		if r.ContentLength < 0 {
			// 分块传输没有长度声明：最多读上限+1 字节，超了直接拒绝，
			// 否则会把整个（可能无限大的）请求体读进内存。
			data, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes+1))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "读取请求体失败"})
				return
			}
			if len(data) > maxAPIBodyBytes {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求体过大（上限 64 KiB）"})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
		} else {
			r.Body = http.MaxBytesReader(w, r.Body, maxAPIBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// noAuthPlugins 允许「免面板登录」的插件白名单（按插件目录名）。
//
// 只看 manifest 的 auth: none 是不够的：任何第三方插件只要声明 auth: none、
// 再把自己的菜单路径写成 mcp，就能从一个「要登录的面板插件」变成「无需登录的公网端点」。
// 这个白名单把这类能力收回到官方插件，且只对 HTTP POST（MCP Streamable HTTP）开放。
var noAuthPlugins = map[string]bool{
	"mcp-agent": true,
}

// handlePluginGateway 插件网关入口：默认需面板登录；
// 白名单插件声明 auth: none 且请求为 POST /p/<name>/mcp 时免面板登录
// （由插件自身 Bearer 令牌鉴权，供 MCP 客户端直连；页面与其它路径仍走面板登录）。
//
// 为什么只放行 POST：MCP Streamable HTTP 的协议入口是 POST（JSON-RPC）。
// 0.3.15 曾一度放开 GET/DELETE，结果暴露了一个真实漏洞——插件的配置页用 `GET /` 通配注册，
// `GET /p/<name>/mcp` 会落到配置页，而页面里带着 Bearer 令牌，等于任何人都能免登录读走令牌。
// 真正需要 SSE 的插件事后单独加一条「必须带 Bearer」的 GET 规则，不能靠放宽网关来兜。
func (s *Server) handlePluginGateway(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/p/")
	name, pluginPath, _ := strings.Cut(rest, "/")
	// 注意：strings.Cut 返回分隔符之后的部分（无前导斜杠），故比较 "mcp"
	if name != "" && pluginPath == "mcp" && mcpMethodAllowed(r.Method) && s.pluginNoAuth(name) {
		s.gw.ServeHTTP(w, r)
		return
	}
	s.auth(http.HandlerFunc(s.gw.ServeHTTP))(w, r)
}

// mcpMethodAllowed 判断该方法是否属于 MCP 端点允许免面板登录的范围。
// 只允许 POST：GET/DELETE 会落到插件的页面处理器上（见上面的说明）。
func mcpMethodAllowed(method string) bool {
	return method == http.MethodPost
}

// pluginNoAuth 判断是否为白名单内、且声明了 auth: none 的插件。
func (s *Server) pluginNoAuth(name string) bool {
	if !noAuthPlugins[name] {
		return false
	}
	mf, err := plugins.LoadManifest(filepath.Join(s.cfg.Home, "plugins", name))
	return err == nil && mf.Auth == "none"
}

// ---------- 中间件 ----------

// ---------- 初始化向导鉴权 ----------

// ---------- 明文监听的首次确认 ----------

// ---------- 工具 ----------

// ---------- 前端页面路由 ----------
