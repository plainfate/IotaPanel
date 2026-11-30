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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"iotapanel/internal/config"
	"iotapanel/internal/plugins"
)

// TestMCPMethodAllowed 守的是「哪些方法能免面板登录打 MCP 端点」。
// 只允许 POST：MCP 的协议入口是 POST；GET/DELETE 会落到插件的页面处理器上，
// 而 0.3.15 正是因为放开了 GET，出现「免登录 GET /p/mcp-agent/mcp 直接读到 Bearer 令牌」的漏洞。
func TestMCPMethodAllowed(t *testing.T) {
	cases := map[string]bool{
		http.MethodPost:   true,
		http.MethodGet:    false,
		http.MethodDelete: false,
		http.MethodPut:    false,
		http.MethodPatch:  false,
		http.MethodHead:   false,
		"OPTIONS":         false,
	}
	for m, want := range cases {
		if got := mcpMethodAllowed(m); got != want {
			t.Errorf("%s: mcpMethodAllowed = %v, want %v", m, got, want)
		}
	}
}

// TestMCPGatewayOnlyPostIsAnonymous 是 0.3.15 那个令牌泄露漏洞的回归测试。
//
// 背景：插件把配置页注册成 `GET /`（通配），而页面里带着 Bearer 令牌。
// 一旦网关对 GET /p/<name>/mcp 也免登录放行，任何人一次 GET 就能读走令牌。
// 现在网关只对 POST 免登录，因此：
//   - GET  /p/mcp-agent/mcp → 必须要求面板登录（401），绝不能把页面吐给匿名请求；
//   - POST /p/mcp-agent/mcp → 放行到网关（这里插件没装，网关回 502，但只要不是 401 就说明过了门禁）；
//   - 非白名单插件的 GET/POST 一律 401。
func TestMCPGatewayOnlyPostIsAnonymous(t *testing.T) {
	s, _ := newTestServer(t)
	writePluginManifest(t, s.cfg.Home, "mcp-agent", "none")
	writePluginManifest(t, s.cfg.Home, "other-plugin", "none")
	h := s.Handler()

	// GET 不再免登录：应被面板登录拦下，且响应体里不能出现任何页面内容。
	w := doReq(t, h, "GET", "/p/mcp-agent/mcp", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("GET /p/mcp-agent/mcp 应要求面板登录（401），实际 %d：%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "<html") || strings.Contains(w.Body.String(), "<!DOCTYPE") {
		t.Fatalf("GET /p/mcp-agent/mcp 不得把插件页面返回给匿名请求：%s", w.Body.String())
	}

	// POST 仍免登录（交给插件自校验 Bearer）：不该是 401。
	w = doReq(t, h, "POST", "/p/mcp-agent/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("POST /p/mcp-agent/mcp 应免面板登录，实际 401：%s", w.Body.String())
	}

	// 非白名单插件：既不是 POST-only 的例外，也过不了登录。
	for _, m := range []string{"GET", "POST"} {
		w = doReq(t, h, m, "/p/other-plugin/mcp", "")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s /p/other-plugin/mcp 应要求登录（401），实际 %d", m, w.Code)
		}
	}
}

// 只看 manifest 的 auth: none 会让任何第三方插件把一个 /mcp 端点变成免登录入口。
// TestPluginNoAuthNeedsWhitelist 守的是「免登录插件必须在白名单里」。
func TestPluginNoAuthNeedsWhitelist(t *testing.T) {
	home := t.TempDir()
	writePluginManifest(t, home, "mcp-agent", "none")
	writePluginManifest(t, home, "rogue", "none")
	writePluginManifest(t, home, "file-manager", "required")

	s := &Server{cfg: &config.Config{Home: home}}

	if !s.pluginNoAuth("mcp-agent") {
		t.Error("白名单内且 auth: none 的插件应允许免登录")
	}
	if s.pluginNoAuth("rogue") {
		t.Error("不在白名单里的插件即使声明 auth: none 也不能免登录")
	}
	if s.pluginNoAuth("file-manager") {
		t.Error("未声明 auth: none 的插件不应免登录")
	}
	if s.pluginNoAuth("not-installed") {
		t.Error("未安装的插件不应免登录")
	}
}

func writePluginManifest(t *testing.T, home, name, auth string) {
	t.Helper()
	dir := filepath.Join(home, "plugins", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "name: " + name + "\nversion: 0.1.0\ntitle: " + name + "\ncommand: bin/" + name + "\nauth: " + auth + "\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// 确认写出的 manifest 能被真实解析（避免测试用自己的格式骗自己）
	if _, err := plugins.LoadManifest(dir); err != nil {
		t.Fatalf("测试用 manifest 无法通过校验: %v", err)
	}
}
