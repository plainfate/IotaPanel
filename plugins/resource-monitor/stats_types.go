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
	"time"
)

// cpuTime 保存一次读取到的 CPU 累计时间（单位 jiffies）
type cpuTime struct {
	idle  uint64
	total uint64
}

// CoreStat 单核利用率
type CoreStat struct {
	Index   int     `json:"index"`
	Percent float64 `json:"percent"`
}

// MemStat 内存统计（字节）
type MemStat struct {
	Total     uint64  `json:"total"`
	Used      uint64  `json:"used"`
	Available uint64  `json:"available"`
	Percent   float64 `json:"percent"`
	Cgroup    bool    `json:"cgroup"` // true 表示总/已用已按 cgroup 限额校正
}

// SwapStat 交换分区统计（字节）
type SwapStat struct {
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Free    uint64  `json:"free"`
	Percent float64 `json:"percent"`
}

// DiskStat 磁盘统计（字节）
type DiskStat struct {
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Free    uint64  `json:"free"`
	Percent float64 `json:"percent"`
	Path    string  `json:"path"`
	Error   string  `json:"error,omitempty"`
}

// NetIface 单网卡累计量与实时速率（字节、字节/秒）
type NetIface struct {
	Rx     uint64  `json:"rx"`
	Tx     uint64  `json:"tx"`
	RxRate float64 `json:"rx_rate"`
	TxRate float64 `json:"tx_rate"`
}

// NetStat 网络汇总
type NetStat struct {
	TotalRx    uint64              `json:"total_rx"`
	TotalTx    uint64              `json:"total_tx"`
	RxRate     float64             `json:"rx_rate"`
	TxRate     float64             `json:"tx_rate"`
	Interfaces map[string]NetIface `json:"interfaces"`
}

// procInfo 单个进程的 CPU/内存占用
type procInfo struct {
	PID  int     `json:"pid"`
	Name string  `json:"name"`
	CPU  float64 `json:"cpu"`
	Mem  uint64  `json:"mem"` // 常驻内存字节
}

// Stats 一次完整采样的结果，作为只读快照对外提供
type Stats struct {
	SampledAt  time.Time  `json:"sampled_at"`
	Hostname   string     `json:"hostname"`
	Uptime     float64    `json:"uptime"`
	Load       [3]float64 `json:"load"`
	CPUPercent float64    `json:"cpu_percent"`
	Cores      int        `json:"cores"`
	CPUQuota   float64    `json:"cpu_quota"` // cgroup 限制的可用核数，0 表示未限制
	CoreStats  []CoreStat `json:"core_stats"`
	Mem        MemStat    `json:"mem"`
	Swap       SwapStat   `json:"swap"`
	Disk       DiskStat   `json:"disk"`
	Processes  []procInfo `json:"processes"`
	Network    NetStat    `json:"network"`
	Container  bool       `json:"container"` // 是否检测到 cgroup 限额（容器环境）
	Degraded   []string   `json:"degraded,omitempty"`
}

// procTick 单个进程的累计 CPU 时间与常驻内存
type procTick struct {
	name  string
	ticks uint64
	rss   uint64
}

// netCounter 单网卡累计收发字节
type netCounter struct {
	rx uint64
	tx uint64
}

// rawState 一次采样的原始读数，需与上一次做差才能得到速率/利用率
type rawState struct {
	at     time.Time
	cpu    cpuTime
	cores  []cpuTime
	procs  map[int]procTick
	ifaces map[string]netCounter
	rx, tx uint64
}

// sampler 采样器：prev 只被采样 goroutine 读写，因此不需要加锁
type sampler struct {
	primed bool
	prev   rawState
}
