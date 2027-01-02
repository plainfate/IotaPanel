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
	"encoding/json"
	"testing"
)

// TestSetupProgressFallsBackToMemory 验证 setup_result 落库失败/尚未写入时，
// 公开进度接口仍能根据内存中的初始化状态给出 complete/failed，避免向导卡死。
func TestSetupProgressFallsBackToMemory(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.Handler()

	s.prog.mu.Lock()
	s.prog.complete = true
	s.prog.errMsg = ""
	s.prog.mu.Unlock()

	w := doReq(t, h, "GET", "/api/setup/progress", "")
	if w.Code != 200 {
		t.Fatalf("GET /api/setup/progress = %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Complete bool `json:"complete"`
		Failed   bool `json:"failed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !got.Complete || got.Failed {
		t.Fatalf("内存 complete 应使接口返回 complete=true, failed=false，实际 %+v", got)
	}

	s.prog.mu.Lock()
	s.prog.complete = false
	s.prog.errMsg = "安装插件失败"
	s.prog.mu.Unlock()

	w = doReq(t, h, "GET", "/api/setup/progress", "")
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !got.Failed || got.Complete {
		t.Fatalf("内存错误应使接口返回 failed=true, complete=false，实际 %+v", got)
	}
}
