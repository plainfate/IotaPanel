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
	"embed"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	// sampleInterval 后台采样周期：1 秒足够让前端看起来「实时」，
	// 又不至于让 /proc 扫描过于频繁。
	sampleInterval = time.Second
	// procTopN 进程列表返回条数
	procTopN = 15
	// statPageSize /proc/<pid>/stat 里 rss 字段的单位是页，主流平台为 4KiB
	statPageSize = 4096
)

// ---------- 快照数据结构（同时是 /api/stats 的响应体） ----------

// ---------- 采样状态 ----------

// current 保存最新快照（*Stats），HTTP 处理协程只读
var current atomic.Value

func main() {
	port := os.Getenv("PLUGIN_PORT")
	bind := envOr("PLUGIN_BIND", "127.0.0.1")
	if port == "" {
		port = "19002"
	}

	// 先启动后台采样，再对外提供服务：首个请求即可拿到内存/磁盘等即时指标
	startSampler()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handleIndex)          // 监控页面
	mux.HandleFunc("GET /api/stats", handleStats) // 统计数据 JSON（读快照）

	addr := bind + ":" + port
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		log.Printf("[resource-monitor] 收到退出信号，正在关闭")
		server.Close()
	}()
	log.Printf("[resource-monitor] listening on %s（采样间隔 %s）", addr, sampleInterval)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// startSampler 立即采样一次，然后启动后台定时采样循环
func startSampler() {
	s := &sampler{}
	s.collect() // 首次采样：无历史差值，CPU 相关数值为 0，其余指标立即有效
	go func() {
		ticker := time.NewTicker(sampleInterval)
		defer ticker.Stop()
		for range ticker.C {
			s.collect()
		}
	}()
}

// ---------- 页面 ----------

// ---------- 数据采集 ----------

// ---------- 进程列表 ----------

// ---------- 网络流量 ----------

// ---------- 工具 ----------
