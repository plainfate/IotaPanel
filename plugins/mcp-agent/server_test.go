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

package main

import (
	"bytes"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestLoadTokenDoesNotLogSecret 令牌只在配置页展示，日志里只能出现文件路径。
func TestLoadTokenDoesNotLogSecret(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	tok, err := loadToken(dir)
	if err != nil {
		t.Fatalf("loadToken: %v", err)
	}
	if len(tok) < 16 {
		t.Fatalf("token too short: %q", tok)
	}
	if strings.Contains(buf.String(), tok) {
		t.Fatalf("令牌值不应出现在插件日志里: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "token") {
		t.Fatalf("日志应记录令牌文件路径: %s", buf.String())
	}
	// 已存在的令牌必须复用，否则每次重启都会让客户端配置失效
	again, err := loadToken(dir)
	if err != nil {
		t.Fatalf("loadToken again: %v", err)
	}
	if again != tok {
		t.Fatalf("token should be reused: %q != %q", tok, again)
	}
}

// TestPageHandlerEscapesToken 令牌只注入一次且经过 HTML 转义，不能成为注入点。
func TestPageHandlerEscapesToken(t *testing.T) {
	token := `x"y<script>alert(1)</script>&z`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:54321" // 配置页只服务本机对端
	pageHandler(token)(rec, req)
	body := rec.Body.String()
	if strings.Contains(body, "__TOKEN__") {
		t.Fatalf("占位符没有被替换")
	}
	if strings.Contains(body, token) {
		t.Fatalf("令牌被原样注入，未做 HTML 转义")
	}
	escaped := html.EscapeString(token)
	if got := strings.Count(body, escaped); got != 1 {
		t.Fatalf("转义后的令牌应只出现一次，实际 %d 次", got)
	}
	if ct := rec.Header().Get("Cache-Control"); ct != "no-store" {
		t.Fatalf("含令牌的页面不应被缓存，got %q", ct)
	}
}

// TestPageHandlerRejectsNonLoopback 页面里有明文令牌：绑定被改成 0.0.0.0 时必须靠对端校验挡住外部请求。
func TestPageHandlerRejectsNonLoopback(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "192.168.1.23:51234"
	// 按 newMux 的注册方式套上 middleware，单测和实际接线保持一致
	requireLoopback(pageHandler("testtoken1234567890"))(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("非本机对端应 403，got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "testtoken1234567890") {
		t.Fatalf("403 响应里不能带令牌: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "仅允许本机访问") {
		t.Fatalf("403 应给出中文说明: %s", rec.Body.String())
	}
}

// TestIsLoopbackAddr 覆盖网关代理过来的几种真实对端写法。
func TestIsLoopbackAddr(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:54321", true},
		{"127.0.0.5:80", true},
		{"[::1]:19006", true},
		{"[::ffff:127.0.0.1]:19006", true},
		{"::1", true},
		{"127.0.0.1", true},
		{"192.168.1.2:80", false},
		{"[2001:db8::1]:443", false},
		{"0.0.0.0:80", false},
		{"", false},
		{"localhost:80", false}, // 解析不出 IP 一律按非本机处理
	}
	for _, c := range cases {
		if got := isLoopbackAddr(c.addr); got != c.want {
			t.Fatalf("isLoopbackAddr(%q) = %v, want %v", c.addr, got, c.want)
		}
	}
}

// TestNewMuxLoopbackGating 走真实路由：配置页与 /api/config（读+写）只服务本机，
// /mcp 不受回环限制（它靠 Bearer 令牌鉴权，要被面板网关以外的客户端访问）。
func TestNewMuxLoopbackGating(t *testing.T) {
	token := "testtoken1234567890"
	mux := newMux(token, t.TempDir(), t.TempDir(), Config{EnableRead: true, EnableWrite: true}, nil)

	do := func(method, path, remote, body string, auth bool) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		req.RemoteAddr = remote
		if auth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	const external = "192.168.1.23:51234"

	// 非本机：配置页 + 配置的读与写全部 403，且响应里不能带令牌
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/", ""},
		{"GET", "/api/config", ""},
		{"POST", "/api/config", `{}`},
	} {
		rec := do(c.method, c.path, external, c.body, true)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s 非本机应 403，got %d (%s)", c.method, c.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "仅允许本机访问") {
			t.Fatalf("%s %s 的 403 应给出中文说明: %s", c.method, c.path, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), token) {
			t.Fatalf("%s %s 的 403 响应泄漏了令牌", c.method, c.path)
		}
	}

	// 本机：三种等价的回环写法都要正常放行（IPv4 / IPv6 / IPv4-mapped IPv6）
	for _, remote := range []string{"127.0.0.1:40000", "[::1]:40000", "[::ffff:127.0.0.1]:40000"} {
		rec := do("GET", "/api/config", remote, "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("本机 %s 读配置应 200，got %d (%s)", remote, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "panel_addr") {
			t.Fatalf("本机 %s 应返回 JSON 配置，got %s", remote, rec.Body.String())
		}
		rec = do("POST", "/api/config", remote, `{"panel_addr":"127.0.0.1:8787","enable_read":true,"enable_write":true}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("本机 %s 保存配置应 200，got %d (%s)", remote, rec.Code, rec.Body.String())
		}
	}

	// /mcp 不做回环限制：非本机 + 正确令牌仍然可用
	rec := do("POST", "/mcp", external, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "result") {
		t.Fatalf("/mcp 不应受回环限制，got %d (%s)", rec.Code, rec.Body.String())
	}
	// 但令牌仍然是硬门槛
	rec = do("POST", "/mcp", external, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/mcp 无令牌应 401，got %d", rec.Code)
	}

	// 未注册的 PUT 必须被 ServeMux 挡在方法层（405），绝不能落到 "GET /" 兜底路由上，
	// 否则等于凭空多一个绕过 checkBearer 的写入口
	if rec := do("PUT", "/api/config", external, `{}`, true); rec.Code == http.StatusOK {
		t.Fatalf("未注册的 PUT /api/config 不应成功，got %d", rec.Code)
	}
}

// TestGetMCPDoesNotServeConfigPage 是本次修复的核心回归：
// 网关一旦放开 GET /p/mcp-agent/mcp（0.3.15 就放过），未授权者一次 GET 就能从配置页读到
// Bearer 令牌，再用它 POST /mcp 拿到 plugin_action / run_command。旧实现 `GET /` 是前缀通配，
// 所以这里对「对端=127.0.0.1」即网关来源的情形逐条验证：非 200、且响应体里没有令牌、没有页面。
func TestGetMCPDoesNotServeConfigPage(t *testing.T) {
	token := "testtoken1234567890"
	mux := newMux(token, t.TempDir(), t.TempDir(), Config{EnableRead: true, EnableWrite: true}, nil)

	get := func(path, remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	const loopback = "127.0.0.1:40000" // 面板网关转发过来的对端：requireLoopback 挡不住

	rec := get("/mcp", loopback)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp 应 405（只注册了 POST），got %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Fatalf("GET /mcp 的响应体泄漏了令牌: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "<code") || strings.Contains(strings.ToLower(rec.Body.String()), "<!doctype") {
		t.Fatalf("GET /mcp 的响应体里出现了页面内容: %s", rec.Body.String())
	}
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodPost) {
		t.Fatalf("405 应声明 Allow: POST，got %q", allow)
	}

	// 配置页只允许挂在 "/" 上：其它 GET 路径一律不许 200，更不许吐令牌。
	// 这条断言是给「路由又被写回通配」兜底的——真回退了它会立刻红。
	for _, p := range []string{"/mcp/", "/mcp/x", "/foo", "/index.html", "/api/token"} {
		rec := get(p, loopback)
		if rec.Code == http.StatusOK {
			t.Fatalf("GET %s 不应返回 200（配置页只允许挂 /），body=%s", p, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), token) {
			t.Fatalf("GET %s 的响应体泄漏了令牌: %s", p, rec.Body.String())
		}
	}

	// 非本机对端连配置页都拿不到：requireLoopback 是第二道防线，不能被顺手删掉
	rec = get("/", "192.168.1.23:51234")
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), token) {
		t.Fatalf("非本机 GET / 应 403 且不带令牌，got %d (%s)", rec.Code, rec.Body.String())
	}
}

// TestConfigPageStillWorksAndHidesToken 收紧路由不能把配置页功能收掉：
// GET / 仍是 200 + HTML，令牌仍由后端注入一次，但默认 hidden，必须点「显示」才渲染。
func TestConfigPageStillWorksAndHidesToken(t *testing.T) {
	token := "testtoken1234567890"
	mux := newMux(token, t.TempDir(), t.TempDir(), Config{EnableRead: true, EnableWrite: true}, nil)

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:40000"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("回环 GET / 应 200，got %d (%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("配置页应是 HTML，got %q", ct)
	}
	body := rec.Body.String()
	if strings.Contains(body, "__TOKEN__") {
		t.Fatalf("占位符没有被替换")
	}
	// 令牌只允许出现一次，且那个节点必须带 hidden；旁边还要有掩码占位节点
	if n := strings.Count(body, token); n != 1 {
		t.Fatalf("令牌应只出现一次，实际 %d 次", n)
	}
	if !regexp.MustCompile(`id="token"[^>]*\bhidden\b`).MatchString(body) {
		t.Fatalf("令牌节点必须默认 hidden（默认不显示，点按钮才显示）")
	}
	if !strings.Contains(body, `id="token-masked"`) || !strings.Contains(body, "toggleToken()") {
		t.Fatalf("配置页应有掩码占位与「显示令牌」按钮")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("含令牌的页面不应被缓存，got %q", cc)
	}
}

// TestPostMCPBehavesUnchanged POST /mcp 的鉴权行为必须与修复前完全一致。
func TestPostMCPBehavesUnchanged(t *testing.T) {
	token := "testtoken1234567890"
	mux := newMux(token, t.TempDir(), t.TempDir(), Config{EnableRead: true, EnableWrite: true}, nil)
	post := func(auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.RemoteAddr = "127.0.0.1:40000"
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 Bearer 应 401，got %d", rec.Code)
	}
	if rec := post("wrong-token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误 Bearer 应 401，got %d", rec.Code)
	}
	rec := post(token)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result"`) {
		t.Fatalf("正确 Bearer 应 200 且带 result，got %d (%s)", rec.Code, rec.Body.String())
	}
}
