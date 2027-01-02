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
	"sync"
	"testing"
	"time"
)

// TestPanelClientConcurrentCookie 20 个并发请求只允许登录一次；-race 下不得报竞态。
func TestPanelClientConcurrentCookie(t *testing.T) {
	ft := &fakeTransport{delay: 20 * time.Millisecond}
	pc := &panelClient{addr: "127.0.0.1:8787", user: "admin", pass: "pw", client: &http.Client{Transport: ft}}

	const n = 20
	runAll := func(stale string) {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, err := pc.session(stale)
				if err != nil {
					t.Errorf("session(%q): %v", stale, err)
					return
				}
				if c == "" || c == stale {
					t.Errorf("session(%q) 应返回新 cookie，got %q", stale, c)
				}
			}()
		}
		close(start)
		wg.Wait()
	}

	runAll("")
	if got := ft.count(); got != 1 {
		t.Fatalf("%d 个并发请求只应登录一次，实际 %d 次", n, got)
	}

	// cookie 失效（401 后带旧值重登）：同样只允许一个 goroutine 真正登录
	stale, err := pc.session("")
	if err != nil {
		t.Fatalf("取当前 cookie 失败: %v", err)
	}
	runAll(stale)
	if got := ft.count(); got != 2 {
		t.Fatalf("cookie 失效后应只重登一次（累计 2 次），实际 %d 次", got)
	}
}
