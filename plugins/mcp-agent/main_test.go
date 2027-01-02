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
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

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

// ---- 配置页令牌泄露回归（P0）----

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
