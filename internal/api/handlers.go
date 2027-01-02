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

package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"iotapanel/internal/auth"
	"iotapanel/internal/config"
	"iotapanel/internal/db"
	"iotapanel/internal/embed"
	"iotapanel/internal/plugins"
)

// ---------- 首次初始化向导 ----------

type setupProgress struct {
	mu       sync.Mutex
	running  bool
	done     int
	total    int
	current  string
	complete bool
	errMsg   string
}

// snapshot 返回初始化进度的只读快照（轮询接口用）。
func (p *setupProgress) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"running":  p.running,
		"done":     p.done,
		"total":    p.total,
		"current":  p.current,
		"complete": p.complete,
		"error":    p.errMsg,
	}
}

// handleSetupState 返回面板是否已完成初始化。
func (s *Server) handleSetupState(w http.ResponseWriter, r *http.Request) {
	configured, _ := s.db.HasAdmin()
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":   configured,
		"need_token":   !configured, // 未初始化时向导必须携带令牌
		"token_source": "etc/.env 中的 PANEL_SETUP_TOKEN（启动日志亦会打印一次）",
	})
}

// handleSetupVerify 校验向导令牌并签发「向导通行证」cookie。
// 这是初始化阶段唯一的凭据入口：令牌错即返回 401，且带失败锁定防爆破。
func (s *Server) handleSetupVerify(w http.ResponseWriter, r *http.Request) {
	if configured, _ := s.db.HasAdmin(); configured {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "面板已初始化"})
		return
	}
	key := "setup|" + s.clientIP(r)
	if rem := s.setupGrd.remaining(key); rem > 0 {
		writeJSON(w, http.StatusLocked, map[string]string{
			"error": fmt.Sprintf("令牌校验失败次数过多，请 %d 分钟后再试", int(rem.Minutes())+1),
		})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	tok := s.currentSetupToken()
	got := strings.TrimSpace(req.Token)
	if tok == "" || len(got) != len(tok) || subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
		s.setupGrd.recordFail(key, 10, 5)
		s.log.Warn("初始化令牌校验失败", "ip", s.clientIP(r))
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "初始化令牌不正确"})
		return
	}
	s.setupGrd.reset(key)
	// 通行证：HMAC 派生值，HttpOnly；有效期 2 小时，足够走完向导
	http.SetCookie(w, &http.Cookie{
		Name: setupCookieName, Value: s.setupCookieValue(),
		Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(setupCookieTTL / time.Second),
		Secure: s.cookieSecure(r),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// cookieSecure 判断当前请求是否经由 HTTPS（直连 TLS 或受信反代透传）。
func (s *Server) cookieSecure(r *http.Request) bool {
	return r.TLS != nil || (s.cfg.TrustProxy && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
}

// handleSetupStart 启动初始化：异步创建管理员并批量安装所选插件。
// 访问控制由 setupAuth 中间件负责（必须持有向导通行证）。
func (s *Server) handleSetupStart(w http.ResponseWriter, r *http.Request) {
	configured, _ := s.db.HasAdmin()
	if configured {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "面板已初始化"})
		return
	}
	var req struct {
		Username string   `json:"username"`
		Password string   `json:"password"`
		Plugins  []string `json:"plugins"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	if len(req.Username) < 3 || len(req.Password) < 6 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "用户名至少 3 位，密码至少 6 位"})
		return
	}
	s.prog.mu.Lock()
	if s.prog.running {
		s.prog.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "初始化正在进行中"})
		return
	}
	s.prog.running, s.prog.done, s.prog.complete, s.prog.errMsg = true, 0, false, ""
	s.prog.total = 1 + len(req.Plugins)
	s.prog.mu.Unlock()

	go s.runSetup(req.Username, req.Password, req.Plugins)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// runSetup 执行初始化流程（在后台 goroutine 中运行，更新进度对象）。
func (s *Server) runSetup(username, password string, pluginNames []string) {
	step := func(name string) {
		s.prog.mu.Lock()
		s.prog.done++
		s.prog.current = name
		s.prog.mu.Unlock()
	}
	fail := func(errMsg string) {
		s.prog.mu.Lock()
		s.prog.running = false
		s.prog.errMsg = errMsg
		s.prog.mu.Unlock()
		// 落库只记「失败」这一事实，不写细节：详情留在进程内存与日志里，
		// 公开的进度接口因此不会泄露插件名、路径等内部信息。
		_ = s.db.SetSetting("setup_result", "failed")
	}

	// 1. 创建管理员
	salt, hash, err := auth.HashPassword(password)
	if err != nil {
		fail("创建管理员失败: " + err.Error())
		return
	}
	if err := s.db.CreateUser(db.User{
		Username: username, PasswordHash: hash, Salt: salt, CreatedAt: db.Now(),
	}); err != nil {
		fail("创建管理员失败: " + err.Error())
		return
	}
	step("创建管理员账号")

	// 2. 批量安装所选插件
	for _, name := range pluginNames {
		if !plugins.CatalogContains(embed.Plugins, name) {
			continue
		}
		if _, err := s.installBundled(name); err != nil {
			fail("安装插件 " + name + " 失败: " + err.Error())
			return
		}
		step("安装 " + name)
	}

	s.prog.mu.Lock()
	s.prog.running = false
	s.prog.complete = true
	s.prog.current = "完成"
	s.prog.mu.Unlock()

	// 结果落库：建号成功后 HasAdmin 立刻为真，带通行证的 /api/setup/status 会被 400 拒掉，
	// 前端需要一个不泄细节的只读信号来知道「该跳登录页了」。
	_ = s.db.SetSetting("setup_result", "complete")

	// 初始化完成：向导令牌用毕即焚（内存 + etc/.env 同步清空），
	// 避免遗留一枚长期有效的“建号凭证”。
	s.clearSetupToken()
}

// handleSetupStatus 返回初始化进度（前端进度条轮询）。
// 需要向导通行证：里面的 current 字段是插件名，不能让任何人随便读到。
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.prog.snapshot())
}

// handleSetupProgress 公开的「初始化是否结束」只读信号。
//
// 为什么单独开一个：初始化第一步就是建号，建号成功的一瞬间 HasAdmin 变成真，
// 带通行证的 /api/setup/status 随即被拒（通行证也一并失效）。前端若只轮询 status，
// 就永远等不到 complete，进度条会卡在「正在安装…」。
// 这里只回 {complete, failed} 两个布尔值——不泄露插件名、错误详情、目录路径。
func (s *Server) handleSetupProgress(w http.ResponseWriter, r *http.Request) {
	state, _ := s.db.GetSetting("setup_result")
	writeJSON(w, http.StatusOK, map[string]any{
		"complete": state == "complete",
		"failed":   state == "failed",
	})
}

// bundledInstallResult 描述一次内嵌插件安装/更新的结果（供插件中心接口返回）。
type bundledInstallResult struct {
	Updated   bool   `json:"updated"`
	Restarted bool   `json:"restarted"`
	Version   string `json:"version"`
}

// installBundled 安装或更新内嵌官方插件（复制文件 + 登记数据库，无需重启面板）。
//
// 更新语义：
//   - 运行中的插件先停后装再起：Windows 上正在运行的 exe 会被锁住，不停会直接
//     「备份旧版本失败」；而且即使能覆盖，旧进程用的仍是旧二进制，界面显示已更新、
//     实际跑的还是老代码。
//   - 保留安装时间与「后台保活」设置（新 manifest 未声明 keepalive 也不清掉用户选择）。
//   - 安装失败时尽量把旧版本重新拉起来，避免一次失败的更新让插件直接不可用。
func (s *Server) installBundled(name string) (bundledInstallResult, error) {
	var res bundledInstallResult
	// 冷启动进行中不要替换目录：旧进程可能刚拉起、runtimes 里还没有它，
	// 此时装完会被当成「未运行」而不重启，用户以为更新了、实际跑的还是旧二进制。
	// 用 manager 的启动完成信号等待（最多 10 秒），且不在 installMu 内等待，
	// 避免一个慢插件把其他安装/更新一起堵住。
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.mgr.WaitStarting(waitCtx, name); err != nil {
		return res, fmt.Errorf("插件 %s 正在启动，请稍后重试", name)
	}
	s.installMu.Lock()
	defer s.installMu.Unlock()
	// 等待期间可能有另一个安装流程重新触发了启动；拿到锁后再确认一次。
	if s.mgr.IsStarting(name) {
		return res, fmt.Errorf("插件 %s 正在启动，请稍后重试", name)
	}
	existing, installed := s.db.GetPlugin(name)
	wasRunning := s.mgr.Status(name).Running
	if wasRunning {
		if err := s.mgr.Stop(name); err != nil {
			// 状态检查与 Stop 之间插件可能刚好空闲退出/崩溃：此时 Stop 会报
			// 「插件未在运行」。再确认一次状态，确实已经不在运行就继续安装，
			// 不要因为一次无害的竞态让更新失败。
			if s.mgr.Status(name).Running {
				return res, fmt.Errorf("停止运行中的插件失败: %w", err)
			}
			wasRunning = false
		}
	}
	restore := func() {
		if wasRunning {
			if _, err := s.mgr.Start(name); err != nil {
				s.log.Warn("更新失败后恢复旧插件失败", "plugin", name, "err", err)
			}
		}
	}
	if err := plugins.InstallFromEmbed(embed.Plugins, s.cfg.Home, name); err != nil {
		restore()
		return res, err
	}
	mf, err := plugins.LoadManifest(filepath.Join(s.cfg.Home, "plugins", name))
	if err != nil {
		restore()
		return res, err
	}
	installedAt := time.Now().Format(time.RFC3339)
	if installed && existing.InstalledAt != "" {
		installedAt = existing.InstalledAt
	}
	keepalive := mf.Keepalive || (installed && existing.Keepalive)
	if err := s.db.UpsertPlugin(db.PluginRecord{
		Name: mf.Name, Title: mf.Title, Version: mf.Version,
		Author: mf.Author, Description: mf.Description,
		Keepalive: keepalive, InstalledAt: installedAt, Source: "bundled",
	}); err != nil {
		restore()
		return res, err
	}
	res.Updated = installed
	res.Version = mf.Version
	if wasRunning {
		if _, err := s.mgr.Start(name); err != nil {
			s.log.Warn("更新后重启插件失败（新版本已安装，可手动启动）", "plugin", name, "err", err)
		} else {
			res.Restarted = true
		}
	}
	s.log.Info("plugin installed", "plugin", name, "version", mf.Version, "updated", res.Updated)
	return res, nil
}

// ---------- 认证 ----------

// handleLogin 校验用户名密码（含失败锁定），签发会话 cookie 并持久化会话记录。
// 支持「记住我」（30 天免登录）；单账号单会话：新登录自动踢掉该账号其他会话。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remember bool   `json:"remember"` // 记住我：cookie 保留 30 天
		API      bool   `json:"api"`      // API 会话（MCP Agent 等）：不参与单会话互踢
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	configured, _ := s.db.HasAdmin()
	if !configured {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "面板尚未初始化"})
		return
	}

	// 登录失败锁定策略（设置页可调）
	failLimit, lockMin := s.securityPolicy()

	// 锁定键：既按「IP|用户名」精确锁定（防定向爆破某账号），
	// 也按「IP」总量锁定（防单机喷洒用户名绕过前者）。
	// 若只按用户名计数，任何人都能用固定用户名把管理员永久锁在门外（拒绝服务），
	// 且海量随机用户名会撑爆计数表。
	ip := s.clientIP(r)
	lockKey := ip + "|" + strings.ToLower(strings.TrimSpace(req.Username))
	ipKey := "ip|" + ip
	if rem := s.guard.remaining(lockKey); rem > 0 {
		writeJSON(w, http.StatusLocked, map[string]string{
			"error": fmt.Sprintf("登录失败次数过多，账号已锁定，请 %d 分钟后再试", int(rem.Minutes())+1),
		})
		return
	}
	if rem := s.guard.remaining(ipKey); rem > 0 {
		writeJSON(w, http.StatusLocked, map[string]string{
			"error": fmt.Sprintf("该来源登录失败次数过多，请 %d 分钟后再试", int(rem.Minutes())+1),
		})
		return
	}

	recordFailure := func() {
		// 两条计数都必须无条件写入。
		// 旧实现只在「单账号达到上限」时才补记 IP 桶，于是攻击者用海量随机用户名喷洒，
		// 每个键都到不了上限，IP 桶永远不增长——恰好绕开了限流，还让每次尝试都消耗
		// 一次等价的 PBKDF2 算力（DummyVerify），等于给攻击者送了一个放大器。
		_, _ = s.guard.recordFail(lockKey, failLimit, lockMin)
		_, _ = s.guard.recordFail(ipKey, failLimit, lockMin)
	}

	u, err := s.db.GetUserByName(req.Username)
	if err != nil {
		// 用户不存在时也消耗一次等价算力（约 60 万次 PBKDF2），
		// 使响应耗时与「密码错误」一致，消除用户名枚举的时序侧信道。
		auth.DummyVerify()
		recordFailure()
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "用户名或密码错误"})
		return
	}
	if !auth.VerifyPassword(req.Password, u.Salt, u.PasswordHash) {
		locked, _ := s.guard.recordFail(lockKey, failLimit, lockMin)
		_, _ = s.guard.recordFail(ipKey, failLimit, lockMin)
		if locked {
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": fmt.Sprintf("密码错误次数过多，该账号已锁定 %d 分钟（可用其他来源或等待自动解锁）", lockMin),
			})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "用户名或密码错误"})
		return
	}
	s.guard.reset(lockKey)
	s.guard.reset(ipKey)

	// 旧格式哈希（低迭代次数）登录成功后自动升级到当前参数，用户无感知
	if auth.NeedsRehash(u.Salt) {
		if salt2, hash2, err := auth.HashPassword(req.Password); err == nil {
			_ = s.db.UpdatePassword(u.Username, hash2, salt2)
			s.log.Info("password hash upgraded", "username", u.Username)
		}
	}

	// 会话有效期：普通登录 24h；记住我 30 天
	ttl := 24 * time.Hour
	if req.Remember {
		ttl = 30 * 24 * time.Hour
	}

	// 签发会话：令牌 + 数据库持久化记录（可列表/强制下线）
	sess, err := auth.NewSession(u.ID, u.Username, ttl)
	if err != nil {
		s.log.Error("生成会话失败", "username", u.Username, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成登录状态失败，请重试"})
		return
	}
	token, err := sess.Token([]byte(s.cfg.JWTSecret))
	if err != nil {
		s.log.Error("签发会话令牌失败", "username", u.Username, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成登录状态失败，请重试"})
		return
	}
	// 会话记录必须落库成功：鉴权中间件会回查该记录，
	// 若此处静默失败，用户会看到「登录成功」紧接着「会话已失效」的怪象。
	if err := s.db.CreateSession(db.Session{
		TokenHash: sha256Hex(token),
		JTI:       sess.JTI,
		Username:  u.Username,
		IP:        s.clientIP(r),
		UserAgent: truncate(r.UserAgent(), 200),
		CreatedAt: db.Now(),
		ExpiresAt: time.Unix(sess.Exp, 0).Format(time.RFC3339),
		API:       req.API,
	}); err != nil {
		s.log.Error("写入会话记录失败", "username", u.Username, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "登录状态保存失败，请检查磁盘空间与权限"})
		return
	}
	_ = s.db.UpdateLastLogin(u.Username)

	// 单账号单会话：新登录立即踢掉该账号的其他会话（API 会话不参与互踢）
	if !req.API {
		if revoked, _ := s.db.RevokeOtherSessions(u.Username, sess.JTI); revoked > 0 {
			s.log.Info("single-session: 踢掉旧会话", "username", u.Username, "revoked", revoked)
		}
	}

	// 普通登录 = 会话级 cookie（关浏览器失效）；记住我 = 30 天持久 cookie
	// 经 TLS 或受信反代（PANEL_TRUST_PROXY=1）透传的 HTTPS 时标记 Secure；
	// 直连模式不信任客户端伪造的 X-Forwarded-Proto（明文 HTTP 下不设 Secure，避免登录失效）
	cookie := &http.Cookie{
		Name: auth.CookieName, Value: token,
		Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.cookieSecure(r),
	}
	if req.Remember {
		cookie.MaxAge = 30 * 24 * 3600
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": u.Username, "remember": req.Remember})
}

// handleLogout 清除 cookie 并吊销服务端会话记录。
// 不依赖认证中间件：即使会话已过期或签名失效，只要 cookie 值还在，
// 也能按令牌指纹吊销对应的服务端记录（否则"退出登录"只是摆设）。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(auth.CookieName); err == nil && c.Value != "" {
		_ = s.db.RevokeSessionByTokenHash(sha256Hex(c.Value))
	}
	http.SetCookie(w, &http.Cookie{
		Name: auth.CookieName, Value: "", Path: "/", HttpOnly: true, MaxAge: -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleMe 返回当前登录用户信息。
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	writeJSON(w, http.StatusOK, map[string]any{"username": sess.Username, "uid": sess.UID})
}

// handleStatus 返回核心运行状态（版本、路径、插件统计等）。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	records, _ := s.db.ListPlugins()
	names := make([]string, 0, len(records))
	for _, p := range records {
		names = append(names, p.Name)
	}
	// 一次性取全部状态快照：逐个 Status 会反复加解锁（插件多时既是 O(N²) 也是锁竞争）
	statuses := s.mgr.StatusAll(names)
	running := 0
	for _, st := range statuses {
		if st.Running {
			running++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":              config.Version,
		"home":                 s.cfg.Home,
		"listen_addr":          s.ListenAddr(),
		"uptime_seconds":       int(time.Since(s.start).Seconds()),
		"idle_timeout_minutes": int(s.IdleTimeout().Minutes()),
		"plugins_installed":    len(records),
		"plugins_running":      running,
	})
}

// ---------- 插件 ----------

// handlePluginsList 返回已安装插件列表（含菜单、运行状态、保活标记）。
func (s *Server) handlePluginsList(w http.ResponseWriter, r *http.Request) {
	records, err := s.db.ListPlugins()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type pluginView struct {
		Name          string         `json:"name"`
		Title         string         `json:"title"`
		TitleEn       string         `json:"title_en"`
		Version       string         `json:"version"`
		Author        string         `json:"author"`
		Description   string         `json:"description"`
		DescriptionEn string         `json:"description_en"`
		Keepalive     bool           `json:"keepalive"`
		Menus         []plugins.Menu `json:"menus"`
		Status        plugins.Status `json:"status"`
	}
	out := []pluginView{}
	for _, rec := range records {
		view := pluginView{
			Name: rec.Name, Title: rec.Title, Version: rec.Version,
			Author: rec.Author, Description: rec.Description, Keepalive: rec.Keepalive,
			Status: s.mgr.Status(rec.Name),
		}
		if mf, err := plugins.LoadManifest(filepath.Join(s.cfg.Home, "plugins", rec.Name)); err == nil {
			view.Menus = mf.Menus
			// 标题/描述以 manifest 为准：插件升级后数据库里的旧标题可能还没更新；
			// 同时把英文标题/描述带出去，前端按当前界面语言选择展示。
			if mf.Title != "" {
				view.Title = mf.Title
			}
			if mf.Description != "" {
				view.Description = mf.Description
			}
			view.TitleEn = mf.TitleEn
			view.DescriptionEn = mf.DescriptionEn
		}
		out = append(out, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": out})
}

// handlePluginStart 冷启动指定插件进程。
func (s *Server) handlePluginStart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	rt, err := s.mgr.Start(name)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "port": rt.Port(), "pid": rt.PID()})
}

// handlePluginStop 停止指定插件进程并清理端口映射。
func (s *Server) handlePluginStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.mgr.Stop(name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePluginRestart 重启指定插件（保活设置不受影响）。
func (s *Server) handlePluginRestart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.mgr.Restart(name); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePluginKeepalive 切换插件的「后台保活」开关。
func (s *Server) handlePluginKeepalive(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	if _, installed := s.db.GetPlugin(name); !installed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "插件未安装"})
		return
	}
	if err := s.db.SetKeepalive(name, req.Enabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.mgr.ApplyKeepalive(name, req.Enabled)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "keepalive": req.Enabled})
}

// handlePluginLog 返回指定插件的进程日志（logs/plugins/<name>.log）。
// name 来自路径参数，必须先过白名单校验，否则 %2e%2e%2f 之类可穿出插件日志目录。
func (s *Server) handlePluginLog(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !plugins.ValidName(name) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "插件名不合法"})
		return
	}
	if _, installed := s.db.GetPlugin(name); !installed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "插件未安装"})
		return
	}
	path := filepath.Join(s.cfg.Home, "logs", "plugins", name+".log")
	tail, err := plugins.TailFile(path, 400, 512<<10)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"log": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"log": tail})
}

// handlePluginDelete 卸载插件：停止进程 → 删除目录 → 删除数据库记录。
func (s *Server) handlePluginDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, installed := s.db.GetPlugin(name); !installed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "插件未安装"})
		return
	}
	if err := s.mgr.Uninstall(name); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := s.db.DeletePlugin(name); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- 商城 ----------

// handleStoreList 返回商城插件目录。
// 已初始化：须登录；未初始化：须持有向导通行证（否则向导页之外也能探到插件清单）。
func (s *Server) handleStoreList(w http.ResponseWriter, r *http.Request) {
	configured, err := s.db.HasAdmin()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取初始化状态失败"})
		return
	}
	if configured {
		if !s.loggedIn(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
	} else if !s.setupCookieValid(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "需要初始化令牌"})
		return
	}
	items, err := plugins.ListCatalog(embed.Plugins)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for i := range items {
		rec, installed := s.db.GetPlugin(items[i].Name)
		items[i].Installed = installed
		if !installed {
			continue
		}
		// 以磁盘上实际安装的 manifest 版本为准（数据库版本可能因手动替换目录而过时），
		// 读不到时退回数据库记录。
		items[i].InstalledVersion = rec.Version
		if mf, err := plugins.LoadManifest(filepath.Join(s.cfg.Home, "plugins", items[i].Name)); err == nil {
			items[i].InstalledVersion = mf.Version
		}
		items[i].UpdateAvailable = plugins.CompareVersions(items[i].InstalledVersion, items[i].Version) < 0
	}
	writeJSON(w, http.StatusOK, map[string]any{"store": items})
}

// handleStoreInstall 一键安装商城插件（无需重启面板）。
func (s *Server) handleStoreInstall(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !plugins.CatalogContains(embed.Plugins, name) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "商城不存在该插件"})
		return
	}
	res, err := s.installBundled(name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "plugin": name, "updated": res.Updated,
		"version": res.Version, "restarted": res.Restarted,
	})
}

// ---------- 设置 ----------

// handleSettingsGet 返回面板设置与端口映射表。
func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	idleMin := int(s.IdleTimeout().Minutes())
	if v, ok := s.db.GetSetting("idle_timeout_minutes"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			idleMin = n
		}
	}
	theme := "sage"
	if v, ok := s.db.GetSetting("theme"); ok && v != "" {
		theme = v
	}
	lang := ""
	if v, ok := s.db.GetSetting("lang"); ok && v != "" {
		lang = v
	}
	portMap := map[string]any{}
	if data, err := os.ReadFile(filepath.Join(s.cfg.Home, "etc", "port-map.json")); err == nil {
		_ = json.Unmarshal(data, &portMap)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":              config.Version,
		"home":                 s.cfg.Home,
		"listen_addr":          s.ListenAddr(),
		"idle_timeout_minutes": idleMin,
		"theme":                theme,
		"lang":                 lang,
		"port_pool":            fmt.Sprintf("%d - %d", s.cfg.PortLo, s.cfg.PortHi),
		"port_map":             portMap,
	})
}

// 主题白名单（莫奈配色预设）
var themeNames = map[string]bool{"sage": true, "ocean": true, "rose": true, "lilac": true, "mono": true}

// handleSettingsPut 保存面板设置（空闲退出时间 / 主题 / 监听端口）。
func (s *Server) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IdleTimeoutMinutes int    `json:"idle_timeout_minutes"`
		Theme              string `json:"theme"`
		Lang               string `json:"lang"`
		ListenPort         int    `json:"listen_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	changed := false

	if req.IdleTimeoutMinutes > 0 {
		if req.IdleTimeoutMinutes < 1 || req.IdleTimeoutMinutes > 1440 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "空闲退出时间需在 1-1440 分钟之间"})
			return
		}
		d := time.Duration(req.IdleTimeoutMinutes) * time.Minute
		// 先落盘再改内存：写盘失败时若已改内存，用户会看到「设置成功」但重启后复原
		if err := s.db.SetSetting("idle_timeout_minutes", strconv.Itoa(req.IdleTimeoutMinutes)); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存空闲退出时间失败: " + err.Error()})
			return
		}
		s.setIdleTimeout(d)
		s.mgr.SetIdle(d)
		changed = true
	}

	if req.Theme != "" {
		if !themeNames[req.Theme] {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未知主题: " + req.Theme})
			return
		}
		if err := s.db.SetSetting("theme", req.Theme); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存主题失败: " + err.Error()})
			return
		}
		changed = true
	}

	if req.Lang != "" {
		if len(req.Lang) > 20 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "语言标识过长"})
			return
		}
		if err := s.db.SetSetting("lang", req.Lang); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存语言失败: " + err.Error()})
			return
		}
		changed = true
	}

	// 修改监听端口：写回 .env 的 LISTEN_ADDR，重启后生效
	needRestart := false
	if req.ListenPort > 0 {
		if req.ListenPort < 1 || req.ListenPort > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "端口需在 1-65535 之间"})
			return
		}
		// 保留原监听地址的 host 部分（含空 host = 全部网卡 IPv4+IPv6 双栈），
		// 只替换端口，避免把双栈 :8787 静默改成 IPv4-only 的 0.0.0.0:PORT
		host := ""
		if h, _, err := net.SplitHostPort(s.ListenAddr()); err == nil {
			host = h
		}
		newAddr := net.JoinHostPort(host, strconv.Itoa(req.ListenPort))
		if err := config.SetEnvVar(s.cfg.Home, "LISTEN_ADDR", newAddr); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入配置失败: " + err.Error()})
			return
		}
		s.setListenAddr(newAddr)
		needRestart = true
		changed = true
	}

	if !changed {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有可保存的设置项"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "need_restart": needRestart})
}
