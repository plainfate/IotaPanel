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

//go:build windows

// 平台相关：Windows 降级实现。
//
// github.com/creack/pty 只支持 Unix（伪终端 /dev/ptmx 等），Windows 上既无对应
// 系统调用，该库也无法编译。为保证插件在 Windows 上仍能构建、启动且行为可预期，
// 这里提供降级实现：
//   - GET /api/info 返回 supported=false 与原因，前端据此直接显示提示；
//   - GET /ws 返回 501 JSON，不建立 WebSocket。
//
// 页面本身仍可正常打开（静态资源与平台无关），只是交互区显示「该平台暂不支持」。
package plugin

import (
	"encoding/json"
	"log"
	"net/http"
)

const (
	// platformTermSupported Windows 不支持网页终端
	platformTermSupported = false
	// platformTermReason 返回给前端的降级提示
	platformTermReason = "该平台暂不支持网页终端（Windows 无伪终端支持），请改用 SSH 登录"
)

// handleWS 在 Windows 上不建立 WebSocket，直接返回 501 与明确原因
func handleWS(w http.ResponseWriter, r *http.Request) {
	log.Printf("[terminal] 拒绝 WebSocket 请求：Windows 不支持 PTY")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotImplemented)
	json.NewEncoder(w).Encode(map[string]string{"error": platformTermReason})
}
