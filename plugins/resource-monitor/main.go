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
	"bufio"
	"embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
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

// ---------- 采样状态 ----------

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

// current 保存最新快照（*Stats），HTTP 处理协程只读
var current atomic.Value

// snapshot 返回最新快照；尚未完成首次采样时返回空结构，避免调用方判空
func snapshot() *Stats {
	if v := current.Load(); v != nil {
		return v.(*Stats)
	}
	return &Stats{}
}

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

// ---------- 数据采集 ----------

// handleStats 直接返回最新快照，不做任何阻塞式采样
func handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, snapshot())
}

// collect 执行一次采样：读取原始状态 → 与上次状态做差 → 写入快照
func (s *sampler) collect() {
	cur, degraded := s.readRaw()
	prev, primed := s.prev, s.primed

	st := &Stats{SampledAt: cur.at, Hostname: hostname()}
	st.Cores = len(cur.cores)

	// ---- CPU 总利用率与各核利用率 ----
	if primed {
		st.CPUPercent = cpuPercentOf(prev.cpu, cur.cpu)
	}
	st.CoreStats = make([]CoreStat, 0, len(cur.cores))
	for i, c := range cur.cores {
		cs := CoreStat{Index: i}
		if primed && i < len(prev.cores) {
			cs.Percent = cpuPercentOf(prev.cores[i], c)
		}
		st.CoreStats = append(st.CoreStats, cs)
	}

	// ---- 内存 / 交换分区（含 cgroup 校正） ----
	if total, avail, err := readMemInfo(); err != nil {
		degraded = append(degraded, "内存: "+err.Error())
	} else {
		st.Mem = MemStat{Total: total, Available: avail}
		// 容器里 /proc/meminfo 是宿主机的数字，真正能用的上限是 cgroup 限额
		if limit, usage, ok := readCgroupMemory(); ok && limit > 0 && limit < total {
			avail := uint64(0)
			if usage < limit {
				avail = limit - usage
			}
			st.Mem = MemStat{Total: limit, Available: avail, Cgroup: true}
			st.Container = true
		}
		st.Mem.Used = st.Mem.Total - st.Mem.Available
		if st.Mem.Total > 0 {
			st.Mem.Percent = float64(st.Mem.Used) / float64(st.Mem.Total) * 100
		}
	}
	if total, free, err := readSwapInfo(); err != nil {
		degraded = append(degraded, "交换分区: "+err.Error())
	} else {
		st.Swap = SwapStat{Total: total, Free: free, Used: total - free}
		if total > 0 {
			st.Swap.Percent = float64(st.Swap.Used) / float64(total) * 100
		}
	}
	// cgroup 的 CPU 配额：只在确实小于逻辑核数时才有意义
	if quota := readCgroupCPUQuota(); quota > 0 && st.Cores > 0 && quota < float64(st.Cores) {
		st.CPUQuota = quota
		st.Container = true
	}

	// ---- 负载 / 运行时长 ----
	if loads, err := readLoadAvg(); err != nil {
		degraded = append(degraded, "负载: "+err.Error())
	} else {
		st.Load = loads
	}
	if up, err := readUptime(); err != nil {
		degraded = append(degraded, "运行时长: "+err.Error())
	} else {
		st.Uptime = up
	}

	// ---- 磁盘（平台相关实现） ----
	st.Disk = readDiskInfo()

	// ---- 进程 TOP ----
	var dTotal uint64
	if primed && cur.cpu.total > prev.cpu.total {
		dTotal = cur.cpu.total - prev.cpu.total
	}
	st.Processes = buildProcesses(prev.procs, cur.procs, dTotal, st.Cores)

	// ---- 网络 ----
	st.Network = buildNetwork(prev, cur, primed)

	st.Degraded = degraded
	s.prev = cur
	s.primed = true
	current.Store(st)
}

// readRaw 读取需要做差分的原始状态
func (s *sampler) readRaw() (rawState, []string) {
	var degraded []string
	st := rawState{at: time.Now()}

	if total, cores, err := readCPUTimes(); err != nil {
		degraded = append(degraded, "CPU: "+err.Error())
	} else {
		st.cpu, st.cores = total, cores
	}

	if procs, err := readProcTicks(); err != nil {
		degraded = append(degraded, "进程: "+err.Error())
	} else {
		st.procs = procs
	}

	if ifaces, rx, tx, err := readNetCounters(); err != nil {
		degraded = append(degraded, "网卡计数: "+err.Error())
	} else {
		st.ifaces, st.rx, st.tx = ifaces, rx, tx
	}
	return st, degraded
}

// cpuPercentOf 用两次读数之差计算利用率（0-100）
func cpuPercentOf(prev, cur cpuTime) float64 {
	if cur.total <= prev.total || cur.idle < prev.idle {
		return 0
	}
	dTotal := cur.total - prev.total
	dIdle := cur.idle - prev.idle
	if dIdle > dTotal {
		return 0
	}
	return (1 - float64(dIdle)/float64(dTotal)) * 100
}

// readCPUTimes 解析 /proc/stat：返回总 CPU 时间与每个核心的 CPU 时间
func readCPUTimes() (total cpuTime, cores []cpuTime, err error) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return cpuTime{}, nil, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu") {
			break // CPU 行在文件开头连续排列，遇到别的行即可结束
		}
		ct, perr := parseCPULine(line)
		if perr != nil {
			return cpuTime{}, nil, perr
		}
		if line == "cpu" || strings.HasPrefix(line, "cpu ") {
			total = ct
			continue
		}
		cores = append(cores, ct) // cpu0、cpu1…
	}
	if total.total == 0 {
		return cpuTime{}, nil, errors.New("/proc/stat 格式异常")
	}
	return total, cores, nil
}

// parseCPULine 解析一行 "cpu  123 456 ..."：idle 取 idle+iowait，total 取全部字段之和
func parseCPULine(line string) (cpuTime, error) {
	fields := strings.Fields(line)
	if len(fields) < 5 {
		return cpuTime{}, errors.New("/proc/stat 格式异常")
	}
	vals := make([]uint64, 0, len(fields)-1)
	for _, s := range fields[1:] {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return cpuTime{}, err
		}
		vals = append(vals, v)
	}
	ct := cpuTime{idle: vals[3] + vals[4]} // idle + iowait
	for _, v := range vals {
		ct.total += v
	}
	return ct, nil
}

// readMemInfo 从 /proc/meminfo 读取内存总量与可用量（字节）
func readMemInfo() (total, available uint64, err error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			total = parseKB(line)
		case strings.HasPrefix(line, "MemAvailable:"):
			available = parseKB(line)
		}
	}
	if total == 0 {
		return 0, 0, errors.New("/proc/meminfo 不可用")
	}
	return total, available, nil
}

// readSwapInfo 从 /proc/meminfo 读取交换分区总量与空闲（字节）
func readSwapInfo() (total, free uint64, err error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "SwapTotal:"):
			total = parseKB(line)
		case strings.HasPrefix(line, "SwapFree:"):
			free = parseKB(line)
		}
	}
	return total, free, nil
}

// parseKB 解析 "MemTotal:       16384000 kB" 这类行，返回字节数
func parseKB(line string) uint64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	kb, _ := strconv.ParseUint(fields[1], 10, 64)
	return kb * 1024
}

// readLoadAvg 返回 1/5/15 分钟负载。容器里该值来自宿主机，不是当前 quota 的负载。
func readLoadAvg() ([3]float64, error) {
	var out [3]float64
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return out, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return out, errors.New("/proc/loadavg 格式异常")
	}
	for i := 0; i < 3; i++ {
		out[i], _ = strconv.ParseFloat(fields[i], 64)
	}
	return out, nil
}

// readUptime 返回系统运行秒数
func readUptime() (float64, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 1 {
		return 0, errors.New("/proc/uptime 格式异常")
	}
	return strconv.ParseFloat(fields[0], 64)
}

// readDiskInfo 采集根分区容量；statfs 的具体实现见平台相关文件
func readDiskInfo() DiskStat {
	total, free, err := diskUsageOf("/")
	if err != nil {
		return DiskStat{Path: "/", Error: err.Error()}
	}
	used := total - free
	percent := 0.0
	if total > 0 {
		percent = float64(used) / float64(total) * 100
	}
	return DiskStat{Total: total, Free: free, Used: used, Percent: percent, Path: "/"}
}

// readCgroupMemory 读取容器内存限额与当前用量（字节）。
// ok=false 表示没有检测到限额（物理机，或未设限的容器）。
func readCgroupMemory() (limit, usage uint64, ok bool) {
	// cgroup v2：memory.max 为 "max" 表示未限制
	if data, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		s := strings.TrimSpace(string(data))
		if s != "max" && s != "" {
			if l, perr := strconv.ParseUint(s, 10, 64); perr == nil && l > 0 {
				if udata, uerr := os.ReadFile("/sys/fs/cgroup/memory.current"); uerr == nil {
					u, _ := strconv.ParseUint(strings.TrimSpace(string(udata)), 10, 64)
					return l, u, true
				}
			}
		}
	}
	// cgroup v1：limit_in_bytes 常用一个极大值表示未限制
	ldata, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes")
	if err != nil {
		return 0, 0, false
	}
	l, err := strconv.ParseUint(strings.TrimSpace(string(ldata)), 10, 64)
	if err != nil || l == 0 || l > 1<<60 {
		return 0, 0, false
	}
	udata, err := os.ReadFile("/sys/fs/cgroup/memory/memory.usage_in_bytes")
	if err != nil {
		return 0, 0, false
	}
	u, _ := strconv.ParseUint(strings.TrimSpace(string(udata)), 10, 64)
	return l, u, true
}

// readCgroupCPUQuota 读取 cgroup 的 CPU 配额，返回可用核数（未限制时返回 0）
func readCgroupCPUQuota() float64 {
	// cgroup v2：cpu.max 形如 "200000 100000" 或 "max 100000"
	if data, err := os.ReadFile("/sys/fs/cgroup/cpu.max"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) == 2 && fields[0] != "max" {
			if v, ok := quotaCores(fields[0], fields[1]); ok {
				return v
			}
		}
		return 0
	}
	// cgroup v1：quota= -1 表示未限制
	qdata, err1 := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_quota_us")
	pdata, err2 := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_period_us")
	if err1 != nil || err2 != nil {
		return 0
	}
	if v, ok := quotaCores(strings.TrimSpace(string(qdata)), strings.TrimSpace(string(pdata))); ok {
		return v
	}
	return 0
}

// quotaCores 由 quota/period 换算出可用核数
func quotaCores(quota, period string) (float64, bool) {
	q, err1 := strconv.ParseFloat(quota, 64)
	p, err2 := strconv.ParseFloat(period, 64)
	if err1 != nil || err2 != nil || q <= 0 || p <= 0 {
		return 0, false
	}
	return q / p, true
}

// ---------- 进程列表 ----------

// readProcTicks 扫描 /proc，返回每个进程的累计 CPU 时间与常驻内存
func readProcTicks() (map[int]procTick, error) {
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := make(map[int]procTick, len(dirs))
	for _, d := range dirs {
		if !d.IsDir() || d.Name()[0] < '0' || d.Name()[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + d.Name() + "/stat")
		if err != nil {
			continue // 进程可能在扫描过程中退出
		}
		if t, ok := parseProcStat(data); ok {
			t.name = procName(data)
			out[pid] = t
		}
	}
	return out, nil
}

// parseProcStat 解析 /proc/<pid>/stat 的 utime/stime/rss 字段。
// 格式：pid (comm) state ...（comm 可能含空格与括号，因此从最后一个 ')' 切分）
func parseProcStat(data []byte) (procTick, bool) {
	idx := strings.LastIndexByte(string(data), ')')
	if idx < 0 {
		return procTick{}, false
	}
	// fields 从 state 开始：utime=fields[11]、stime=fields[12]、rss=fields[21]
	fields := strings.Fields(string(data[idx+2:]))
	if len(fields) < 22 {
		return procTick{}, false
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	rss, _ := strconv.ParseUint(fields[21], 10, 64)
	if err1 != nil || err2 != nil {
		return procTick{}, false
	}
	return procTick{ticks: utime + stime, rss: rss * statPageSize}, true
}

// procName 取出 /proc/<pid>/stat 里括号内的进程名
func procName(data []byte) string {
	s := string(data)
	l := strings.IndexByte(s, '(')
	r := strings.LastIndexByte(s, ')')
	if l < 0 || r <= l {
		return ""
	}
	return s[l+1 : r]
}

// buildProcesses 用两次扫描的差值计算每个进程的 CPU 占比，返回 TOP N。
//
// 归一化口径：dTotal 是两次采样之间【全部核心】的 CPU 时间增量（jiffies），
// 它约等于 采样间隔 × 核数 × HZ。进程占用 = dTicks / dTotal × 核数 × 100%，
// 即「100% = 占满一个核」，与 top/htop 一致。旧实现直接用 dTicks/dTotal×100%，
// 多核机器上数值被稀释成 1/核数，与实际严重不符。
func buildProcesses(prev, cur map[int]procTick, dTotal uint64, cores int) []procInfo {
	scale := 0.0
	if dTotal > 0 && cores > 0 {
		scale = float64(cores) * 100 / float64(dTotal)
	}
	maxCPU := float64(cores) * 100
	procs := make([]procInfo, 0, len(cur))
	for pid, c := range cur {
		cpu := 0.0
		if p, ok := prev[pid]; ok && c.ticks >= p.ticks {
			cpu = float64(c.ticks-p.ticks) * scale
		}
		if cpu < 0 {
			cpu = 0
		}
		if maxCPU > 0 && cpu > maxCPU {
			cpu = maxCPU // 防止计数抖动导致的异常值
		}
		procs = append(procs, procInfo{PID: pid, Name: c.name, CPU: cpu, Mem: c.rss})
	}
	// CPU 相同（多为 0）时按内存降序，避免空转进程占满列表
	sort.Slice(procs, func(i, j int) bool {
		if procs[i].CPU != procs[j].CPU {
			return procs[i].CPU > procs[j].CPU
		}
		return procs[i].Mem > procs[j].Mem
	})
	if len(procs) > procTopN {
		procs = procs[:procTopN]
	}
	return procs
}

// ---------- 网络流量 ----------

// readNetCounters 读取 /proc/net/dev，返回各网卡累计收发字节与总量
func readNetCounters() (map[string]netCounter, uint64, uint64, error) {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()

	ifaces := map[string]netCounter{}
	var totalRx, totalTx uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.Contains(line, ":") {
			continue // 跳过表头
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		fields := strings.Fields(parts[1])
		if len(fields) < 9 {
			continue
		}
		rx, _ := strconv.ParseUint(fields[0], 10, 64)
		tx, _ := strconv.ParseUint(fields[8], 10, 64)
		ifaces[name] = netCounter{rx: rx, tx: tx}
		totalRx += rx
		totalTx += tx
	}
	return ifaces, totalRx, totalTx, nil
}

// buildNetwork 用两次采样的差值计算实时速率（字节/秒）
func buildNetwork(prev, cur rawState, primed bool) NetStat {
	out := NetStat{
		TotalRx:    cur.rx,
		TotalTx:    cur.tx,
		Interfaces: make(map[string]NetIface, len(cur.ifaces)),
	}
	if !primed || cur.at.Before(prev.at) {
		for name, c := range cur.ifaces {
			out.Interfaces[name] = NetIface{Rx: c.rx, Tx: c.tx}
		}
		return out
	}
	secs := cur.at.Sub(prev.at).Seconds()
	if secs > 0 {
		// 计数器重置（容器/网卡重建）时差值为负，按 0 处理
		if cur.rx >= prev.rx {
			out.RxRate = float64(cur.rx-prev.rx) / secs
		}
		if cur.tx >= prev.tx {
			out.TxRate = float64(cur.tx-prev.tx) / secs
		}
	}
	for name, c := range cur.ifaces {
		ni := NetIface{Rx: c.rx, Tx: c.tx}
		if p, ok := prev.ifaces[name]; ok && secs > 0 {
			if c.rx >= p.rx {
				ni.RxRate = float64(c.rx-p.rx) / secs
			}
			if c.tx >= p.tx {
				ni.TxRate = float64(c.tx-p.tx) / secs
			}
		}
		out.Interfaces[name] = ni
	}
	return out
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

// ---------- 工具 ----------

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
