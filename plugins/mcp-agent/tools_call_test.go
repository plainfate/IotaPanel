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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
