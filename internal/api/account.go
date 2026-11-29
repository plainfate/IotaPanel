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

// 账户与安全：
//   - 账户信息 / 修改密码（改密后强制其他会话下线）
//   - 登录会话管理（列表、单条强制下线、全部下线）
//   - 登录安全策略（失败次数上限 + 锁定分钟数）

import (
	"encoding/json"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"iotapanel/internal/auth"
)

// loginGuard 登录失败锁定（内存态；重启后清零，符合极简内核设计）。
//
// 键由调用方决定（登录用「IP|用户名」，向导令牌用「IP」），thus 单人面板也不会
// 被匿名者用固定用户名把管理员永久锁死。
// maxEntries 限制表容量，防止攻击者用海量随机用户名撑爆内存。
type loginGuard struct {
	mu         sync.Mutex
	fails      map[string]int       // 键 -> 连续失败次数
	until      map[string]time.Time // 键 -> 锁定截止时间
	last       map[string]time.Time // 键 -> 最后一次失败时间（容量淘汰用）
	maxEntries int
}

// newLoginGuard 构造一个失败锁定表（容量上限 10000 条）。
func newLoginGuard() *loginGuard {
	return &loginGuard{
		fails:      map[string]int{},
		until:      map[string]time.Time{},
		last:       map[string]time.Time{},
		maxEntries: 10000,
	}
}

// pruneLocked 清理已过期条目，并在超容量时淘汰最久未失败的键。调用方须持锁。
func (g *loginGuard) pruneLocked(now time.Time) {
	for k, until := range g.until {
		if !now.Before(until) {
			delete(g.until, k)
			delete(g.fails, k)
			delete(g.last, k)
		}
	}
	if len(g.fails) <= g.maxEntries {
		return
	}
	keys := make([]string, 0, len(g.fails))
	for k := range g.fails {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return g.last[keys[i]].Before(g.last[keys[j]]) })
	for i := 0; i < len(keys)-g.maxEntries; i++ {
		delete(g.fails, keys[i])
		delete(g.last, keys[i])
		delete(g.until, keys[i])
	}
}

// remaining 返回剩余锁定时间；未锁定时为 0。锁定到期后计数自动清零。
func (g *loginGuard) remaining(key string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.until[key]
	if !ok {
		return 0
	}
	now := time.Now()
	if !now.Before(until) {
		delete(g.until, key)
		delete(g.fails, key)
		delete(g.last, key)
		return 0
	}
	return time.Until(until)
}

// recordFail 记录一次失败；达到上限则锁定，返回是否触发锁定。
// 触发锁定时清零计数，使锁定期满后重新获得完整尝试次数。
func (g *loginGuard) recordFail(key string, limit, lockMinutes int) (locked bool, remaining time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	g.pruneLocked(now)
	g.fails[key]++
	g.last[key] = now
	if g.fails[key] >= limit {
		until := now.Add(time.Duration(lockMinutes) * time.Minute)
		g.until[key] = until
		delete(g.fails, key)
		return true, time.Until(until)
	}
	return false, 0
}

// reset 成功后清零该键的失败记录与锁定。
func (g *loginGuard) reset(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, key)
	delete(g.until, key)
	delete(g.last, key)
}

// securityPolicy 读取登录安全策略（默认 5 次 / 15 分钟，设置页可调）。
func (s *Server) securityPolicy() (failLimit, lockMinutes int) {
	failLimit, lockMinutes = 5, 15
	if v, ok := s.db.GetSetting("login_fail_limit"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			failLimit = n
		}
	}
	if v, ok := s.db.GetSetting("login_fail_lock_minutes"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			lockMinutes = n
		}
	}
	return failLimit, lockMinutes
}

// clientIP 提取客户端 IP（去掉端口）。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// truncate 截断过长的 User-Agent 等字段。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ---------- 账户信息 ----------

// handleAccount 返回当前账户信息（用户名、创建时间、最近登录）。
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	u, err := s.db.GetUserByName(sess.Username)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	failLimit, lockMin := s.securityPolicy()
	writeJSON(w, http.StatusOK, map[string]any{
		"username":      u.Username,
		"created_at":    u.CreatedAt,
		"last_login_at": u.LastLoginAt,
		"security": map[string]any{
			"fail_limit":          failLimit,
			"lock_minutes":        lockMin,
			"session_max_age_h":   24, // 普通登录 24 小时；勾选「记住我」则为 30 天（720 小时）
			"remember_max_age_h":  30 * 24,
			"current_session_jti": sess.JTI,
		},
	})
}

// handleUsernameChange 修改用户名：校验合法性/唯一性 -> 更新（会话同步）。
func (s *Server) handleUsernameChange(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	var req struct {
		NewUsername string `json:"new_username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	name := strings.TrimSpace(req.NewUsername)
	if len(name) < 3 || len(name) > 32 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "用户名需为 3-32 个字符"})
		return
	}
	if strings.ContainsAny(name, " /\t\n\\\"'") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "用户名不能包含空格或特殊字符"})
		return
	}
	if name == sess.Username {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "新用户名与当前相同"})
		return
	}
	if _, err := s.db.GetUserByName(name); err == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "用户名已被占用"})
		return
	}
	if err := s.db.UpdateUsername(sess.Username, name); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.log.Info("username changed", "from", sess.Username, "to", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": name})
}

// handleAccountPassword 修改密码：校验旧密码 -> 更新 -> 强制其他会话下线。
func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	if len(req.NewPassword) < 6 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "新密码至少 6 位"})
		return
	}
	u, err := s.db.GetUserByName(sess.Username)
	if err != nil || !auth.VerifyPassword(req.OldPassword, u.Salt, u.PasswordHash) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "原密码错误"})
		return
	}
	salt, hash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := s.db.UpdatePassword(u.Username, hash, salt); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// 改密后强制下线除当前会话外的所有会话（主流面板通行策略）
	revoked, _ := s.db.RevokeOtherSessions(u.Username, sess.JTI)
	s.log.Info("password changed, other sessions revoked", "username", u.Username, "revoked", revoked)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked_sessions": revoked})
}

// ---------- 会话管理 ----------

// handleSessionsList 列出当前用户全部活跃会话，标记当前会话。
func (s *Server) handleSessionsList(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	list, err := s.db.ListSessions(sess.Username)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type view struct {
		JTI       string `json:"jti"`
		IP        string `json:"ip"`
		UserAgent string `json:"user_agent"`
		CreatedAt string `json:"created_at"`
		ExpiresAt string `json:"expires_at"`
		Current   bool   `json:"current"`
		Revoked   bool   `json:"revoked"`
	}
	out := []view{}
	for _, s2 := range list {
		out = append(out, view{
			JTI: s2.JTI, IP: s2.IP, UserAgent: s2.UserAgent,
			CreatedAt: s2.CreatedAt, ExpiresAt: s2.ExpiresAt,
			Current: s2.JTI == sess.JTI, Revoked: s2.Revoked,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

// handleSessionRevoke 强制下线指定会话（不允许下线当前会话）。
func (s *Server) handleSessionRevoke(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	var req struct {
		JTI string `json:"jti"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.JTI == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少会话标识"})
		return
	}
	if req.JTI == sess.JTI {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不能下线当前登录会话（请使用退出登录）"})
		return
	}
	if err := s.db.RevokeSessionByJTI(req.JTI); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.log.Info("session revoked", "username", sess.Username, "jti", req.JTI)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSessionsRevokeAll 下线除当前会话外的所有会话。
func (s *Server) handleSessionsRevokeAll(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	n, err := s.db.RevokeOtherSessions(sess.Username, sess.JTI)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}

// ---------- 安全策略 ----------

// handleSecurityGet 返回当前登录安全策略。
func (s *Server) handleSecurityGet(w http.ResponseWriter, r *http.Request) {
	failLimit, lockMin := s.securityPolicy()
	writeJSON(w, http.StatusOK, map[string]any{
		"fail_limit":   failLimit,
		"lock_minutes": lockMin,
	})
}

// handleSecurityPut 保存登录安全策略。
func (s *Server) handleSecurityPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FailLimit   int `json:"fail_limit"`
		LockMinutes int `json:"lock_minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	if req.FailLimit < 1 || req.FailLimit > 100 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "失败次数上限需在 1-100 之间"})
		return
	}
	if req.LockMinutes < 1 || req.LockMinutes > 1440 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "锁定时间需在 1-1440 分钟之间"})
		return
	}
	_ = s.db.SetSetting("login_fail_limit", strconv.Itoa(req.FailLimit))
	_ = s.db.SetSetting("login_fail_lock_minutes", strconv.Itoa(req.LockMinutes))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
