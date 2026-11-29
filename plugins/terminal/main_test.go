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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// req 构造一个带指定头的请求
func req(headers map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19004/ws", nil)
	r.Host = "127.0.0.1:19004"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// TestCheckOrigin 校验 WebSocket 握手来源判定
func TestCheckOrigin(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{
			name:    "网关转发且 Origin 同源",
			headers: map[string]string{"X-Panel-Plugin": pluginName, "X-Forwarded-Host": "panel.example.com", "Origin": "https://panel.example.com"},
			want:    true,
		},
		{
			name:    "网关转发且 Origin 为空（非浏览器客户端）",
			headers: map[string]string{"X-Panel-Plugin": pluginName, "X-Forwarded-Host": "panel.example.com"},
			want:    true,
		},
		{
			name:    "Origin 为空但未经网关（旧实现会放行，现在必须拒绝）",
			headers: map[string]string{},
			want:    false,
		},
		{
			name:    "缺少网关头时即使 Origin 与 Host 一致也拒绝",
			headers: map[string]string{"Origin": "http://127.0.0.1:19004"},
			want:    false,
		},
		{
			name:    "伪造的 X-Forwarded-Host 不能绕过（跨站 Origin）",
			headers: map[string]string{"X-Panel-Plugin": pluginName, "X-Forwarded-Host": "panel.example.com", "Origin": "https://evil.example.net"},
			want:    false,
		},
		{
			name:    "X-Panel-Plugin 值不是本插件名时拒绝",
			headers: map[string]string{"X-Panel-Plugin": "file-manager", "Origin": "https://panel.example.com"},
			want:    false,
		},
		{
			name:    "管网关头且未透传 X-Forwarded-Host 时退回 r.Host 比对",
			headers: map[string]string{"X-Panel-Plugin": pluginName, "Origin": "http://127.0.0.1:19004"},
			want:    true,
		},
		{
			name:    "网关转发但 Origin 非法",
			headers: map[string]string{"X-Panel-Plugin": pluginName, "Origin": "not-a-url"},
			want:    false,
		},
	}
	for _, c := range cases {
		got := checkOrigin(req(c.headers))
		if got != c.want {
			t.Errorf("%s: checkOrigin = %v，期望 %v", c.name, got, c.want)
		}
	}
}

// TestBuildShellEnvWhitelist 校验环境变量白名单：敏感变量绝不透传
func TestBuildShellEnvWhitelist(t *testing.T) {
	t.Setenv("JWT_SECRET", "super-secret-value")
	t.Setenv("PANEL_DB_PASSWORD", "db-pass")
	t.Setenv("PATH", "/usr/local/bin:/usr/bin")
	t.Setenv("HOME", "/root")
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("LANG", "")

	env := buildShellEnv()
	joined := strings.Join(env, "\n")
	for _, secret := range []string{"JWT_SECRET", "super-secret-value", "PANEL_DB_PASSWORD", "db-pass"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("敏感变量 %q 不应出现在子进程环境里:\n%s", secret, joined)
		}
	}
	// 必需变量与兜底值要在
	for _, want := range []string{"PATH=/usr/local/bin:/usr/bin", "HOME=/root", "SHELL=/bin/bash", "TERM=xterm-256color", "LANG=C.UTF-8"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺少环境变量 %q:\n%s", want, joined)
		}
	}
}
