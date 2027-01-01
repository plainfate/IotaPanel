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
	"net/http/httptest"
	"strings"
	"testing"

	"iotapanel/internal/auth"
	"iotapanel/internal/db"
)

// TestClientIPHonorsProxyHeadersOnlyWhenTrusted 守住受信反代下的来源识别。
//
// 直连模式必须忽略客户端伪造的 X-Real-IP / X-Forwarded-For，否则攻击者每次换一个
// 假 IP 就能绕过登录失败锁定；受信反代模式则必须取真实客户端 IP，否则所有请求的
// 来源都是反代地址，锁定会退化成「全局单桶」，任何人都能把管理员锁在门外。
func TestClientIPHonorsProxyHeadersOnlyWhenTrusted(t *testing.T) {
	req := func(xri, xff string) *http.Request {
		r := httptest.NewRequest("POST", "/api/login", nil)
		r.RemoteAddr = "127.0.0.1:5555"
		if xri != "" {
			r.Header.Set("X-Real-IP", xri)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	direct := newPlainServer(t, "127.0.0.1:8787", false)
	trusted := newPlainServer(t, "127.0.0.1:8787", true)

	cases := []struct {
		name string
		srv  *Server
		req  *http.Request
		want string
	}{
		{"直连忽略 X-Real-IP", direct, req("203.0.113.9", ""), "127.0.0.1"},
		{"直连忽略 X-Forwarded-For", direct, req("", "203.0.113.9"), "127.0.0.1"},
		{"受信反代优先 XFF 最右一跳", trusted, req("203.0.113.9", "198.51.100.1"), "198.51.100.1"},
		{"受信反代只有 X-Real-IP 时使用它", trusted, req("203.0.113.9", ""), "203.0.113.9"},
		{"受信反代取 XFF 最右合法值", trusted, req("", "198.51.100.1, 203.0.113.9"), "203.0.113.9"},
		{"受信反代忽略非法 XFF 尾部", trusted, req("", "203.0.113.9, not-an-ip"), "203.0.113.9"},
		{"受信反代无头时退回对端", trusted, req("", ""), "127.0.0.1"},
		{"受信反代 X-Real-IP 非法时退回 XFF", trusted, req("bogus", "203.0.113.9"), "203.0.113.9"},
	}
	for _, c := range cases {
		if got := c.srv.clientIP(c.req); got != c.want {
			t.Errorf("%s: clientIP = %q，期望 %q", c.name, got, c.want)
		}
	}
}

// TestLoginLockoutSeparatesClientsBehindProxy 守住「反代后登录锁定不共享」：
// 攻击者用自己的来源连错密码，不能把另一个来源的管理员一起锁死。
func TestLoginLockoutSeparatesClientsBehindProxy(t *testing.T) {
	s := newPlainServer(t, "127.0.0.1:8787", true)
	h := s.Handler()
	salt, hash, err := auth.HashPassword("StrongPass123")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.CreateUser(db.User{Username: "admin", PasswordHash: hash, Salt: salt, CreatedAt: db.Now()}); err != nil {
		t.Fatal(err)
	}
	do := func(ip, body string) int {
		r := httptest.NewRequest("POST", "/api/login", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Real-IP", ip)
		r.RemoteAddr = "127.0.0.1:5555"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	// 攻击者 203.0.113.9 连续输错，把该来源的桶打满。
	for i := 0; i < 6; i++ {
		do("203.0.113.9", `{"username":"admin","password":"wrong-password"}`)
	}
	if code := do("203.0.113.9", `{"username":"admin","password":"StrongPass123"}`); code != http.StatusLocked {
		t.Fatalf("同一攻击来源继续尝试应被锁定（423），实际 %d", code)
	}
	// 合法来源 198.51.100.7 用正确密码必须还能登录。
	if code := do("198.51.100.7", `{"username":"admin","password":"StrongPass123"}`); code != http.StatusOK {
		t.Fatalf("另一个来源被攻击者连累锁定了：状态 %d，期望 200", code)
	}
}

// TestAPIBodyLimitRejectsOversizedRequests 守住「匿名请求体不能把核心撑爆」。
func TestAPIBodyLimitRejectsOversizedRequests(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.Handler()

	big := `{"username":"admin","password":"` + strings.Repeat("x", maxAPIBodyBytes) + `"}`
	// Content-Length 已知：直接 413。
	r := httptest.NewRequest("POST", "/api/login", strings.NewReader(big))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大请求体（已知长度）状态 = %d，期望 413", w.Code)
	}

	// Content-Length 未知（分块）：同样必须 413，而不是把整个体读进来。
	r2 := httptest.NewRequest("POST", "/api/login", strings.NewReader(big))
	r2.Header.Set("Content-Type", "application/json")
	r2.ContentLength = -1
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r2)
	if w2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大请求体（分块）状态 = %d，期望 413", w2.Code)
	}

	// 正常大小的请求不受影响（面板未初始化时应是 403，而不是 413）。
	r3 := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"admin","password":"StrongPass123"}`))
	r3.Header.Set("Content-Type", "application/json")
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, r3)
	if w3.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("正常请求被误判为过大")
	}
}
