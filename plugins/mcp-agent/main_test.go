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

package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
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

// ---- 配置页令牌泄露回归（P0）----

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

// ---- 管理员密码加密落盘（P0）----

// testJWTSecret 与真实面板一致：32 字节 hex（64 字符）。
const testJWTSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// writeTestEnv 造一份面板 .env（真实安装里由面板核心生成，插件只读）。
func writeTestEnv(t *testing.T, home, secret string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "etc", ".env"), []byte("JWT_SECRET="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAdminPasswordEncryptRoundTrip 加密→解密往返，并验证密文形态与失败路径。
func TestAdminPasswordEncryptRoundTrip(t *testing.T) {
	const plain = "p@ss w0rd-中文-!@#$%^&*"
	enc, err := encryptAdminPassword(testJWTSecret, plain)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if strings.Contains(enc, "p@ss") || strings.Contains(enc, "中文") {
		t.Fatalf("密文里出现了明文片段: %s", enc)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("密文必须是 base64: %v", err)
	}
	// nonce(12) + 密文 + tag(16)，空密码也至少 28 字节
	if len(raw) < 12+16 {
		t.Fatalf("密文长度不足（应含 nonce 与 tag），got %d", len(raw))
	}
	got, err := decryptAdminPassword(testJWTSecret, enc)
	if err != nil || got != plain {
		t.Fatalf("往返失败: got %q err=%v", got, err)
	}

	// nonce 随机：同一密码两次加密必须不同（否则密文相等就等价于「密码没变」这一信息）
	if enc2, err := encryptAdminPassword(testJWTSecret, plain); err != nil || enc2 == enc {
		t.Fatalf("nonce 必须随机，两次密文不能相同（err=%v）", err)
	}
	// 换密钥必须解不开，否则密文就等同明文
	if _, err := decryptAdminPassword("another-secret", enc); err == nil {
		t.Fatalf("换 JWT_SECRET 不应能解开旧密文")
	}
	// 篡改任何一个字符都必须被 GCM 拒绝
	tampered := []byte(enc)
	if tampered[0] == 'A' {
		tampered[0] = 'B'
	} else {
		tampered[0] = 'A'
	}
	if _, err := decryptAdminPassword(testJWTSecret, string(tampered)); err == nil {
		t.Fatalf("被篡改的密文不应解得开")
	}
	// 没有 JWT_SECRET：拒绝加密（绝不降级成明文）
	if _, err := encryptAdminPassword("", plain); !errors.Is(err, errNoJWTSecret) {
		t.Fatalf("缺 JWT_SECRET 应返回 errNoJWTSecret，got %v", err)
	}
	if _, err := decryptAdminPassword("", enc); !errors.Is(err, errNoJWTSecret) {
		t.Fatalf("缺 JWT_SECRET 应返回 errNoJWTSecret，got %v", err)
	}
}

// TestLegacyPlaintextPasswordMigratesOnSave 旧格式明文配置：仍能读取并正常工作，
// 保存一次后变成 admin_password_enc，明文字段与明文都从磁盘上消失。
func TestLegacyPlaintextPasswordMigratesOnSave(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	const plain = "OldPlain-Pa55!"
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password: \"" + plain + "\"\nenable_read: true\nenable_write: true\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := loadConfig(home, dir)
	if cfg.AdminPassword != plain {
		t.Fatalf("旧明文配置必须能正常读取，got %q", cfg.AdminPassword)
	}

	// 页面保存时 admin_password 回传空串 = 保持原密码
	if err := saveConfig(home, dir, Config{PanelAddr: cfg.PanelAddr, AdminUser: cfg.AdminUser, EnableRead: true, EnableWrite: true}); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	saved := string(raw)
	if strings.Contains(saved, plain) {
		t.Fatalf("明文密码仍留在磁盘上:\n%s", saved)
	}
	if regexp.MustCompile(`(?m)^admin_password:`).MatchString(saved) {
		t.Fatalf("明文字段 admin_password 应被删除:\n%s", saved)
	}
	if !strings.Contains(saved, "admin_password_enc:") {
		t.Fatalf("应写入加密字段 admin_password_enc:\n%s", saved)
	}
	if cfg2 := loadConfig(home, dir); cfg2.AdminPassword != plain {
		t.Fatalf("迁移后密码必须仍可用，got %q", cfg2.AdminPassword)
	}

	// 再次空密码保存：密文应原样继承（nonce 随机，重加密只会让文件无谓变化）
	before := saved
	if err := saveConfig(home, dir, Config{PanelAddr: cfg.PanelAddr, AdminUser: cfg.AdminUser, EnableRead: true, EnableWrite: true}); err != nil {
		t.Fatalf("二次保存失败: %v", err)
	}
	raw2, _ := os.ReadFile(filepath.Join(dir, configFileName))
	encOf := func(s string) string {
		m := regexp.MustCompile(`(?m)^admin_password_enc: (.+)$`).FindStringSubmatch(s)
		if m == nil {
			t.Fatalf("没找到 admin_password_enc: %s", s)
		}
		return strings.TrimSpace(m[1])
	}
	if encOf(before) != encOf(string(raw2)) {
		t.Fatalf("空密码保存不应重新加密（密文应保持不变）")
	}
}

// TestMigratePlaintextAtStartup 手工改过 config.yaml 的机器不该一直留着明文：启动即迁移。
func TestMigratePlaintextAtStartup(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	const plain = "StartupPlain-Pa55!"
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password: \"" + plain + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	migratePlaintextPassword(home, dir)

	raw, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), plain) || regexp.MustCompile(`(?m)^admin_password:`).MatchString(string(raw)) {
		t.Fatalf("启动迁移后磁盘上仍有明文密码:\n%s", raw)
	}
	if !strings.Contains(string(raw), "admin_password_enc:") {
		t.Fatalf("启动迁移后应有 admin_password_enc:\n%s", raw)
	}
	if cfg := loadConfig(home, dir); cfg.AdminPassword != plain {
		t.Fatalf("迁移后密码必须仍可用，got %q", cfg.AdminPassword)
	}
	// 迁移后再次启动不应改动文件（幂等）
	again, _ := os.ReadFile(filepath.Join(dir, configFileName))
	migratePlaintextPassword(home, dir)
	third, _ := os.ReadFile(filepath.Join(dir, configFileName))
	if string(again) != string(third) {
		t.Fatalf("第二次启动不应再次改动配置")
	}
}

// TestSavePasswordRefusedWithoutJWTSecret 读不到 JWT_SECRET 时必须明确拒绝保存密码：
// 既不静默写明文，也不让密码出现在错误串或日志里。
func TestSavePasswordRefusedWithoutJWTSecret(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir() // 故意没有 etc/.env
	const plain = "NoSecretPa55!"

	var logBuf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(old)

	err := saveConfig(home, dir, Config{PanelAddr: "127.0.0.1:8787", AdminUser: "admin", AdminPassword: plain})
	if err == nil {
		t.Fatalf("没有 JWT_SECRET 时必须拒绝保存管理员密码")
	}
	if !strings.Contains(err.Error(), "JWT_SECRET") {
		t.Fatalf("错误应点明缺少 JWT_SECRET: %v", err)
	}
	if strings.Contains(err.Error(), plain) {
		t.Fatalf("错误串泄漏了明文密码: %v", err)
	}
	if strings.Contains(logBuf.String(), plain) {
		t.Fatalf("日志泄漏了明文密码: %s", logBuf.String())
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, configFileName)); rerr == nil && strings.Contains(string(b), plain) {
		t.Fatalf("拒绝保存后磁盘上不应出现明文密码:\n%s", b)
	}
}

// TestEncryptedConfigWithoutSecretDegrades 加密配置 + 缺 JWT_SECRET：解不出密码可以接受，
// 但必须留下可诊断的日志（不能静默变成「没配密码」）。
func TestEncryptedConfigWithoutSecretDegrades(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir() // 没有 etc/.env
	enc, err := encryptAdminPassword(testJWTSecret, "some-password")
	if err != nil {
		t.Fatal(err)
	}
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password_enc: \"" + enc + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(old)

	cfg := loadConfig(home, dir)
	if cfg.AdminPassword != "" {
		t.Fatalf("缺 JWT_SECRET 时不应解出密码")
	}
	if !strings.Contains(logBuf.String(), "JWT_SECRET") {
		t.Fatalf("降级必须写日志说明原因: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "some-password") {
		t.Fatalf("日志泄漏了密码: %s", logBuf.String())
	}
}

// TestConfigAPIMasksPasswordAndWritesCiphertext 配置 API 契约：读是掩码，写盘是密文，
// 响应体与磁盘都不出现明文密码。
func TestConfigAPIMasksPasswordAndWritesCiphertext(t *testing.T) {
	token := "testtoken1234567890"
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	const plain = "ApiPa55-中文!"
	// 先摆一份旧格式明文配置，模拟线上老机器
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password: \"oldplain\"\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := newMux(token, home, dir, Config{EnableRead: true, EnableWrite: true}, nil)

	call := func(method, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "/api/config", rd)
		req.RemoteAddr = "127.0.0.1:40000"
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	rec := call("GET", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/config 应 200，got %d", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "oldplain") || !strings.Contains(body, `"password_set":true`) {
		t.Fatalf("读配置只能掩码回显，got %s", body)
	}

	rec = call("POST", `{"panel_addr":"127.0.0.1:8787","admin_user":"admin","admin_password":"`+plain+`","enable_read":true,"enable_write":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config 应 200，got %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), plain) {
		t.Fatalf("保存响应泄漏了明文密码: %s", rec.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), plain) || strings.Contains(string(raw), "oldplain") {
		t.Fatalf("磁盘上仍有明文密码:\n%s", raw)
	}
	if !strings.Contains(string(raw), "admin_password_enc:") {
		t.Fatalf("磁盘上应有加密字段:\n%s", raw)
	}
	if rec := call("GET", ""); strings.Contains(rec.Body.String(), plain) {
		t.Fatalf("回读仍泄漏明文: %s", rec.Body.String())
	}
}

// TestSaveConfigRefusesToClobberBrokenFile 现有配置解析不了时不能整份重写：
// 那会把用户手写的字段（很可能就是密码）一起抹掉，比报错更糟。
func TestSaveConfigRefusesToClobberBrokenFile(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	p := filepath.Join(dir, configFileName)
	const broken = "panel_addr: [这行不是合法 yaml\nadmin_password: \"keep-me\"\n"
	if err := os.WriteFile(p, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	err := saveConfig(home, dir, Config{PanelAddr: "127.0.0.1:8787", AdminPassword: "new-pw"})
	if err == nil || !strings.Contains(err.Error(), "无法解析") {
		t.Fatalf("解析不了的旧配置应拒绝覆盖，got %v", err)
	}
	b, rerr := os.ReadFile(p)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(b) != broken {
		t.Fatalf("拒绝保存时不应改动原文件:\n%s", b)
	}
}

// TestConfigStructNeverMarshalsPlaintextPassword 兜底：运行期结构体被拿去 yaml.Marshal 时
// 也不能写出明文密码（yaml 标签是 "-"），防止将来有人加了别的落盘路径又把它漏出去。
func TestConfigStructNeverMarshalsPlaintextPassword(t *testing.T) {
	const plain = "MustNeverAppear-Pa55!"
	b, err := yaml.Marshal(Config{PanelAddr: "127.0.0.1:8787", AdminUser: "admin", AdminPassword: plain})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if strings.Contains(string(b), plain) || strings.Contains(string(b), "password") {
		t.Fatalf("运行期配置不应把密码写进 yaml:\n%s", b)
	}
}
