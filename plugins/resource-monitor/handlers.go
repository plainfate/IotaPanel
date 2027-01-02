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

// 资源监控插件。
//
// 采集结构：后台【单个】采样循环每隔 sampleInterval 采集一次，把结果写入
// atomic.Value 快照；HTTP 处理器只读快照后立即返回。
//
// 这样做的原因：早期实现是在每个 /api/stats 请求里 time.Sleep 两段
// （300ms + 400ms）来取两次采样的差值，单个请求 ≥700ms；多标签页轮询时
// 请求与 goroutine 会成片堆积。改为后台采样后，无论多少页面轮询，
// 采集开销恒定为「每秒一次」。
//
// 指标来源：Linux 的 /proc 与 cgroup 伪文件系统；磁盘容量由平台相关文件
// （stats_unix.go / stats_windows.go）实现。非 Linux 平台缺失的指标不会报错，
// 而是记录到 degraded 字段，由前端提示。
//
// 注意：前端页面里的 AJAX 一律使用【相对路径】api/...，
//
//	经面板网关转发后即为 /p/<插件名>/api/...。
package main

import (
	"encoding/json"
	"net/http"
	"os"
)

// handleIndex 返回内嵌的插件页面
func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "页面资源缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

// handleStats 直接返回最新快照，不做任何阻塞式采样
func handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, snapshot())
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
