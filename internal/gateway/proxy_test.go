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

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"iotapanel/internal/plugins"
)

// ---------- 测试替身 ----------

// syncBuffer 是并发安全的日志缓冲：网关的 ErrorHandler 与插件进程回收 goroutine
// 可能同时写日志，直接塞 bytes.Buffer 会数据竞争。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, nil))
}

// fakeStore 只回答「哪些插件已安装」：网关测试不涉及保活策略。
type fakeStore struct{ installed map[string]bool }

func (s fakeStore) IsInstalled(name string) bool    { return s.installed[name] }
func (s fakeStore) IsKeepalive(string) bool         { return false }
func (s fakeStore) SetKeepalive(string, bool) error { return nil }

// ---------- 假插件（真实子进程）----------

// fakePluginEcho 是假插件回吐给测试的「上游视角」：用它断言改写后的请求到底长什么样。
type fakePluginEcho struct {
	Method      string              `json:"method"`
	RequestURI  string              `json:"request_uri"` // 线上原样的 request-target，是路径改写最直接的证据
	Path        string              `json:"path"`
	RawPath     string              `json:"raw_path"`
	EscapedPath string              `json:"escaped_path"`
	RawQuery    string              `json:"raw_query"`
	Host        string              `json:"host"`
	Header      map[string][]string `json:"header"`
}

// TestFakePluginEntry 不是常规用例，而是「假插件」本体：
// 只有被 Manager 当作插件冷启动（环境里带 PLUGIN_PORT）时才监听并发回请求回显，
// 普通 `go test` 运行时直接跳过。
//
// 为什么要起真进程：Gateway 只接受 *plugins.Manager，Runtime 的字段又不导出，
// 于是「网关→上游」这条链路只能靠真实的 Manager.Start 打通；用真实子进程还能顺带
// 守住「脚本改坏了插件拉起逻辑会在这里暴露」。
func TestFakePluginEntry(t *testing.T) {
	portEnv := os.Getenv("PLUGIN_PORT")
	if portEnv == "" {
		t.Skip("仅在作为假插件子进程被拉起时运行")
	}
	port, err := strconv.Atoi(portEnv)
	if err != nil {
		t.Fatalf("PLUGIN_PORT 不是合法端口: %q", portEnv)
	}
	bind := os.Getenv("PLUGIN_BIND")
	if bind == "" {
		bind = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("假插件监听 %s:%d 失败: %v", bind, port, err)
	}

	mux := http.NewServeMux()
	// /__close：关掉监听但让进程继续活着。
	// 这样「插件进程在、端口不再接受连接」的状态可以被构造出来，用于网关 502 用例；
	// 若让进程直接退出，Manager 会 reap 掉 Runtime 并在下一次请求时重新拉起，测不到 502。
	mux.HandleFunc("/__close", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "listener closed")
		_ = ln.Close()
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		echo := fakePluginEcho{
			Method:      r.Method,
			RequestURI:  r.RequestURI,
			Path:        r.URL.Path,
			RawPath:     r.URL.RawPath,
			EscapedPath: r.URL.EscapedPath(),
			RawQuery:    r.URL.RawQuery,
			Host:        r.Host,
			Header:      map[string][]string(r.Header),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(echo)
	})

	srv := &http.Server{Handler: mux}
	_ = srv.Serve(ln) // 监听被 /__close 关掉后返回
	// 用 time.Sleep 而不是 select{}：后者会让运行时的死锁检测判定整进程僵死并 panic 退出。
	for {
		time.Sleep(time.Hour)
	}
}

// exeSuffix 返回当前平台可执行文件后缀。
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// freePort 让内核分配一个空闲端口后立刻释放，交给 Manager 作为（单端口）分配池。
// 不用固定端口是为了不撞上本机真实面板的 19000-19999 插件端口池。
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请空闲端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// copyFile 把测试二进制复制到插件目录（插件入口必须是插件目录内的可执行文件）。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// pluginLogTail 取假插件日志末尾，冷启动失败时用来给出可诊断的原因。
func pluginLogTail(home, name string) string {
	data, err := os.ReadFile(filepath.Join(home, "logs", "plugins", name+".log"))
	if err != nil {
		return "（无插件日志）"
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return strings.Join(lines, " | ")
}

// killFakePlugin 结束假插件进程并等它真的消失。
// Manager.Stop 走的是 SIGTERM + 3 秒优雅窗口，在 Windows 上等于白等 3 秒，所以这里直接终止；
// 但必须等到进程退出后再删临时目录——Windows 上被映射着的可执行文件删不掉，
// t.TempDir 的清理就会以 "directory is not empty" 报成测试失败。
func killFakePlugin(mgr *plugins.Manager, name, home string) {
	if st := mgr.Status(name); st.Running && st.PID > 0 {
		if p, err := os.FindProcess(st.PID); err == nil {
			_ = p.Kill()
			done := make(chan struct{})
			go func() {
				_, _ = p.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := os.RemoveAll(home); err == nil || time.Now().After(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startFakePlugin 装好一个假插件并走真实的 Manager.Start 冷启动它，返回绑定该插件端口的 Manager。
func startFakePlugin(t *testing.T, name string) *plugins.Manager {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "plugins", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建插件目录失败: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败: %v", err)
	}
	entry := "fake-plugin" + exeSuffix()
	if err := copyFile(self, filepath.Join(dir, entry)); err != nil {
		t.Fatalf("复制假插件入口失败: %v", err)
	}
	manifest := "name: " + name + "\n" +
		"title: 网关测试假插件\n" +
		"command: " + entry + "\n" +
		"args:\n" +
		"  - \"-test.run=^TestFakePluginEntry$\"\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("写入 manifest.yaml 失败: %v", err)
	}

	port := freePort(t)
	mgr := plugins.NewManager(home, 0, port, port,
		fakeStore{installed: map[string]bool{name: true}}, testLogger(io.Discard))
	rt, err := mgr.Start(name)
	if err != nil {
		t.Fatalf("冷启动假插件失败: %v（插件日志: %s）", err, pluginLogTail(home, name))
	}
	t.Cleanup(func() { killFakePlugin(mgr, name, home) })
	if rt.Port() != port {
		t.Fatalf("假插件端口 = %d，期望 Manager 使用端口 %d", rt.Port(), port)
	}
	return mgr
}

// decodeEcho 解析假插件回显的上游请求视图。
func decodeEcho(t *testing.T, body []byte) fakePluginEcho {
	t.Helper()
	var echo fakePluginEcho
	if err := json.Unmarshal(body, &echo); err != nil {
		t.Fatalf("解析假插件回显失败: %v（原始响应: %s）", err, body)
	}
	return echo
}

// doGatewayRequest 经网关发出一个请求并读回完整响应体。
func doGatewayRequest(t *testing.T, front *httptest.Server, method, path string, header http.Header) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, front.URL+path, nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatalf("请求网关失败: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应体失败: %v", err)
	}
	return resp.StatusCode, resp.Header, body
}

// ---------- A1：路径改写与转发头 ----------

// TestProxyRewritesPathAndSetsForwardHeaders 守住「/p/<插件>/<路径> 到达上游时前缀被剥掉」，
// 以及 X-Forwarded-Host / X-Panel-Plugin / X-Forwarded-Proto 这三个头必须由网关按事实填写：
// 插件普遍靠它们拼绝对 URL、判断来源；一旦丢掉或填错，插件页面会生成指向网关自身或错误协议的链接。
func TestProxyRewritesPathAndSetsForwardHeaders(t *testing.T) {
	mgr := startFakePlugin(t, "demo")
	front := httptest.NewServer(New(mgr, false, testLogger(io.Discard)))
	defer front.Close()
	originalHost := strings.TrimPrefix(front.URL, "http://")

	code, hdr, body := doGatewayRequest(t, front, http.MethodPost, "/p/demo/api/list?x=1", nil)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（响应体: %s）", code, body)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q，期望由插件自己给出 application/json", ct)
	}

	echo := decodeEcho(t, body)
	if echo.Method != http.MethodPost {
		t.Errorf("上游收到的 method = %q，期望 POST", echo.Method)
	}
	if echo.Path != "/api/list" {
		t.Errorf("上游收到的 path = %q，期望 /api/list", echo.Path)
	}
	if echo.RequestURI != "/api/list?x=1" {
		t.Errorf("上游收到的 request-target = %q，期望 /api/list?x=1", echo.RequestURI)
	}
	if echo.RawQuery != "x=1" {
		t.Errorf("上游收到的 query = %q，期望 x=1", echo.RawQuery)
	}
	if got := echo.Header["X-Forwarded-Host"]; len(got) != 1 || got[0] != originalHost {
		t.Errorf("X-Forwarded-Host = %v，期望 [%s]（原 Host）", got, originalHost)
	}
	if got := echo.Header["X-Panel-Plugin"]; len(got) != 1 || got[0] != "demo" {
		t.Errorf("X-Panel-Plugin = %v，期望 [demo]", got)
	}
	// httptest 下是明文连接，协议必须是 http；曾经用 X-Forwarded-Proto 直传客户端值会让页面以为自己跑在 https。
	if got := echo.Header["X-Forwarded-Proto"]; len(got) != 1 || got[0] != "http" {
		t.Errorf("X-Forwarded-Proto = %v，期望 [http]", got)
	}
}

// TestProxyTrustProxyKeepsInboundProto 守住受信反代模式：只有 trustProxy=true 才沿入站
// X-Forwarded-Proto，否则客户端一个头就能让面板以为自己在 https 后面（影响 cookie/绝对 URL）。
func TestProxyTrustProxyKeepsInboundProto(t *testing.T) {
	mgr := startFakePlugin(t, "demo")
	hdr := http.Header{"X-Forwarded-Proto": {"https"}}
	gotProto := func(front *httptest.Server) string {
		t.Helper()
		code, _, body := doGatewayRequest(t, front, http.MethodGet, "/p/demo/x", hdr)
		if code != http.StatusOK {
			t.Fatalf("状态码 = %d，期望 200（响应体: %s）", code, body)
		}
		return strings.Join(decodeEcho(t, body).Header["X-Forwarded-Proto"], ",")
	}

	direct := httptest.NewServer(New(mgr, false, testLogger(io.Discard)))
	defer direct.Close()
	if got := gotProto(direct); got != "http" {
		t.Errorf("trustProxy=false 时上游 X-Forwarded-Proto = %q，期望客户端伪造值被忽略并回落到 http", got)
	}

	trusted := httptest.NewServer(New(mgr, true, testLogger(io.Discard)))
	defer trusted.Close()
	if got := gotProto(trusted); got != "https" {
		t.Errorf("trustProxy=true 时上游 X-Forwarded-Proto = %q，期望沿用入站值 https", got)
	}
}

// ---------- A2：客户端伪造 X-Forwarded-For ----------

// TestProxyStripsForgedXForwardedFor 守住「客户端自带的 X-Forwarded-For 不能透传」：
// 插件常用它判断「请求是否来自本机」来做免鉴权，头一旦可伪造，等于把插件后门敞开。
// 上游只应看到真实来源（反代自身追加的那一个值）。
func TestProxyStripsForgedXForwardedFor(t *testing.T) {
	mgr := startFakePlugin(t, "demo")
	front := httptest.NewServer(New(mgr, false, testLogger(io.Discard)))
	defer front.Close()

	hdr := http.Header{
		"X-Forwarded-For": {"1.2.3.4"},
		"X-Real-Ip":       {"1.2.3.4"},
	}
	code, _, body := doGatewayRequest(t, front, http.MethodGet, "/p/demo/whoami", hdr)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（响应体: %s）", code, body)
	}
	echo := decodeEcho(t, body)
	got := echo.Header["X-Forwarded-For"]
	if len(got) != 1 {
		t.Fatalf("上游 X-Forwarded-For = %v，期望恰好一个值（真实来源）", got)
	}
	if got[0] != "127.0.0.1" {
		t.Errorf("上游 X-Forwarded-For = %q，期望真实来源 127.0.0.1", got[0])
	}
	for _, v := range got {
		if strings.Contains(v, "1.2.3.4") {
			t.Errorf("客户端伪造的 X-Forwarded-For 被透传给上游: %v", got)
			break
		}
	}
}

// ---------- A3：上游拒绝连接时的 502 ----------

// TestProxyUpstreamRefusedReturnsOpaque502 守住两件事：
//  1. 插件连不上时必须回 502 + JSON（前端要能统一处理），而不是 200 空体或纯文本；
//  2. 响应体里不能出现 dial tcp / connection refused / 127.0.0.1 这类内部细节——
//     网关是对外入口，回错就是免费提供内网拓扑；细节只允许进日志，页面只拿诊断编号去对日志。
func TestProxyUpstreamRefusedReturnsOpaque502(t *testing.T) {
	mgr := startFakePlugin(t, "demo")
	logs := &syncBuffer{}
	gw := New(mgr, false, testLogger(logs))
	front := httptest.NewServer(gw)
	defer front.Close()

	// 先让假插件关掉监听但保持进程存活：这样 Manager 里的 Runtime 仍在，
	// 网关会用同一个端口去连接，得到真实的「连接被拒」。
	pluginPort := mgr.Status("demo").Port
	if pluginPort <= 0 {
		t.Fatalf("插件端口 = %d，期望 > 0", pluginPort)
	}
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(pluginPort) + "/__close")
	if err != nil {
		t.Fatalf("关闭假插件监听失败: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	code, hdr, body := doGatewayRequest(t, front, http.MethodGet, "/p/demo/api/x", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502（响应体: %s）", code, body)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q，期望 application/json", ct)
	}
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("502 响应体不是 JSON: %v（原始响应: %s）", err, body)
	}
	if msg := payload["error"]; msg == "" {
		t.Errorf("502 响应体缺少 error 字段: %s", body)
	}
	text := string(body)
	for _, leak := range []string{"dial tcp", "connection refused", "127.0.0.1", "actively refused"} {
		if strings.Contains(strings.ToLower(text), leak) {
			t.Errorf("502 响应体泄漏了内部细节 %q: %s", leak, text)
		}
	}
	if !strings.Contains(text, "诊断编号") {
		t.Errorf("502 响应体缺少「诊断编号」字样，运维无法据此查日志: %s", text)
	}
	// 细节必须真的落到日志里，否则「诊断编号」就成了空指针。
	if logged := logs.String(); !strings.Contains(logged, "插件网关反代失败") || !strings.Contains(logged, "err=") {
		t.Errorf("反代失败细节没有进日志: %s", logged)
	}
}

// ---------- A4：flushInterval ----------

// TestFlushInterval 守住 SSE / 长轮询的刷帧节奏：
// 只有 -1（收到即刷）才能让页面上的实时输出逐行出现；填 0 会让输出攒成一节一节地跳，
// 这在终端、日志流这类插件上是用户直接可见的「卡顿」。
func TestFlushInterval(t *testing.T) {
	cases := []struct {
		name   string
		target string
		accept string
		want   time.Duration
	}{
		{"SSE 的 Accept 头", "/p/demo/stream", "text/event-stream", -1},
		{"Accept 头里带 SSE 的复合值", "/p/demo/stream", "application/json, text/event-stream", -1},
		{"?stream=1 查询参数", "/p/demo/run?stream=1", "", -1},
		{"?follow=1 查询参数", "/p/demo/log?follow=1", "", -1},
		{"普通请求", "/p/demo/api", "application/json", 0},
		{"普通 HTML 请求", "/p/demo/", "text/html", 0},
		{"stream 参数为空", "/p/demo/api?stream=", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, c.target, nil)
			if c.accept != "" {
				req.Header.Set("Accept", c.accept)
			}
			if got := flushInterval(req); got != c.want {
				t.Errorf("flushInterval(%s, Accept=%q) = %v，期望 %v", c.target, c.accept, got, c.want)
			}
		})
	}
}

// ---------- A5：编码路径的自洽 ----------

// TestProxyEncodedPathStaysConsistent 守住「改写 Path 时上游看到的 request-target 必须
// 是改写后的规范转义形式」这条契约：
// 上游收到的 Path、RawPath、EscapedPath() 与线上的 request-target 必须彼此自洽，
// 且不能再带 /p/<插件> 前缀。只改 Path 而不改 RawPath 会留下一对自相矛盾的
// Path/RawPath（含 %2F、%20 的请求最典型），下游只要按原始转义解释就等于绕过了前缀剥离；
// 这条用例把上游视角钉住，将来若有人把 Director 换成手写版本也不会出现这种错配。
func TestProxyEncodedPathStaysConsistent(t *testing.T) {
	mgr := startFakePlugin(t, "demo")
	front := httptest.NewServer(New(mgr, false, testLogger(io.Discard)))
	defer front.Close()

	cases := []struct {
		name        string
		target      string
		wantPath    string
		wantURI     string
		wantEscaped string
	}{
		{
			// %2F 解码后是路径分隔符：前缀剥离必须基于解码后的 Path，且不能再把原始转义带上去
			name:        "含 %2F 的路径",
			target:      "/p/demo/a%2Fb",
			wantPath:    "/a/b",
			wantURI:     "/a/b",
			wantEscaped: "/a/b",
		},
		{
			// 需要转义的字符：上游必须收到重新转义后的形式，而不是网络上的原样字节
			name:        "含 %20 的路径",
			target:      "/p/demo/a%20b",
			wantPath:    "/a b",
			wantURI:     "/a%20b",
			wantEscaped: "/a%20b",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, _, body := doGatewayRequest(t, front, http.MethodGet, c.target, nil)
			if code != http.StatusOK {
				t.Fatalf("状态码 = %d，期望 200（响应体: %s）", code, body)
			}
			echo := decodeEcho(t, body)
			if echo.Path != c.wantPath {
				t.Errorf("上游 path = %q，期望 %q", echo.Path, c.wantPath)
			}
			if echo.RequestURI != c.wantURI {
				t.Errorf("上游 request-target = %q，期望 %q", echo.RequestURI, c.wantURI)
			}
			if echo.EscapedPath != c.wantEscaped {
				t.Errorf("上游 EscapedPath() = %q，期望 %q", echo.EscapedPath, c.wantEscaped)
			}
			// Path 与 RawPath 必须自洽：RawPath 要么为空（规范转义），要么就是 Path 的转义形式。
			if echo.RawPath != "" {
				u := url.URL{Path: echo.Path, RawPath: echo.RawPath}
				if u.EscapedPath() != c.wantEscaped {
					t.Errorf("上游 RawPath = %q 与 path = %q 不自洽（EscapedPath = %q，期望 %q）",
						echo.RawPath, echo.Path, u.EscapedPath(), c.wantEscaped)
				}
			}
			if strings.Contains(echo.RequestURI, "/p/demo") {
				t.Errorf("上游 request-target = %q 仍带着网关前缀", echo.RequestURI)
			}
		})
	}
}

// ---------- 错误分支 ----------

// TestProxyMissingPluginNameReturns404 守住「/p/ 后面没有插件名」时不要静默往下转发：
// 旧式实现会把空名字拼成一个不存在的地址，最终变成吓人的 502。
func TestProxyMissingPluginNameReturns404(t *testing.T) {
	gw := New(plugins.NewManager(t.TempDir(), 0, 1, 1, fakeStore{installed: map[string]bool{}}, testLogger(io.Discard)),
		false, testLogger(io.Discard))
	front := httptest.NewServer(gw)
	defer front.Close()

	for _, target := range []string{"/p/", "/p"} {
		code, hdr, body := doGatewayRequest(t, front, http.MethodGet, target, nil)
		if code != http.StatusNotFound {
			t.Errorf("%s 状态码 = %d，期望 404（响应体: %s）", target, code, body)
		}
		if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s Content-Type = %q，期望 application/json", target, ct)
		}
		if !strings.Contains(string(body), "缺少插件名") {
			t.Errorf("%s 响应体 = %s，期望提示缺少插件名", target, body)
		}
	}
}

// TestProxyPluginStartFailureReturns502 守住冷启动失败（插件未安装 / manifest 损坏 /
// 端口池耗尽）时的行为：502 + JSON，而不是 panic 或挂死。
func TestProxyPluginStartFailureReturns502(t *testing.T) {
	gw := New(plugins.NewManager(t.TempDir(), 0, 1, 1, fakeStore{installed: map[string]bool{}}, testLogger(io.Discard)),
		false, testLogger(io.Discard))
	front := httptest.NewServer(gw)
	defer front.Close()

	code, _, body := doGatewayRequest(t, front, http.MethodGet, "/p/ghost/x", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502（响应体: %s）", code, body)
	}
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("502 响应体不是 JSON: %v（原始响应: %s）", err, body)
	}
	if !strings.Contains(payload["error"], "ghost") {
		t.Errorf("502 响应体 = %q，期望带上插件名便于排查", payload["error"])
	}
}

// TestProxyStartFailureHidesHomePath 守住启动失败文案里的路径脱敏：
// 冷启动失败的原因常是「读取 <安装目录>/plugins/<名>/manifest.yaml 失败」加插件日志尾部，
// 其中带着安装目录的绝对路径。这类信息对请求方毫无用处，却顺手告知了面板装在哪、以什么布局装，
// 所以对外只允许相对形态。sanitize 一旦被删掉，这条用例就会把绝对路径暴露出来。
func TestProxyStartFailureHidesHomePath(t *testing.T) {
	home := t.TempDir()
	// 声明「已安装」但目录里没有 manifest.yaml：Start 一定会带着含绝对路径的错误返回。
	mgr := plugins.NewManager(home, 0, 19000, 19999,
		fakeStore{installed: map[string]bool{"demo": true}}, testLogger(io.Discard))
	front := httptest.NewServer(New(mgr, false, testLogger(io.Discard)))
	defer front.Close()

	code, _, body := doGatewayRequest(t, front, http.MethodGet, "/p/demo/x", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 502（响应体: %s）", code, body)
	}
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("502 响应体不是 JSON: %v（原始响应: %s）", err, body)
	}
	msg := payload["error"]
	if strings.Contains(msg, home) {
		t.Errorf("502 文案泄漏了安装目录绝对路径 %q: %s", home, msg)
	}
	if !strings.Contains(msg, "manifest") {
		t.Errorf("502 文案 = %q，期望保留可诊断的相对路径信息（含 manifest）", msg)
	}
}
