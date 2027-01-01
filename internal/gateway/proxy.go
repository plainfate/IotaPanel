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

// Package gateway 实现反向代理：把 /p/<插件名>/* 的请求转发到插件进程端口。
package gateway

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"iotapanel/internal/plugins"
)

// 网关与插件之间的时间参数。
const (
	// dialTimeout 建连超时：插件都在本机回环，1 秒都嫌长，3 秒是给「刚冷启动完队列堆积」留的余量
	dialTimeout = 3 * time.Second
	// responseHeaderTimeout 等首字节超时。没有它，插件 accept 了连接却不应答时，
	// 请求与 goroutine 会永久悬挂——HTTP 服务的 ReadHeaderTimeout 管不到这种情形。
	responseHeaderTimeout = 30 * time.Second
)

type Gateway struct {
	mgr        *plugins.Manager
	trustProxy bool
	log        *slog.Logger
	transport  *http.Transport
	reqSeq     atomic.Uint64
}

func New(mgr *plugins.Manager, trustProxy bool, logger *slog.Logger) *Gateway {
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{
		mgr:        mgr,
		trustProxy: trustProxy,
		log:        logger,
		transport: &http.Transport{
			// 插件都在本机回环：绝不走环境里的 HTTP(S)_PROXY，否则一个代理配置就能让插件全挂
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: responseHeaderTimeout,
			ExpectContinueTimeout: time.Second,
		},
	}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/p/")
	name, pluginPath, _ := strings.Cut(rest, "/")
	if name == "" {
		writeError(w, http.StatusNotFound, "缺少插件名")
		return
	}
	if !strings.HasPrefix(pluginPath, "/") {
		pluginPath = "/" + pluginPath
	}

	rt, err := g.mgr.Start(name) // 冷启动：若进程未运行则同步拉起（约 1-2 秒）
	if err != nil {
		// 启动失败要在服务端日志里留一条：用户只看到 502，没有这条日志就无从查起
		g.log.Warn("插件启动失败", "plugin", name, "err", err)
		// 失败原因里会带插件日志尾部（可能含安装目录绝对路径），对外只保留相对形态
		writeError(w, http.StatusBadGateway, g.sanitize(err.Error()))
		return
	}
	// 在途保护：长连接/大文件/长任务期间没有新请求，不能让空闲退出把插件杀掉。
	// 与 UnpinRuntime 成对（defer 保证错误路径也会释放）。
	g.mgr.PinRuntime(rt)
	defer g.mgr.UnpinRuntime(rt)
	g.mgr.Touch(name)

	// 按插件 manifest.bind 连接（支持 0.0.0.0 / 指定网卡 IP 的插件）
	target, err := url.Parse(fmt.Sprintf("http://%s:%d", rt.Bind(), rt.Port()))
	if err != nil {
		writeError(w, http.StatusBadGateway, "插件监听地址无效")
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = g.transport // 复用连接池：每请求新建 Transport 会不断新建 TCP 连接
	proxy.FlushInterval = flushInterval(r)

	origHost := r.Host
	// 协议透传：仅受信反代模式下沿用入站 X-Forwarded-Proto（否则客户端可伪造），
	// 其余按连接本身推断（TLS/https，否则 http）
	proto := ""
	if g.trustProxy {
		proto = r.Header.Get("X-Forwarded-Proto")
	}
	if proto == "" {
		if r.TLS != nil {
			proto = "https"
		} else {
			proto = "http"
		}
	}
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		req.URL.Path = pluginPath
		// Path 与 RawPath 必须成对设置：只改 Path 会留下原始的 RawPath，
		// 含 %2F、%2E 的路径会被下游按旧转义解释，等于绕过了路径改写。
		req.URL.RawPath = (&url.URL{Path: pluginPath}).EscapedPath()
		req.Host = target.Host
		req.Header.Set("X-Forwarded-Proto", proto)
		req.Header.Set("X-Forwarded-Host", origHost)
		req.Header.Set("X-Panel-Plugin", name)
		// 先清掉客户端自带的 X-Forwarded-For：ReverseProxy 会在此基础上追加真实来源，
		// 不清就等于允许客户端伪造「我来自 127.0.0.1」骗过插件的来源判断。
		req.Header.Del("X-Forwarded-For")
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// 诊断编号：页面只回编号 + 固定文案，细节进日志。
		// 网关是对外入口，把 err.Error() 直接回给访客等于免费提供内网地址与端口拓扑。
		rid := fmt.Sprintf("%x-%04x", time.Now().UnixNano()&0xffffff, g.reqSeq.Add(1)&0xffff)
		g.log.Warn("插件网关反代失败",
			"rid", rid, "plugin", name, "path", r.URL.Path,
			"target", target.Host, "err", err)
		writeError(w, http.StatusBadGateway,
			"插件「"+name+"」暂时无法连接（诊断编号 "+rid+"），请稍后重试或查看该插件日志")
	}
	proxy.ServeHTTP(w, r)
}

// flushInterval 决定响应刷新的节奏。
//   - SSE / 长轮询：必须 -1（收到即刷），否则页面上的实时输出会一节一节地跳
//   - 普通响应：0（由 Go 的默认策略处理，减少系统调用）
func flushInterval(r *http.Request) time.Duration {
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return -1
	}
	if r.URL.Query().Get("stream") != "" || r.URL.Query().Get("follow") == "1" {
		return -1
	}
	return 0
}

// sanitize 把错误信息里的安装目录绝对路径裁成相对形态。
// 插件启动失败的常见原因是它自己日志里的报错，而那些报错通常带完整路径；
// 这类信息对排障有用，但没必要连带告诉请求方面板装在哪个目录。
func (g *Gateway) sanitize(msg string) string {
	home := g.mgr.Home
	if home == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, home+string(filepath.Separator), "")
	msg = strings.ReplaceAll(msg, filepath.ToSlash(home)+"/", "")
	return msg
}

// writeError 以 JSON 形式输出网关错误（插件启动失败 / 连接失败等）。
func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
