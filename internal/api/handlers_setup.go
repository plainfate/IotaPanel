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
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"iotapanel/internal/auth"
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
		s.recordSetupResult("failed")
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
	s.recordSetupResult("complete")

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
	prog := s.prog.snapshot()
	complete := state == "complete"
	if v, ok := prog["complete"].(bool); ok && v {
		complete = true
	}
	failed := state == "failed"
	if v, ok := prog["error"].(string); ok && v != "" {
		failed = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"complete": complete,
		"failed":   failed,
	})
}

// recordSetupResult 记录初始化结果。落库失败只记日志：进程内进度仍然准确，
// handleSetupProgress 会用它兜底，避免向导因为一次写库失败永远卡在「正在安装」。
func (s *Server) recordSetupResult(state string) {
	if err := s.db.SetSetting("setup_result", state); err != nil {
		s.log.Error("记录初始化结果失败", "state", state, "err", err)
	}
}
