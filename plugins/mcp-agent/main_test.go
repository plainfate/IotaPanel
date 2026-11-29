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
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestCallToolGating 验证工具权限开关：enable_read / enable_write / allow_shell。
func TestCallToolGating(t *testing.T) {
	home := t.TempDir()
	cfg := Config{EnableRead: false, EnableWrite: false, AllowShell: false}

	if _, err := callTool("get_status", map[string]any{}, home, cfg, nil); err == nil || !strings.Contains(err.Error(), "只读工具已关闭") {
		t.Fatalf("read tool should be gated: %v", err)
	}
	if _, err := callTool("plugin_action", map[string]any{"plugin": "x", "action": "start"}, home, cfg, nil); err == nil || !strings.Contains(err.Error(), "写操作已关闭") {
		t.Fatalf("write tool should be gated: %v", err)
	}
	if _, err := callTool("run_command", map[string]any{"command": "echo hi"}, home, cfg, nil); err == nil || !strings.Contains(err.Error(), "run_command 未启用") {
		t.Fatalf("shell tool should be gated: %v", err)
	}

	cfg = Config{EnableRead: true, EnableWrite: true, AllowShell: true}
	if _, err := callTool("get_status", map[string]any{}, home, cfg, nil); err != nil {
		t.Fatalf("read tool should work: %v", err)
	}
	out, err := callTool("run_command", map[string]any{"command": "echo hi"}, home, cfg, nil)
	if err != nil || !strings.Contains(out, "hi") {
		t.Fatalf("run_command should work: %q %v", out, err)
	}
}

// TestMCPDispatch 验证 MCP 协议分发：令牌校验 / tools/list / 未知方法。
func TestMCPDispatch(t *testing.T) {
	token := "testtoken1234567890"
	home := t.TempDir()
	cfg := Config{EnableRead: true, EnableWrite: true}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mcpHandler(w, r, token, home, cfg, nil) })

	// 错误令牌 → 401
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token should 401, got %d", rec.Code)
	}

	// tools/list → 包含全部工具
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	for _, want := range []string{"get_status", "list_plugins", "get_logs", "get_metrics", "plugin_action", "run_command"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("tools/list missing %q: %s", want, rec.Body.String())
		}
	}

	// 未知方法 → JSON-RPC 错误码
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"nope"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "-32601") {
		t.Fatalf("unknown method should return -32601: %s", rec.Body.String())
	}
}

// TestLoadTokenDoesNotLogSecret 令牌只在配置页展示，日志里只能出现文件路径。
func TestLoadTokenDoesNotLogSecret(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	tok := loadToken(dir)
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
	if again := loadToken(dir); again != tok {
		t.Fatalf("token should be reused: %q != %q", tok, again)
	}
}

// TestCappedBufferTruncates 输出上限：超出部分丢弃并标记截断，但不能让子进程收到短写。
func TestCappedBufferTruncates(t *testing.T) {
	b := &cappedBuffer{max: 8}
	if n, err := b.Write([]byte("0123456789")); err != nil || n != 10 {
		t.Fatalf("Write should report full length, got n=%d err=%v", n, err)
	}
	if b.buf.String() != "01234567" || !b.truncated {
		t.Fatalf("buffer should keep first 8 bytes, got %q truncated=%v", b.buf.String(), b.truncated)
	}
	if n, err := b.Write([]byte("abc")); err != nil || n != 3 {
		t.Fatalf("write past cap should still succeed, got n=%d err=%v", n, err)
	}
	if b.buf.Len() != 8 {
		t.Fatalf("buffer must not grow past cap, len=%d", b.buf.Len())
	}
}

// TestRunOutputTimeout 卡死的命令必须被超时杀掉，否则插件进程会被拖住。
func TestRunOutputTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/c", "ping -n 6 127.0.0.1 >nul")
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", "sleep 5")
	}
	start := time.Now()
	_, err := runOutput(ctx, cmd)
	if err == nil || !strings.Contains(err.Error(), "命令超时") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("timeout not enforced, took %s", d)
	}
}

// TestShellCommandPlatform 按平台选 shell：Windows 没有 sh，必须落到 cmd。
func TestShellCommandPlatform(t *testing.T) {
	cmd := shellCommand(context.Background(), "echo hi")
	want := "sh"
	if runtime.GOOS == "windows" {
		want = "cmd"
	}
	if base := strings.ToLower(filepath.Base(cmd.Path)); !strings.Contains(base, want) {
		t.Fatalf("unexpected shell %q for %s", base, runtime.GOOS)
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

// TestGetStatusWarnsOnBrokenData 面板数据解析失败要有清晰告警，不能静默当 0。
func TestGetStatusWarnsOnBrokenData(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "data", "panel.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 合法 JSON 但不是对象：同样应报解析失败，而不是得到一个「0 个插件在跑」的假象
	if err := os.WriteFile(filepath.Join(home, "etc", "port-map.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := callTool("get_status", map[string]any{}, home, Config{EnableRead: true}, nil)
	if err != nil {
		t.Fatalf("get_status should not fail hard: %v", err)
	}
	for _, want := range []string{"panel.json", "port-map.json", "解析"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output should mention %q: %s", want, out)
		}
	}
}

// TestReadLogTail 日志只按尾部定长读取：大文件不能整读，缺文件要给友好提示。
func TestReadLogTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.log")

	// 文件不存在：正常状态（还没写过日志），返回说明而不是内部错误
	out, err := readLogTail(path, 80)
	if err != nil || !strings.Contains(out, "尚不存在") {
		t.Fatalf("缺文件应返回友好提示，got %q err=%v", out, err)
	}

	// 小文件：全部返回，末尾换行不带进结果
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = readLogTail(path, 80)
	if err != nil || out != "a\nb\nc" {
		t.Fatalf("小文件应整份返回，got %q err=%v", out, err)
	}

	// 空文件：同样是「还没写过日志」
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err = readLogTail(path, 80); err != nil || !strings.Contains(out, "为空") {
		t.Fatalf("空文件应返回友好提示，got %q err=%v", out, err)
	}

	// 大文件（> maxLogTailBytes）：只返回最后 want 行，且不含被截断的残行
	var big bytes.Buffer
	const total = 20000
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&big, "line-%06d-%s\n", i, strings.Repeat("x", 40))
	}
	if int64(big.Len()) <= maxLogTailBytes {
		t.Fatalf("测试数据必须超过 %d 字节，实际 %d", maxLogTailBytes, big.Len())
	}
	if err := os.WriteFile(path, big.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = readLogTail(path, 80)
	if err != nil {
		t.Fatalf("读大文件失败: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 80 {
		t.Fatalf("应返回 80 行，实际 %d 行", len(lines))
	}
	wantLast := fmt.Sprintf("line-%06d-%s", total, strings.Repeat("x", 40))
	if lines[len(lines)-1] != wantLast {
		t.Fatalf("最后一行应是 %q，实际 %q", wantLast, lines[len(lines)-1])
	}
	wantFirst := fmt.Sprintf("line-%06d-%s", total-79, strings.Repeat("x", 40))
	if lines[0] != wantFirst {
		t.Fatalf("首行应是 %q，实际 %q", wantFirst, lines[0])
	}
	if strings.Contains(out, "line-000001-") {
		t.Fatalf("不应读到文件开头的内容")
	}
	// lines 参数非法时退回默认 80 行
	out, err = readLogTail(path, 0)
	if err != nil || len(strings.Split(out, "\n")) != 80 {
		t.Fatalf("lines<=0 应退回默认值，got %d 行 err=%v", len(strings.Split(out, "\n")), err)
	}
}

// TestGetLogsFriendlyWhenMissing get_logs 在日志还没生成时不能报内部错误。
func TestGetLogsFriendlyWhenMissing(t *testing.T) {
	home := t.TempDir()
	out, err := callTool("get_logs", map[string]any{}, home, Config{EnableRead: true}, nil)
	if err != nil {
		t.Fatalf("日志不存在不应报错: %v", err)
	}
	if !strings.Contains(out, "尚不存在") || strings.Contains(out, home) {
		t.Fatalf("应给出友好提示且不带绝对路径: %q", out)
	}

	if err := os.MkdirAll(filepath.Join(home, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "logs", "panel.log"), []byte("l1\nl2\nl3\nl4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = callTool("get_logs", map[string]any{"lines": float64(2)}, home, Config{EnableRead: true}, nil)
	if err != nil || out != "l3\nl4" {
		t.Fatalf("应只返回最后 2 行，got %q err=%v", out, err)
	}
}

// TestTrimHomePath 对外的错误串里不能出现 PANEL_HOME 绝对路径。
func TestTrimHomePath(t *testing.T) {
	home := filepath.Join(string(filepath.Separator)+"srv", "panel")
	abs := filepath.Join(home, "etc", "panel.json")
	got := trimHomePath(home, "读取失败: open "+abs+": permission denied")
	if strings.Contains(got, home) {
		t.Fatalf("仍包含 PANEL_HOME: %s", got)
	}
	if !strings.Contains(got, filepath.Join("etc", "panel.json")) {
		t.Fatalf("应保留相对路径 etc/panel.json: %s", got)
	}
	// 正斜杠写法（手填 PANEL_HOME）同样要裁掉
	if got := trimHomePath("/srv/panel", "open /srv/panel/logs/panel.log: denied"); strings.Contains(got, "/srv/panel") {
		t.Fatalf("正斜杠写法也应裁剪: %s", got)
	}
	// 末尾裸路径（例如「请先在 /srv/panel 配置」）
	if got := trimHomePath("/srv/panel", "请先在 /srv/panel"); strings.Contains(got, "/srv/panel") {
		t.Fatalf("裸路径也应裁剪: %s", got)
	}
	// 同级目录不能被误裁
	if got := trimHomePath("/srv/panel", "/srv/panel2/x"); got != "/srv/panel2/x" {
		t.Fatalf("同级目录被误裁: %s", got)
	}
	// 边界输入不能 panic
	if got := trimHomePath("", "x"); got != "x" {
		t.Fatalf("空 home 应原样返回: %q", got)
	}
	if got := trimHomePath("/srv/panel", ""); got != "" {
		t.Fatalf("空串应原样返回: %q", got)
	}
}

// TestMCPErrorDoesNotLeakHomePath 工具报错经 MCP 返回时必须是相对路径（完整路径只进插件日志）。
func TestMCPErrorDoesNotLeakHomePath(t *testing.T) {
	token := "testtoken1234567890"
	home := t.TempDir() // 故意不建 plugins 目录，让 list_plugins 报错
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list_plugins","arguments":{}}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mcpHandler(rec, req, token, home, Config{EnableRead: true, EnableWrite: true}, nil)

	var resp struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.Error.Code != -32602 {
		t.Fatalf("应返回 -32602，got %d (%s)", resp.Error.Code, rec.Body.String())
	}
	if strings.Contains(resp.Error.Message, home) {
		t.Fatalf("错误信息泄漏了 PANEL_HOME: %s", resp.Error.Message)
	}
	if !strings.Contains(resp.Error.Message, "plugins") {
		t.Fatalf("错误信息应保留相对路径片段: %s", resp.Error.Message)
	}
}

// fakeTransport 注入假面板：只统计 /api/login 次数，无需求真起服务。
type fakeTransport struct {
	mu     sync.Mutex
	logins int
	delay  time.Duration
}

func (f *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/api/login") {
		f.mu.Lock()
		f.logins++
		n := f.logins
		f.mu.Unlock()
		// 放慢登录，制造「多个 goroutine 同时发现没有 cookie」的窗口，
		// 没有互斥时这里会打出 n 次登录
		time.Sleep(f.delay)
		h := http.Header{}
		h.Set("Set-Cookie", fmt.Sprintf("mp_session=tok-%d; Path=/", n))
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
}

func (f *fakeTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins
}

// TestPanelClientConcurrentCookie 20 个并发请求只允许登录一次；-race 下不得报竞态。
func TestPanelClientConcurrentCookie(t *testing.T) {
	ft := &fakeTransport{delay: 20 * time.Millisecond}
	pc := &panelClient{addr: "127.0.0.1:8787", user: "admin", pass: "pw", client: &http.Client{Transport: ft}}

	const n = 20
	runAll := func(stale string) {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, err := pc.session(stale)
				if err != nil {
					t.Errorf("session(%q): %v", stale, err)
					return
				}
				if c == "" || c == stale {
					t.Errorf("session(%q) 应返回新 cookie，got %q", stale, c)
				}
			}()
		}
		close(start)
		wg.Wait()
	}

	runAll("")
	if got := ft.count(); got != 1 {
		t.Fatalf("%d 个并发请求只应登录一次，实际 %d 次", n, got)
	}

	// cookie 失效（401 后带旧值重登）：同样只允许一个 goroutine 真正登录
	stale, err := pc.session("")
	if err != nil {
		t.Fatalf("取当前 cookie 失败: %v", err)
	}
	runAll(stale)
	if got := ft.count(); got != 2 {
		t.Fatalf("cookie 失效后应只重登一次（累计 2 次），实际 %d 次", got)
	}
}

// TestPrepareCommandWiresKill ctx 到期必须走「杀整棵进程树」，不能退回只杀 shell。
func TestPrepareCommandWiresKill(t *testing.T) {
	cmd := shellCommand(context.Background(), "echo hi")
	prepareCommand(cmd)
	if cmd.Cancel == nil {
		t.Fatalf("prepareCommand 必须接管 ctx 取消后的进程回收")
	}
	// 尚无进程时调用不能 panic（超时可能早于 Start，或 Start 失败）
	killCommandTree(cmd)
}
