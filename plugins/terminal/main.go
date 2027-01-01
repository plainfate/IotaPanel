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

// 网页终端插件（Linux / macOS）。
//
// 轻量设计：xterm.js 前端 + WebSocket + PTY（伪终端），
// 一个连接一个 goroutine，无轮询。由面板核心按需冷启动。
//
// 平台：github.com/creack/pty 只能在 Unix 上工作，因此 PTY 相关代码放在
// term_unix.go（//go:build !windows）；Windows 下由 term_windows.go 提供
// 编译得过、运行时明确返回 501 的降级实现，保证 GOOS=windows 也能构建。
//
// 安全：默认只监听 127.0.0.1，必须通过面板网关（登录后）访问。
package main

import (
	"embed"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed web
var webFS embed.FS

// pluginName 本插件名，必须与 manifest.yaml 的 name 字段一致。
//
// 面板网关转发请求时会【覆盖写入】X-Panel-Plugin 头（值为插件名），
// 客户端自己带的值会被网关改写，因此该头可以用来判定
// 「请求是否确实经过面板网关」，是 Origin 校验的可信依据。
const pluginName = "terminal"

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// 终端页面经面板网关 iframe 嵌入，Origin 必须与面板同源；
	// 无 Origin 时也必须由网关转发。防止插件暴露 0.0.0.0 时被任意网站裸连（CSWSH）。
	CheckOrigin: checkOrigin,
}

// checkOrigin 校验 WebSocket 握手来源，防止跨站 WebSocket 劫持（CSWSH）。
//
// 旧实现有两个缺陷：Origin 为空时无条件放行（非浏览器客户端可绕过同源检查），
// 且 X-Forwarded-Host 直接采信客户端自带的头（可伪造）。
//
// 现在的判定顺序：
//  1. X-Panel-Plugin 必须存在且等于本插件名，否则说明请求没经过面板网关
//     （直连插件端口），一律拒绝 —— Origin 为空的场景同样要过这一关；
//  2. 网关背书后，用网关注入的 X-Forwarded-Host 比对 Origin 的 host:port，
//     网关未提供时退回 r.Host；
//  3. Origin 为空且已通过第 1 步时放行（非浏览器客户端，来源已由网关确认）。
func checkOrigin(r *http.Request) bool {
	if !fromGateway(r) {
		log.Printf("[terminal] 拒绝非网关来源的 WebSocket 握手: remote=%s origin=%q",
			r.RemoteAddr, r.Header.Get("Origin"))
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	return strings.EqualFold(u.Host, host)
}

// fromGateway 判断请求是否由面板网关转发而来
func fromGateway(r *http.Request) bool {
	return r.Header.Get("X-Panel-Plugin") == pluginName
}

func main() {
	port := os.Getenv("PLUGIN_PORT")
	bind := envOr("PLUGIN_BIND", "127.0.0.1")
	if port == "" {
		port = "19004" // 手动运行时使用默认端口
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handleStatic)
	mux.HandleFunc("GET /api/info", handleInfo) // 平台能力探测（降级提示用）
	mux.HandleFunc("GET /ws", handleWS)

	addr := bind + ":" + port
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		server.Close()
	}()
	log.Printf("[terminal] listening on %s（平台支持: %v）", addr, platformTermSupported)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// handleInfo 返回平台能力：前端据此在 Windows 等平台直接展示「暂不支持」，
// 而不是等 WebSocket 握手失败后给用户一个含糊的错误。
func handleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"supported": platformTermSupported,
		"reason":    platformTermReason,
	})
}

// handleStatic 服务内嵌静态资源：/ 返回页面，其余按路径返回 lib/ 等资源。
func handleStatic(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" {
		p = "index.html"
	}
	data, err := webFS.ReadFile("web/" + p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mimeType(p))
	w.Write(data)
}

// mimeType 按扩展名返回 Content-Type。
func mimeType(name string) string {
	switch {
	case strings.HasSuffix(name, ".js"):
		return "application/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".css"):
		return "text/css; charset=utf-8"
	case strings.HasSuffix(name, ".html"):
		return "text/html; charset=utf-8"
	case strings.HasSuffix(name, ".woff2"):
		return "font/woff2"
	case strings.HasSuffix(name, ".png"):
		return "image/png"
	case strings.HasSuffix(name, ".svg"):
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

// allowedShellEnv 允许透传给交互式 shell 的环境变量白名单。
//
// 插件进程由面板核心拉起，环境里带着面板自身的配置（JWT_SECRET、数据库口令等）。
// 若像旧实现那样 append(os.Environ(), ...) 整体继承，等于把面板密钥交给终端里的
// 任意命令（一句话 `env` 就能看到），因此改为白名单：只给 shell 运行必需的最小集合。
var allowedShellEnv = []string{
	"PATH", "HOME", "TERM", "LANG", "LC_ALL", "LC_CTYPE",
	"SHELL", "USER", "LOGNAME", "PWD", "TZ", "TMPDIR",
}

// defaultShellEnv 白名单变量缺失时的兜底值，保证 shell 可用
var defaultShellEnv = map[string]string{
	"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"TERM": "xterm-256color",
	"LANG": "C.UTF-8",
}

// defaultHome 解析 shell 的默认家目录。
//
// 面板以 systemd 服务运行时通常没有 HOME 环境变量，os.UserHomeDir() 会失败。
// 旧实现此时返回空串，shell 就继承了插件进程的工作目录（plugins/terminal），
// 于是终端默认落在插件目录而不是 /root。这里按当前系统用户的家目录兜底，
// 仍找不到时才退回空串（由调用方决定继承当前目录）。
func defaultHome() string {
	var candidates []string
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		candidates = append(candidates, h)
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		candidates = append(candidates, u.HomeDir)
	}
	if runtime.GOOS != "windows" {
		// 面板服务以 root 运行的常见情况；user.Current 不可用时仍能落到 /root。
		candidates = append(candidates, "/root")
	}
	for _, h := range candidates {
		if st, err := os.Stat(h); err == nil && st.IsDir() {
			return h
		}
	}
	return ""
}

// buildShellEnv 按白名单构造子进程环境变量（绝不透传 JWT_SECRET 等敏感项）
func buildShellEnv() []string {
	env := make([]string, 0, len(allowedShellEnv))
	seen := make(map[string]bool, len(allowedShellEnv))
	for _, key := range allowedShellEnv {
		v, ok := os.LookupEnv(key)
		// HOME 缺失时用解析出的家目录兜底，保证 shell 与终端工作目录一致。
		if key == "HOME" && (!ok || v == "") {
			v = defaultHome()
		}
		// TERM=dumb 等同「没有终端能力」：xterm.js 与部分交互程序在 dumb 下会退化，
		// 此时按缺失处理，给 xterm-256color 兜底（从 dumb 终端里手动拉起插件也会受益）。
		if !ok || v == "" || (key == "TERM" && v == "dumb") {
			v = defaultShellEnv[key] // 兜底：没有则给默认值
		}
		if v == "" {
			continue
		}
		env = append(env, key+"="+v)
		seen[key] = true
	}
	// TERM 必须存在，否则 xterm.js 与部分程序会退化成 dumb 终端
	if !seen["TERM"] {
		env = append(env, "TERM=xterm-256color")
	}
	return env
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
