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
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"iotapanel/internal/auth"
	"iotapanel/internal/config"
	"iotapanel/internal/db"
	"iotapanel/internal/plugins"
)

// newTestServer 构造一个使用临时目录的最小可用 Server。
func newTestServer(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	home := t.TempDir()
	database, err := db.Open(home)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	cfg := &config.Config{
		Home:        home,
		ListenAddr:  "127.0.0.1:0",
		JWTSecret:   "test-secret-for-unit-tests",
		SetupToken:  "setup-token-for-tests",
		IdleTimeout: time.Minute,
		PortLo:      19300,
		PortHi:      19310,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := plugins.NewManager(home, cfg.IdleTimeout, cfg.PortLo, cfg.PortHi, database, logger)
	return NewServer(cfg, database, mgr, logger), database
}

// doReq 发一个请求并返回响应。
func doReq(t *testing.T, h http.Handler, method, target string, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// TestSetupRequiresToken 验证「未初始化时，向导关键接口必须持有令牌通行证」。
// 这是修复「公网可抢先建号夺权」的核心回归测试。
func TestSetupRequiresToken(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.Handler()

	cases := []struct {
		method string
		target string
		body   string
	}{
		{"POST", "/api/setup/start", `{"username":"attacker","password":"Pwned12345","plugins":[]}`},
		{"GET", "/api/setup/status", ""},
		{"GET", "/api/store", ""},
	}
	for _, c := range cases {
		w := doReq(t, h, c.method, c.target, c.body)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 无令牌时应返回 401，实际 %d，响应体: %s", c.method, c.target, w.Code, w.Body.String())
		}
	}

	// state 是公开的（只报告是否已初始化，不含敏感信息）
	w := doReq(t, h, "GET", "/api/setup/state", "")
	if w.Code != http.StatusOK {
		t.Errorf("GET /api/setup/state 应公开返回 200，实际 %d", w.Code)
	}
}

// TestSetupVerify flow：错误令牌被拒、正确令牌换到通行证、随后可完成初始化、完成后令牌失效。
func TestSetupVerifyFlow(t *testing.T) {
	s, database := newTestServer(t)
	h := s.Handler()

	// 1. 错误令牌
	w := doReq(t, h, "POST", "/api/setup/verify", `{"token":"wrong-token"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应返回 401，实际 %d", w.Code)
	}

	// 2. 正确令牌 → 拿到通行证 cookie
	w = doReq(t, h, "POST", "/api/setup/verify", `{"token":"setup-token-for-tests"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("正确令牌应返回 200，实际 %d，响应: %s", w.Code, w.Body.String())
	}
	var pass *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == setupCookieName {
			pass = c
		}
	}
	if pass == nil {
		t.Fatal("未签发向导通行证 cookie")
	}
	if !pass.HttpOnly {
		t.Error("通行证 cookie 必须是 HttpOnly")
	}
	// cookie 内不得是明文令牌
	if strings.Contains(pass.Value, "setup-token-for-tests") {
		t.Error("通行证 cookie 不应包含明文令牌")
	}

	// 3. 带通行证提交初始化
	w = doReq(t, h, "POST", "/api/setup/start",
		`{"username":"admin","password":"StrongPass123","plugins":[]}`, pass)
	if w.Code != http.StatusAccepted {
		t.Fatalf("带通行证应接受初始化（202），实际 %d，响应: %s", w.Code, w.Body.String())
	}

	// 4. 等待后台建号完成。
	// PBKDF2 60 万次在 -race 下会慢很多，轮询上限给足（30 秒），避免把慢机器误判成失败。
	created := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := database.HasAdmin(); ok {
			created = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !created {
		t.Fatal("初始化未能在预期时间内创建管理员")
	}

	// 5. 初始化完成后：令牌与通行证同时失效
	w = doReq(t, h, "POST", "/api/setup/verify", `{"token":"setup-token-for-tests"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("初始化完成后 verify 应返回 400（面板已初始化），实际 %d", w.Code)
	}
	// 明细进度接口回到「需通行证」：建号后通行证已失效，因此必须被拒（否则会泄露插件名）。
	w = doReq(t, h, "GET", "/api/setup/status", "", pass)
	if w.Code != http.StatusBadRequest {
		t.Errorf("初始化完成后 status 应拒绝（通行证已失效），实际 %d", w.Code)
	}
	// 但前端仍需要一个不泄细节的公开信号来判断「可以跳登录页了」。
	w = doReq(t, h, "GET", "/api/setup/progress", "")
	if w.Code != http.StatusOK {
		t.Fatalf("公开进度接口应可用，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"complete":true`) {
		t.Errorf("progress 应报告 complete=true，实际: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "安装") || strings.Contains(w.Body.String(), "plugin") {
		t.Errorf("公开进度接口不得泄露插件名/步骤细节，实际: %s", w.Body.String())
	}
	w = doReq(t, h, "POST", "/api/setup/start",
		`{"username":"admin2","password":"StrongPass123","plugins":[]}`, pass)
	if w.Code != http.StatusBadRequest {
		t.Errorf("初始化完成后 start 必须被拒（400），实际 %d", w.Code)
	}
}

// loginAsAdmin 建管理员并登录，返回会话 cookie。
func loginAsAdmin(t *testing.T, h http.Handler, database *db.DB) *http.Cookie {
	t.Helper()
	salt, hash, err := auth.HashPassword("StrongPass123")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.CreateUser(db.User{Username: "admin", PasswordHash: hash, Salt: salt, CreatedAt: db.Now()}); err != nil {
		t.Fatal(err)
	}
	w := doReq(t, h, "POST", "/api/login", `{"username":"admin","password":"StrongPass123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("登录失败: %d %s", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == auth.CookieName {
			return c
		}
	}
	t.Fatal("登录未签发会话 cookie")
	return nil
}

// TestPluginLogRejectsTraversal 验证插件日志接口拒绝路径穿越。
// ServeMux 会把 %2e%2e%2f 还原成 ../，若不校验插件名即可读出 logs 目录之外的文件。
func TestPluginLogRejectsTraversal(t *testing.T) {
	s, database := newTestServer(t)
	h := s.Handler()
	sess := loginAsAdmin(t, h, database)

	// 穿越形态（URL 编码的 ../）必须被拒绝
	for _, p := range []string{
		"/api/plugins/%2e%2e%2f%2e%2e%2fsecret/log",
		"/api/plugins/a%2fb/log",
	} {
		w := doReq(t, h, "GET", p, "", sess)
		if w.Code != http.StatusBadRequest && w.Code != http.StatusNotFound {
			t.Errorf("%s 应被拒绝（400/404），实际 %d，响应: %s", p, w.Code, w.Body.String())
		}
	}
}

// TestIsBlockedAddr 验证 SSRF 防护的地址判定。
func TestIsBlockedAddr(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", true},       // 回环
		{"::1", true},             // 回环 v6
		{"10.1.2.3", true},        // 私网
		{"192.168.1.1", true},     // 私网
		{"172.16.0.9", true},      // 私网
		{"169.254.169.254", true}, // 云元数据
		{"0.0.0.0", true},         // 未指定
		{"224.0.0.1", true},       // 组播
		{"8.8.8.8", false},        // 公网
		{"1.1.1.1", false},        // 公网
		{"2400:3200::1", false},   // 公网 v6
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("测试用例 IP 无法解析: %s", c.ip)
		}
		if got := isBlockedAddr(ip); got != c.want {
			t.Errorf("isBlockedAddr(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
}

// TestInstallURLRejectsBadInput 验证远程安装接口的前置校验（不发起真实网络请求）。
func TestInstallURLRejectsBadInput(t *testing.T) {
	s, database := newTestServer(t)
	h := s.Handler()
	sess := loginAsAdmin(t, h, database)

	cases := []struct{ body, wantSubstr string }{
		{`{}`, "缺少插件包下载地址"},
		{`{"url":"ftp://example.com/p.tar.gz"}`, "仅支持 http/https"},
		// 明文 HTTP 且无哈希：必须拒绝
		{`{"url":"http://example.com/p.tar.gz"}`, "必须提供 SHA256"},
		// 哈希格式错误
		{`{"url":"https://example.com/p.tar.gz","sha256":"abc"}`, "格式不正确"},
	}
	for _, c := range cases {
		w := doReq(t, h, "POST", "/api/store/install-url", c.body, sess)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body=%s 应返回 400，实际 %d", c.body, w.Code)
			continue
		}
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		if !strings.Contains(m["error"], c.wantSubstr) {
			t.Errorf("body=%s 错误信息应含 %q，实际 %q", c.body, c.wantSubstr, m["error"])
		}
	}
}
