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

// mcp-agent：MCP 服务器插件（读 + 写）。
// AI 客户端经 HTTP POST /mcp（JSON-RPC 2.0，Authorization: Bearer <token>）连接。
// 工具：
//
//	只读：get_status / list_plugins / get_logs / get_metrics
//	写操作（需面板管理员凭据，见 config.yaml）：plugin_action（start/stop/restart/keepalive）
//	高危（默认关闭）：run_command（config.yaml 设 allow_shell: true 才可用）
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

type panelClient struct {
	addr, user, pass string
	client           *http.Client

	// cookie 是面板会话，会被并发的 MCP 请求同时读写：不加锁在 -race 下直接报竞态，
	// 更实际的问题是并发重登互相覆盖，刚拿到的会话立刻被另一路作废。
	// addr/user/pass 只在启动时赋值，之后只读，所以不纳入锁。
	mu     sync.Mutex
	cookie string
}

// session 返回可用的面板会话 cookie。
// stale 是调用方手上的旧 cookie（通常来自 401）：若此时 cookie 已被别人换掉，直接复用，
// 避免 20 个并发请求打出 20 次登录。整段持锁意味着同一时刻只有一个 goroutine 真正登录，
// 其余在这里等待并复用它的结果。
func (p *panelClient) session(stale string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cookie != "" && p.cookie != stale {
		return p.cookie, nil
	}
	if p.pass == "" {
		// 没配凭据时保持旧行为：不带 cookie 匿名调用，由面板自己回 401
		return p.cookie, nil
	}
	if err := p.loginLocked(); err != nil {
		return "", err
	}
	return p.cookie, nil
}

// loginLocked 真正发起登录；调用方必须已持有 p.mu。
func (p *panelClient) loginLocked() error {
	body, _ := json.Marshal(map[string]any{"username": p.user, "password": p.pass, "api": true})
	resp, err := p.client.Post("http://"+p.addr+"/api/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("面板登录失败 HTTP %d（检查 admin_user/admin_password）", resp.StatusCode)
	}
	p.cookie = ""
	for _, c := range resp.Cookies() {
		if c.Name == "mp_session" {
			p.cookie = c.Value
		}
	}
	if p.cookie == "" {
		return fmt.Errorf("面板未返回会话 cookie")
	}
	return nil
}

// api 调用面板 API；401 时自动重新登录重试一次。
func (p *panelClient) api(method, path, body string) (int, []byte, error) {
	do := func(cookie string) (int, []byte, error) {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, "http://"+p.addr+path, rd)
		if err != nil {
			return 0, nil, err
		}
		if cookie != "" {
			req.Header.Set("Cookie", "mp_session="+cookie)
		}
		resp, err := p.client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, nil
	}
	cookie, _ := p.session("")
	code, b, err := do(cookie)
	if err == nil && code == http.StatusUnauthorized && p.pass != "" {
		// 把用过的 cookie 作为 stale 传进去：别的 goroutine 已经换过就直接复用，不再登录
		if fresh, lerr := p.session(cookie); lerr == nil {
			return do(fresh)
		}
	}
	return code, b, err
}
