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

// HTTPS 网关插件：在面板前面终结 TLS（自签 / 已有证书 / Let's Encrypt ACME），
// 把流量反代回面板的 HTTP 端口，让面板无需内置 TLS 即可获得 HTTPS 访问。
//
// 通过面板侧边栏「HTTPS 网关」菜单进入配置页（插件端口 /p/https-front/），
// 保存配置后插件自动重启生效；TLS 启动失败时进程保持存活，方便改配置。
//
// 使用前提（写入 <安装目录>/etc/.env）：
//
//	LISTEN_ADDR=127.0.0.1:8787   # 面板只监听本机，本插件作为唯一对外入口
//	PANEL_TRUST_PROXY=1          # 信任本插件的 X-Forwarded-*（Secure cookie/HSTS/CSRF）
//
// 配置：<安装目录>/etc/https-front/config.yaml（配置页保存后由插件自动写回）
// 参考实现：Caddy / golang.org/x/crypto/acme/autocert 的 ACME 处理方式。
package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
)

// buildProxy 反向代理到面板：保留原始 Host（面板 CSRF 与终端 WS 的 Origin 校验依赖），
// 并注入 X-Forwarded-Proto/Host（面板开 PANEL_TRUST_PROXY 后据此识别 HTTPS/原始域名）。
// 返回错误而不是直接退出进程，调用方负责降级为「只跑配置服务」。
func buildProxy(cfg *Config) (http.Handler, error) {
	target, err := url.Parse("http://" + cfg.PanelAddr)
	if err != nil {
		return nil, fmt.Errorf("panel_addr 无法解析: %w", err)
	}
	if target.Host == "" {
		// 例如填成 ":8787" 或 "http://" 时 url.Parse 不报错，但代理必然请求失败，
		// 这里直接判为非法，让用户在配置页看到明确原因。
		return nil, errors.New("panel_addr 缺少主机名，应形如 127.0.0.1:8787")
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		origHost := req.Host // Director 执行前保存浏览器原始 Host
		director(req)        // 默认改写 URL 与 Host 到 target
		req.Host = origHost  // 还原，让面板看到真实域名
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", origHost)
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// 这是公网入口，任何访客都能看到这段响应：错误详情（内网地址、端口、
		// 面板是否在跑）只能进日志，对外只给固定文案 + 诊断编号，靠编号回查日志。
		rid := newDiagnosticID()
		// path 用 %q 转义：请求路径来自公网，直接拼进日志会被换行等控制字符伪造日志行
		log.Printf("[https-front] 反代面板失败 rid=%s method=%s path=%q err=%v", rid, r.Method, r.URL.EscapedPath(), err)
		http.Error(w, "网关暂时无法连接面板（诊断编号 "+rid+"），请检查面板是否运行或查看插件日志", http.StatusBadGateway)
	}
	return proxy, nil
}
