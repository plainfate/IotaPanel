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
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"iotapanel/internal/config"
	"iotapanel/internal/db"
	"iotapanel/internal/plugins"
)

// newPlainServer 构造一个「明文 + 全网卡监听」的 Server（用于验证风险确认页）。
func newPlainServer(t *testing.T, listen string, trustProxy bool) *Server {
	t.Helper()
	home := t.TempDir()
	database, err := db.Open(home)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	cfg := &config.Config{
		Home:        home,
		ListenAddr:  listen,
		JWTSecret:   "test-secret-for-unit-tests",
		IdleTimeout: time.Minute,
		PortLo:      19320,
		PortHi:      19330,
		TrustProxy:  trustProxy,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := plugins.NewManager(home, cfg.IdleTimeout, cfg.PortLo, cfg.PortHi, database, logger)
	return NewServer(cfg, database, mgr, logger)
}

// TestInsecureListenNoticeOnce 守的是「明文 + 全网卡监听时，用户至少要被告知一次」。
// 默认配置就是这种状态，而初始化令牌的威胁模型本身就假设攻击者能连上端口——
// 不能让用户在不被告知的情况下默认接受「同一个网段里谁都能嗅探密码」这件事。
func TestInsecureListenNoticeOnce(t *testing.T) {
	s := newPlainServer(t, ":8787", false)
	h := s.Handler()

	// 首次访问登录页：看到风险确认页，而不是登录表单。
	w := doReq(t, h, "GET", "/login", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "明文 HTTP") {
		t.Fatalf("首次访问应显示风险确认页，实际 %d：%s", w.Code, w.Body.String())
	}

	// 确认之后写库，不再重复打扰。
	w = doReq(t, h, "POST", "/api/system/ack-insecure", "")
	if w.Code != http.StatusFound && w.Code != http.StatusOK {
		t.Fatalf("确认接口应成功，实际 %d", w.Code)
	}
	w = doReq(t, h, "GET", "/login", "")
	if strings.Contains(w.Body.String(), "明文 HTTP") {
		t.Fatalf("确认后不应再显示风险确认页：%s", w.Body.String())
	}
}

// TestInsecureListenNoticeNotForLoopbackOrProxy 守的是「不该打扰的场景别打扰」：
// 只监听回环（本来只有本机能访问）或前面已有受信反代（浏览器到面板走 TLS）时，
// 不应弹出这个确认页。
func TestInsecureListenNoticeNotForLoopbackOrProxy(t *testing.T) {
	cases := []struct {
		name       string
		listen     string
		trustProxy bool
	}{
		{"loopback", "127.0.0.1:8787", false},
		{"trust-proxy", ":8787", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newPlainServer(t, c.listen, c.trustProxy)
			w := doReq(t, s.Handler(), "GET", "/login", "")
			if strings.Contains(w.Body.String(), "明文 HTTP") {
				t.Fatalf("%s 场景不应显示风险确认页", c.name)
			}
		})
	}
}

// TestInsecureNoticeSkippedOverTLS 请求本身走 TLS 时也不该提示。
func TestInsecureNoticeSkippedOverTLS(t *testing.T) {
	s := newPlainServer(t, ":8787", false)
	r := httptest.NewRequest(http.MethodGet, "/login", nil)
	r.TLS = &tls.ConnectionState{} // 仅用于让 r.TLS != nil
	if s.needsInsecureAck(r) {
		t.Fatal("TLS 请求不应要求确认明文风险")
	}
}
