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
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"hash"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"iotapanel/internal/auth"
	"iotapanel/internal/config"
)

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
	if _, err := w.Write([]byte(page)); err != nil {
		s.log.Warn("写入明文监听提示页失败", "err", err)
	}
}
