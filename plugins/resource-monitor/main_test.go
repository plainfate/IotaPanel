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

package plugin

import (
	"testing"
	"time"
)

// TestCPUPercentOf 校验两次读数之差换算出的利用率
func TestCPUPercentOf(t *testing.T) {
	prev := cpuTime{idle: 100, total: 1000}
	cur := cpuTime{idle: 150, total: 1200} // 增量：总 200，空闲 50 → 忙 75%
	got := cpuPercentOf(prev, cur)
	if got < 74.9 || got > 75.1 {
		t.Fatalf("CPU 利用率 = %v，期望 75", got)
	}
	// 计数倒退（热插拔 / 容器重启）不应产生负值
	if v := cpuPercentOf(cpuTime{total: 2000}, cpuTime{total: 1000}); v != 0 {
		t.Fatalf("计数倒退时应返回 0，实际 %v", v)
	}
}

// TestParseCPULine 校验 /proc/stat 行解析（idle 取 idle+iowait）
func TestParseCPULine(t *testing.T) {
	ct, err := parseCPULine("cpu  100 20 30 400 50 10 0 0 0 0")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if ct.idle != 450 { // 400 + 50
		t.Fatalf("idle = %d，期望 450", ct.idle)
	}
	if ct.total != 610 {
		t.Fatalf("total = %d，期望 610", ct.total)
	}
}

// TestBuildProcessesNormalization 校验进程 CPU 归一化口径。
//
// 场景：8 核机器，1 秒采样一次（HZ=100，故全系统 CPU 时间增量 = 8×100 = 800 jiffies）。
// 某进程增量 100 jiffies = 占满一个核，应显示 100%（top 口径）。
// 旧实现除以全局增量得 12.5%，正是被稀释的缺陷。
func TestBuildProcessesNormalization(t *testing.T) {
	prev := map[int]procTick{
		100: {name: "busy", ticks: 0, rss: 1024},
		200: {name: "idle", ticks: 500, rss: 4096},
	}
	cur := map[int]procTick{
		100: {name: "busy", ticks: 100, rss: 1024},
		200: {name: "idle", ticks: 500, rss: 4096},
	}
	procs := buildProcesses(prev, cur, 800, 8)
	if len(procs) != 2 {
		t.Fatalf("应返回 2 个进程，实际 %d", len(procs))
	}
	if procs[0].Name != "busy" {
		t.Fatalf("应按 CPU 降序，第一个是 %q", procs[0].Name)
	}
	if procs[0].CPU < 99.9 || procs[0].CPU > 100.1 {
		t.Fatalf("占满单核的进程应显示 100%%，实际 %v", procs[0].CPU)
	}
	if procs[1].CPU != 0 {
		t.Fatalf("无 CPU 增量的进程应为 0，实际 %v", procs[1].CPU)
	}
}

// TestParseProcStat 校验 /proc/pid/stat 解析：comm 含空格与括号
func TestParseProcStat(t *testing.T) {
	line := "1234 (weird) name) S 1 1234 1234 0 -1 4194560 100 0 0 0 11 22 0 0 20 0 1 0 5 1000 1024 0"
	tick, ok := parseProcStat([]byte(line))
	if !ok {
		t.Fatal("解析失败")
	}
	if tick.ticks != 33 { // utime 11 + stime 22
		t.Fatalf("ticks = %d，期望 33", tick.ticks)
	}
	if tick.rss != 1024*statPageSize {
		t.Fatalf("rss = %d，期望 %d", tick.rss, 1024*statPageSize)
	}
	if name := procName([]byte(line)); name != "weird) name" {
		t.Fatalf("进程名 = %q", name)
	}
}

// TestBuildNetworkRates 校验网络速率按时间差计算，且计数器重置时不出现负值
func TestBuildNetworkRates(t *testing.T) {
	t0 := time.Now()
	prev := rawState{
		at: t0,
		rx: 1000, tx: 2000,
		ifaces: map[string]netCounter{"eth0": {rx: 1000, tx: 2000}},
	}
	cur := rawState{
		at: t0.Add(time.Second),
		rx: 3000, tx: 3000,
		ifaces: map[string]netCounter{"eth0": {rx: 3000, tx: 3000}},
	}
	net := buildNetwork(prev, cur, true)
	if net.RxRate != 2000 || net.TxRate != 1000 {
		t.Fatalf("速率 = rx %v / tx %v，期望 2000 / 1000", net.RxRate, net.TxRate)
	}
	if got := net.Interfaces["eth0"]; got.RxRate != 2000 || got.TxRate != 1000 {
		t.Fatalf("eth0 速率 = %+v", got)
	}

	// 容器重建：计数器归零，差值应为 0 而不是负速率
	reset := rawState{
		at:     t0.Add(2 * time.Second),
		ifaces: map[string]netCounter{"eth0": {rx: 10, tx: 10}},
		rx:     10, tx: 10,
	}
	net2 := buildNetwork(cur, reset, true)
	if net2.RxRate != 0 || net2.TxRate != 0 {
		t.Fatalf("计数器重置后速率应为 0，实际 rx %v tx %v", net2.RxRate, net2.TxRate)
	}
}

// TestQuotaCores 校验 cgroup CPU 配额换算
func TestQuotaCores(t *testing.T) {
	if v, ok := quotaCores("200000", "100000"); !ok || v != 2 {
		t.Fatalf("quota 应为 2 核，实际 %v (ok=%v)", v, ok)
	}
	if _, ok := quotaCores("-1", "100000"); ok {
		t.Fatal("quota=-1 表示未限制，应返回 ok=false")
	}
	if _, ok := quotaCores("max", "100000"); ok {
		t.Fatal("quota=max 表示未限制，应返回 ok=false")
	}
}
