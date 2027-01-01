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
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"iotapanel/internal/auth"
	"iotapanel/internal/config"
	"iotapanel/internal/db"
	"iotapanel/internal/embed"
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

// securityHeaders 设置基础安全响应头：防点击劫持、防 MIME 嗅探，
// HTTPS（含受信反代透传）下启用 HSTS。
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("X-Content-Type-Options", "nosniff")
		if r.TLS != nil || (s.cfg.TrustProxy && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// csrfCheck 对状态变更请求（POST/PUT/DELETE/PATCH）校验 Origin，
// 作为 SameSite=Lax 之外的纵深防御：Origin 缺失（非浏览器客户端如 curl）放行，
// 存在但与面板 Host 不同源则拒绝，阻断跨站请求伪造。
func (s *Server) csrfCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
			// 第一道：有 Origin 头就必须同源（覆盖现代浏览器的表单与 fetch 提交）
			origin := r.Header.Get("Origin")
			if origin != "" && !sameOrigin(origin, r, s.cfg.TrustProxy) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "跨站请求被拒绝"})
				return
			}
			// 第二道：Origin 缺失时看 Sec-Fetch-Site 兜底。
			// 旧逻辑「没有 Origin 就一律放行」，恰好漏掉浏览器不发 Origin 的跨站提交形态；
			// 现代浏览器对同源请求会带 same-origin（地址栏直接跳转是 none），
			// 跨站则是 cross-site / same-site。不带该头的非浏览器客户端（curl、MCP、插件互调）照旧放行。
			if origin == "" {
				switch site := r.Header.Get("Sec-Fetch-Site"); site {
				case "", "same-origin", "none":
				default:
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "跨站请求被拒绝"})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin 判断 Origin 头与请求目标是否同源（比较 host:port，忽略协议）。
// 仅当面板部署在受信反向代理之后（trustProxy）才采信 X-Forwarded-Host；
// 直连模式（默认）忽略该头——X-Forwarded-* 可被客户端伪造，一律以 r.Host 为准。
func sameOrigin(origin string, r *http.Request, trustProxy bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	host := r.Host
	if trustProxy {
		if xh := r.Header.Get("X-Forwarded-Host"); xh != "" {
			host = xh
		}
	}
	return strings.EqualFold(u.Host, host)
}

// ---------- 中间件 ----------

// sessionErr 描述会话解析失败的原因（用于给出更准确的提示）。
type sessionErr int

const (
	sessOK sessionErr = iota
	sessNoCookie
	sessInvalid
	sessRevoked
)

// parseSession 解析请求携带的会话令牌，并回查数据库确认未被吊销。
//
// auth 中间件与 loggedIn 共用这一份实现：早先两处各写一遍，
// 任何一处漏掉「数据库吊销校验」，就会出现 / 与 /login 互相 302 的死循环
// （改密或强制下线后，签名仍然有效的 cookie 会被一边判活、一边判死）。
func (s *Server) parseSession(r *http.Request) (*auth.Session, sessionErr) {
	c, err := r.Cookie(auth.CookieName)
	if err != nil || c.Value == "" {
		return nil, sessNoCookie
	}
	sess, ok := auth.ParseToken(c.Value, []byte(s.cfg.JWTSecret))
	if !ok {
		return nil, sessInvalid
	}
	rec, found := s.db.GetSessionByTokenHash(sha256Hex(c.Value))
	if !found {
		return nil, sessRevoked
	}
	if rec.Revoked {
		return nil, sessRevoked
	}
	// 以数据库会话记录的用户名为准（支持修改用户名后会话仍有效）
	sess.Username = rec.Username
	return sess, sessOK
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, why := s.parseSession(r)
		switch why {
		case sessNoCookie:
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		case sessInvalid:
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "会话无效或已过期"})
			return
		case sessRevoked:
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "会话已失效（可能已被强制下线）"})
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), sessionKey, sess)))
	}
}

// sessionFrom 从请求上下文取出认证中间件写入的会话信息。
func sessionFrom(r *http.Request) *auth.Session {
	if v, ok := r.Context().Value(sessionKey).(*auth.Session); ok {
		return v
	}
	return nil
}

// loggedIn 判断请求是否携带可用的登录态（页面路由用，不输出错误体）。
func (s *Server) loggedIn(r *http.Request) bool {
	_, why := s.parseSession(r)
	return why == sessOK
}

// logRequests 访问日志中间件：记录方法、路径、状态码、来源 IP 与耗时。
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r)
		s.log.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"remote", s.clientIP(r),
			"ms", time.Since(start).Milliseconds(),
		)
	})
}

// statusWriter 包装 ResponseWriter 以捕获响应状态码。
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

// WriteHeader 记录状态码并透传给下层。
// 加 wrote 守卫：处理器重复调用 WriteHeader（或先 Write 再 WriteHeader）时，
// 只有第一次生效，日志里记的也就是真正回给客户端的状态码。
func (sw *statusWriter) WriteHeader(code int) {
	if sw.wrote {
		return
	}
	sw.wrote = true
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

// Write 透传响应体（同时标记已写入，避免后续 WriteHeader 覆盖状态码）。
func (sw *statusWriter) Write(b []byte) (int, error) {
	sw.wrote = true
	return sw.ResponseWriter.Write(b)
}

// Hijack 支持 WebSocket 升级（终端等插件需要）。
// 升级成功后协议已切换，WriteHeader 不会再被调用，这里把状态码记成 101，
// 否则访问日志里所有 WS 会话都会显示 200，排障时看不出「这是长连接」。
func (sw *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := sw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack not supported")
	}
	conn, rw, err := h.Hijack()
	if err == nil && !sw.wrote {
		sw.wrote, sw.status = true, http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

// Flush 透传流式刷新（插件走网关的 SSE/长轮询响应需要）。
func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ---------- 初始化向导鉴权 ----------

// setupTokenActive 返回当前是否有可用的向导令牌（已初始化则一律视为无效）。
func (s *Server) setupTokenActive() bool {
	if s.currentSetupToken() == "" {
		return false
	}
	if configured, err := s.db.HasAdmin(); err == nil && configured {
		return false
	}
	return true
}

// setupCookieValue 由向导令牌派生通行证值（HMAC，Cookie 内不含明文令牌）。
func (s *Server) setupCookieValue() string {
	tok := s.currentSetupToken()
	mac := hmac.New(func() hash.Hash { return sha256.New() }, []byte(s.cfg.JWTSecret))
	mac.Write([]byte("iotapanel-setup:" + tok))
	return hex.EncodeToString(mac.Sum(nil))
}

// setupCookieValid 校验请求携带的向导通行证是否有效。
func (s *Server) setupCookieValid(r *http.Request) bool {
	if !s.setupTokenActive() {
		return false
	}
	c, err := r.Cookie(setupCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	want := s.setupCookieValue()
	return len(c.Value) == len(want) &&
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(want)) == 1
}

// setupAuth 保护仅在初始化阶段开放的接口：
// 面板已初始化 → 一律拒绝；未初始化 → 必须持有有效向导通行证。
func (s *Server) setupAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		configured, err := s.db.HasAdmin()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取初始化状态失败"})
			return
		}
		if configured {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "面板已初始化"})
			return
		}
		if !s.setupCookieValid(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "需要初始化令牌"})
			return
		}
		h(w, r)
	}
}

// ---------- 明文监听的首次确认 ----------

// insecureAcked 是否已由使用者确认过「明文 HTTP + 全网卡监听」的风险。
func (s *Server) insecureAcked() bool {
	v, ok := s.db.GetSetting("insecure_listen_ack")
	return ok && v == "1"
}

// needsInsecureAck 判断当前请求是否应先看到一次风险确认页。
//
// 为什么要有这一步：默认配置就是「所有网卡 + 明文 HTTP」，而初始化令牌的威胁模型本身就假设
// 攻击者能连上端口——不打一声招呼就开机监听，等于让用户默认接受一个他并不知道的风险。
// 只拦页面（/ 与 /login），API 与向导不受影响；确认一次后写库，不再打扰。
func (s *Server) needsInsecureAck(r *http.Request) bool {
	if s.cfg.TrustProxy || r.TLS != nil {
		return false // 前面已有 TLS 终结，浏览器到面板这段不走明文
	}
	if !config.ListenOnAllInterfaces(s.ListenAddr()) {
		return false // 只监听回环，本来就只有本机能访问
	}
	return !s.insecureAcked()
}

// handleAckInsecure 记录「用户已确认明文监听风险」。
func (s *Server) handleAckInsecure(w http.ResponseWriter, r *http.Request) {
	if err := s.db.SetSetting("insecure_listen_ack", "1"); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存确认状态失败: " + err.Error()})
		return
	}
	s.log.Warn("用户已确认以明文 HTTP 在所有网卡上监听面板", "addr", s.ListenAddr())
	http.Redirect(w, r, "/", http.StatusFound)
}

// serveInsecureNotice 输出风险确认页（纯内联 HTML，不额外增加内嵌资源）。
func (s *Server) serveInsecureNotice(w http.ResponseWriter, r *http.Request, next string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	addr := html.EscapeString(s.ListenAddr())
	target := html.EscapeString(next)
	page := `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>明文监听确认 · IotaPanel</title>
<style>body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;background:#0f1115;color:#e6e8ee;
display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:24px}
.card{max-width:560px;background:#161a22;border:1px solid #2a3140;border-radius:14px;padding:28px}
h1{font-size:19px;margin:0 0 14px}p{line-height:1.75;color:#b8bfcc;font-size:14px}
code{background:#0f1115;border:1px solid #2a3140;border-radius:6px;padding:1px 6px;font-size:13px}
button{margin-top:18px;background:#3b82f6;color:#fff;border:0;border-radius:9px;padding:11px 18px;font-size:14px;cursor:pointer}
.hint{margin-top:14px;font-size:12.5px;color:#7f8798}</style></head><body><div class="card">
<h1>⚠️ 面板正在以明文 HTTP 监听所有网卡</h1>
<p>当前监听地址是 <code>` + addr + `</code>。这意味着同一网络内的任何人都能连上这个端口，
并且能嗅探到你输入的密码、登录会话，以及首次初始化时的一次性令牌。</p>
<p>如果你只是在内网自用、且确认这个网段可信，可以继续；否则请改为
<code>LISTEN_ADDR=127.0.0.1:8787</code> 并配合 https-front 插件（或 Nginx/Caddy）提供 HTTPS。</p>
<form method="post" action="/api/system/ack-insecure"><input type="hidden" name="next" value="` + target + `">
<button type="submit">我已知晓风险，继续使用</button></form>
<div class="hint">此确认只会记录一次；修改监听地址后若仍有风险会重新提示。</div>
</div></body></html>`
	_, _ = w.Write([]byte(page))
}

// ---------- 工具 ----------

// sha256Hex 计算字符串的 SHA-256 十六进制（会话令牌指纹）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// writeJSON 统一输出 JSON 响应（设置 Content-Type + 状态码）。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// serveFile 从内嵌资源中读取并输出一个前端页面文件。
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	data, err := fs.ReadFile(embed.Web, "web/"+name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mimeType(name))
	if strings.HasSuffix(name, ".html") {
		// 页面上有版本号、用户名、插件列表等即时信息；缓存住会让人以为「改了配置没生效」
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Write(data)
}

// mimeType 按扩展名返回 Content-Type（内嵌资源没有系统 MIME 推断）。
func mimeType(name string) string {
	switch {
	case len(name) > 5 && name[len(name)-5:] == ".html":
		return "text/html; charset=utf-8"
	case len(name) > 4 && name[len(name)-4:] == ".css":
		return "text/css; charset=utf-8"
	case len(name) > 3 && name[len(name)-3:] == ".js":
		return "application/javascript; charset=utf-8"
	case len(name) > 5 && name[len(name)-5:] == ".json":
		return "application/json; charset=utf-8"
	case len(name) > 4 && name[len(name)-4:] == ".ico":
		return "image/x-icon"
	default:
		return "application/octet-stream"
	}
}

// ---------- 前端页面路由 ----------

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	configured, _ := s.db.HasAdmin()
	p := r.URL.Path

	// 明文 + 全网卡监听时，首次进主界面或登录页先要求确认一次风险。
	// 只拦这两个页面：向导与 API 不受影响，否则连令牌都填不了。
	if p == "/" || p == "/login" || p == "/login/" {
		if s.needsInsecureAck(r) {
			s.serveInsecureNotice(w, r, p)
			return
		}
	}

	switch p {
	case "/setup", "/setup/":
		if configured {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		s.serveFile(w, r, "setup.html")
	case "/login", "/login/":
		if !configured {
			http.Redirect(w, r, "/setup", http.StatusFound)
			return
		}
		if s.loggedIn(r) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		s.serveFile(w, r, "login.html")
	case "/":
		if !configured {
			http.Redirect(w, r, "/setup", http.StatusFound)
			return
		}
		if !s.loggedIn(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		s.serveFile(w, r, "index.html")
	default:
		// 静态资源 /css/app.css 等
		sub, err := fs.Sub(embed.Web, "web")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		http.FileServer(http.FS(sub)).ServeHTTP(w, r)
	}
}
