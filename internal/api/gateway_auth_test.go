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
	"testing"

	"iotapanel/internal/config"
	"iotapanel/internal/plugins"
)

// TestMCPMethodAllowed 守的是「哪些方法能免面板登录打 MCP 端点」。
// MCP Streamable HTTP 里 POST 传消息、GET 开 SSE 流、DELETE 结束会话都要能用；
// 早先只放行 POST，用 GET 开流的客户端会一律撞 401「未登录」，表现为配置全对却连不上。
func TestMCPMethodAllowed(t *testing.T) {
	cases := map[string]bool{
		http.MethodPost:   true,
		http.MethodGet:    true,
		http.MethodDelete: true,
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

// TestPluginNoAuthNeedsWhitelist 守的是「免登录插件必须在白名单里」。
// 只看 manifest 的 auth: none 会让任何第三方插件把一个 /mcp 端点变成免登录入口。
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
