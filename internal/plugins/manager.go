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

package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"iotapanel/internal/config"
)

const (
	readinessTimeout = 6 * time.Second
	// maxLogBytes 插件日志单文件上限（超限启动时轮转保留一份 .1）
	maxLogBytes = 20 << 20
)

// pluginEnvAllowlist 是允许透传给插件进程的宿主环境变量白名单。
//
// 为什么必须白名单：旧实现用 os.Environ() 全量继承，导致面板的 JWT_SECRET
// （会话签名密钥）出现在每一个插件进程的环境里——装一个第三方插件，或在内置终端
// 里敲一句 env，密钥就到手了。插件只应拿到运行所必需的变量。
//
// Windows 项（SystemRoot/windir/COMSPEC/PATHEXT 等）不可省：缺了它们，
// 子进程可能找不到系统 DLL 与命令解释器。
var pluginEnvAllowlist = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "TZ",
	"TMPDIR", "TEMP", "TMP",
	"SystemRoot", "SYSTEMROOT", "windir", "WINDIR", "COMSPEC", "PATHEXT",
	"USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA",
}

// pluginEnv 构造插件子进程的基础环境（白名单过滤后的宿主变量）。
func pluginEnv() []string {
	env := make([]string, 0, len(pluginEnvAllowlist)+8)
	for _, k := range pluginEnvAllowlist {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Store 是管理器依赖的持久化接口（由 db.DB 实现）。
type Store interface {
	IsInstalled(name string) bool
	IsKeepalive(name string) bool
	SetKeepalive(name string, v bool) error
}

// Port 返回插件监听端口（供网关与 API 层读取）。
func (rt *Runtime) Port() int { return rt.port }

// PID 返回插件进程号。
func (rt *Runtime) PID() int { return rt.pid }

// Bind 返回插件监听地址（网关连接目标；缺省 127.0.0.1）。
func (rt *Runtime) Bind() string {
	if rt.bind == "" {
		return "127.0.0.1"
	}
	return rt.bind
}

// PortMapEntry 对应 port-map.json 中的一条记录。
type PortMapEntry struct {
	Port      int    `json:"port"`
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`
}

// Runtime 描述一个正在运行的插件进程。
type Runtime struct {
	name      string
	cmd       *exec.Cmd
	port      int
	pid       int
	bind      string // manifest.bind（默认 127.0.0.1），网关连接目标
	startTick uint64 // unix 下 /proc/<pid>/stat 的启动节拍，防 PID 复用误杀
	startedAt time.Time
	adopted   bool // 核心启动时认领的残留进程
	lastUse   atomic.Int64
	// inflight 是当前正在使用该插件的请求数（网关转发期间 Pin，返回时 Unpin）。
	// 长连接（WebSocket / SSE / 大文件 / 长任务）没有新请求进来，只看 lastUse
	// 会在空闲时间到达时被误杀，因此空闲退出必须同时检查这个计数。
	inflight atomic.Int64
	timer    *time.Timer

	// ready 在「插件可服务」或「启动失败」时关闭，供并发冷启动的后来者等待，
	// 避免它们拿到一个端口尚未监听的实例（表现为随机 502）。
	ready    chan struct{}
	readyErr error

	// inproc 为 true 表示该插件运行在面板进程内（单进程模式），
	// srv/stopFn 由 launchInProc 填充；cmd 为空。
	inproc bool
	srv    *http.Server
	stopFn func()
}

type Status struct {
	Running   bool   `json:"running"`
	Port      int    `json:"port"`
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`
	// Adopted 表示该进程是核心重启后认领的既有进程（不是本次核心拉起的）。
	// 界面上据此显示「已接管」，运维才知道重启核心不会导致插件重启。
	Adopted bool `json:"adopted"`
}

type Manager struct {
	Home   string
	PortLo int
	PortHi int
	store  Store
	log    *slog.Logger
	mu     sync.Mutex
	// runtimes 只保存「已就绪」的插件；启动中的调用记在 starting 里，
	// 保证冷启动期间的磁盘/exec/等端口都不必占着全局锁（否则一个慢插件会卡住全站）。
	runtimes map[string]*Runtime
	starting map[string]*startCall
	// reserved 是「正在启动、尚未登记到 runtimes」的端口预留表（端口 -> 插件名）。
	// 并发冷启动时若不做预留，两个插件可能同时拿到同一个空闲端口，后启动的
	// 进程 bind 失败，而 waitPort 只看到端口在监听，会把先启动插件的端口误判成
	// 自己的就绪，请求就串到了别的插件上。
	reserved    map[int]string
	portMapPath string
	// idle 用原子量保存：设置页可在任意请求线程里改，而 Touch/armIdle 在别的线程读。
	idle atomic.Int64 // 纳秒；0 表示不自动退出
}

// startCall 表示一次进行中的冷启动，供并发请求等待同一个结果。
type startCall struct {
	done chan struct{}
	rt   *Runtime
	err  error
}

func NewManager(home string, idle time.Duration, portLo, portHi int, store Store, logger *slog.Logger) *Manager {
	m := &Manager{
		Home:        home,
		PortLo:      portLo,
		PortHi:      portHi,
		store:       store,
		log:         logger,
		runtimes:    map[string]*Runtime{},
		starting:    map[string]*startCall{},
		reserved:    map[int]string{},
		portMapPath: filepath.Join(home, "etc", "port-map.json"),
	}
	m.idle.Store(int64(idle))
	return m
}

// IdleTimeout 返回当前空闲退出时间（0 = 不自动退出）。
func (m *Manager) IdleTimeout() time.Duration { return time.Duration(m.idle.Load()) }

// IsStarting 报告该插件是否有正在进行的冷启动。
// 安装/更新插件前用它避开「一边拉起旧二进制、一边替换目录」的竞态。
func (m *Manager) IsStarting(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.starting[name]
	return ok
}

// SetIdle 动态调整空闲退出时间（设置页保存后调用）。
//
// 除了换数值，还必须补建计时器：从「0（不退出）」改成「30 分钟」时，
// 已经在跑的插件此前从未被武装过计时器，若只改数值，它们会永远不退出，
// 用户会以为设置没生效，只能重启核心。
func (m *Manager) SetIdle(d time.Duration) {
	m.idle.Store(int64(d))
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, rt := range m.runtimes {
		// 先停掉旧计时器：只改数值不重设的话，从 30 分钟改到 1 分钟不会生效，
		// 改成 0（不自动退出）也不会取消已经武装的计时器。
		if rt.timer != nil {
			rt.timer.Stop()
			rt.timer = nil
		}
		if d <= 0 || m.store.IsKeepalive(name) || rt.inflight.Load() > 0 {
			continue
		}
		m.armIdleLocked(rt)
	}
}

// Load 在核心启动时扫描 port-map.json：
// 端口仍被占用、且监听者确实是该插件进程的记录直接复用（不杀进程），其余清理；
// 随后把所有「启用保活但未运行」的插件自动拉起（自愈，覆盖 systemctl restart 误杀等场景）。
func (m *Manager) Load() {
	entries, err := m.readPortMap()
	if err != nil {
		m.log.Warn("读取 port-map.json 失败：本次不认领任何残留进程，映射将按实际情况重建", "err", err)
	}
	var adopted []*Runtime
	for name, e := range entries {
		// 按插件 manifest 的 bind 探测（支持 0.0.0.0 / 指定 IP 的插件，避免误判失效）
		bind := "127.0.0.1"
		pluginDir := filepath.Join(m.Home, "plugins", name)
		if mf, err := LoadManifest(pluginDir); err == nil && mf.Bind != "" {
			bind = mf.Bind
		}
		if e.Port <= 0 || !isListening(bind, e.Port) {
			m.log.Info("drop stale port-map entry", "plugin", name)
			continue
		}
		if !ownsPlugin(e.PID, pluginDir) {
			m.log.Warn("port-map 里的进程与插件入口不匹配，放弃认领（端口可能已被其它服务占用）",
				"plugin", name, "port", e.Port, "pid", e.PID)
			continue
		}
		// 沿用记录里的原始启动时间：状态页显示的是插件真实启动时刻，而不是核心重启时刻
		startedAt := time.Now()
		if t, perr := time.Parse(time.RFC3339, e.StartedAt); perr == nil {
			startedAt = t
		}
		rt := &Runtime{name: name, port: e.Port, pid: e.PID, bind: bind, startedAt: startedAt, adopted: true}
		rt.startTick, _ = procStartTick(e.PID)
		rt.lastUse.Store(time.Now().UnixNano())
		adopted = append(adopted, rt)
		m.log.Info("adopted running plugin", "plugin", name, "port", e.Port, "pid", e.PID)
	}

	m.mu.Lock()
	for _, rt := range adopted {
		m.runtimes[rt.name] = rt
		if !m.store.IsKeepalive(rt.name) {
			m.armIdleLocked(rt)
		}
	}
	m.savePortMapLocked()
	m.mu.Unlock()

	m.reviveKeepalive()
}

// reviveKeepalive 扫描已安装插件，把所有启用保活但未运行的插件冷启动。
func (m *Manager) reviveKeepalive() {
	entries, err := os.ReadDir(filepath.Join(m.Home, "plugins"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !m.store.IsKeepalive(name) {
			continue
		}
		m.mu.Lock()
		_, running := m.runtimes[name]
		m.mu.Unlock()
		if running {
			continue
		}
		m.log.Info("reviving keepalive plugin", "plugin", name)
		if _, err := m.Start(name); err != nil {
			m.log.Warn("revive keepalive plugin failed", "plugin", name, "err", err)
		}
	}
}

// Start 冷启动插件进程，等待端口就绪。
//
// 并发语义：同一插件的多个冷启动请求（例如同时打开多个页面标签）只会有一次真正
// 拉起，其余请求等在同一个 startCall 上——而不是拿到一个端口还没开始监听的
// 实例去发请求（那会 502）。
//
// 锁语义：全局锁只用于读写两张表（runtimes / starting）。读 manifest、探测端口、
// fork+exec、等端口全部在锁外完成。旧实现从查表一路持锁到 exec，任一插件冷启动
// 期间（最长 6 秒）所有插件的请求都在排队，磁盘一抖全站卡顿。
func (m *Manager) Start(name string) (*Runtime, error) {
	m.mu.Lock()
	if rt, ok := m.runtimes[name]; ok {
		// 核心启动时认领的残留进程没有 reap goroutine：它若已经崩溃，状态页会永远显示
		// 「运行中」。这里在真正使用前核对一次进程身份，死了就清掉条目并重新拉起。
		if rt.adopted && !sameProcess(rt) {
			delete(m.runtimes, name)
			if rt.timer != nil {
				rt.timer.Stop()
				rt.timer = nil
			}
			m.savePortMapLocked()
			m.log.Info("adopted plugin process exited, relaunching", "plugin", name, "pid", rt.pid)
		} else {
			m.mu.Unlock()
			return waitReady(name, rt)
		}
	}
	if sc, ok := m.starting[name]; ok {
		m.mu.Unlock()
		select {
		case <-sc.done:
			if sc.err != nil {
				return nil, sc.err
			}
			return sc.rt, nil
		case <-time.After(readinessTimeout + 5*time.Second):
			return nil, fmt.Errorf("插件 %s 正在启动，等待超时", name)
		}
	}
	sc := &startCall{done: make(chan struct{})}
	m.starting[name] = sc
	m.mu.Unlock()

	rt, err := m.launch(name)

	m.mu.Lock()
	delete(m.starting, name)
	sc.rt, sc.err = rt, err
	if err == nil {
		m.runtimes[name] = rt
		if m.reserved[rt.port] == name {
			delete(m.reserved, rt.port)
		}
		m.savePortMapLocked()
	}
	m.mu.Unlock()
	close(sc.done)
	if err != nil {
		return nil, err
	}

	// 进程退出时立刻清理运行条目：防止死进程残留（网关持续 502），
	// 也避免空闲计时器对已死进程触发 killProc 而误伤被复用 PID 的无辜进程。
	if rt.cmd != nil {
		go m.reap(name, rt)
	}

	if !m.store.IsKeepalive(name) {
		m.mu.Lock()
		if cur, ok := m.runtimes[name]; ok && cur == rt {
			m.armIdleLocked(rt)
		}
		m.mu.Unlock()
	}
	m.log.Info("plugin started", "plugin", name, "port", rt.port, "pid", rt.pid)
	return rt, nil
}

// waitReady 等待一个已登记的 Runtime 就绪。
func waitReady(name string, rt *Runtime) (*Runtime, error) {
	if rt.ready == nil { // 认领的残留进程：端口已在监听，无需等待
		return rt, nil
	}
	select {
	case <-rt.ready:
		if rt.readyErr != nil {
			return nil, rt.readyErr
		}
		return rt, nil
	case <-time.After(readinessTimeout + 2*time.Second):
		return nil, fmt.Errorf("插件 %s 正在启动，等待超时", name)
	}
}

// launch 完成一次真正的冷启动：解析 manifest、分配端口、拉起进程、等待端口就绪。
// 全程不持全局锁；任何一步失败都会自行清理已拉起的进程。
func (m *Manager) launch(name string) (*Runtime, error) {
	if !m.store.IsInstalled(name) {
		return nil, fmt.Errorf("插件未安装: %s", name)
	}
	pluginDir := filepath.Join(m.Home, "plugins", name)
	mf, err := LoadManifest(pluginDir)
	if err != nil {
		return nil, err
	}
	// 端口分配要遍历当前占用（内存 + 端口探测），只需短暂持锁
	m.mu.Lock()
	port, err := m.allocPortLocked(mf.Bind)
	if err == nil {
		if m.reserved == nil {
			m.reserved = map[int]string{}
		}
		// 预留端口：从这一刻到插件登记进 runtimes 之前，别的冷启动不得再选它。
		m.reserved[port] = name
	}
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// 失败路径必须释放预留；成功路径把预留交给 Start 在登记 runtimes 后释放。
	launched := false
	defer func() {
		if launched {
			return
		}
		m.mu.Lock()
		if m.reserved[port] == name {
			delete(m.reserved, port)
		}
		m.mu.Unlock()
	}()

	// 单进程模式（0.4.0-beta.1）：官方内置插件直接链接在面板二进制里，
	// 作为进程内 http.Handler 挂在本进程的独立监听端口上——一个进程承载多个插件，
	// 不再为每个插件 fork 子进程。非内置（第三方外部进程）插件仍走原有子进程路径。
	if def, ok := builtinPlugins[name]; ok {
		rt, err := m.launchInProc(name, mf, port, def)
		if err != nil {
			return nil, err
		}
		launched = true
		return rt, nil
	}

	cmdPath := filepath.Join(pluginDir, mf.Command)
	if _, err := os.Stat(cmdPath); err != nil {
		// Windows 兜底：manifest 写的是 bin/foo 而磁盘上是 bin/foo.exe 时也能启动。
		if runtime.GOOS == "windows" && !strings.HasSuffix(cmdPath, ".exe") {
			if _, e2 := os.Stat(cmdPath + ".exe"); e2 == nil {
				cmdPath += ".exe"
			} else {
				return nil, fmt.Errorf("插件入口不存在: %s", mf.Command)
			}
		} else {
			return nil, fmt.Errorf("插件入口不存在: %s", mf.Command)
		}
	}
	logPath := filepath.Join(m.Home, "logs", "plugins", name+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建插件日志目录失败: %w", err)
	}
	rotateLog(logPath, maxLogBytes)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(cmdPath, mf.Args...)
	cmd.Dir = pluginDir
	// 关键：白名单方式注入环境，绝不透传面板自身进程的全部变量（含 JWT_SECRET）
	cmd.Env = append(pluginEnv(),
		"PLUGIN_PORT="+strconv.Itoa(port),
		"PLUGIN_BIND="+mf.Bind,
		"PLUGIN_NAME="+name,
		"PANEL_HOME="+m.Home,
		"IOTAPANEL_VERSION="+config.Version,
	)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("启动插件进程失败: %w", err)
	}
	fmt.Fprintf(logFile, "\n=== [%s] start, port=%d, pid=%d, %s ===\n",
		name, port, cmd.Process.Pid, time.Now().Format(time.RFC3339))
	_ = logFile.Close()

	rt := &Runtime{
		name: name, cmd: cmd, port: port, pid: cmd.Process.Pid, bind: mf.Bind,
		startedAt: time.Now(), ready: make(chan struct{}),
	}
	rt.startTick, _ = procStartTick(rt.pid)
	rt.lastUse.Store(time.Now().UnixNano())

	if err := waitPort(mf.Bind, port, readinessTimeout); err != nil {
		rt.readyErr = fmt.Errorf("插件启动超时（%v）：%s", readinessTimeout, startupTail(logPath))
		close(rt.ready)
		killProc(rt)
		_ = cmd.Wait()
		return nil, rt.readyErr
	}
	if !sameProcess(rt) {
		rt.readyErr = fmt.Errorf("插件启动后立即退出：%s", startupTail(logPath))
		close(rt.ready)
		killProc(rt)
		_ = cmd.Wait()
		return nil, rt.readyErr
	}
	close(rt.ready)
	launched = true
	return rt, nil
}

// launchInProc 以进程内 HTTP 服务的方式启动内置插件（单进程多插件模式）。
// 插件 handler 由面板进程直接调用，监听端口仅用于复用现有网关/健康检查逻辑
// （同进程回环端口，不产生任何子进程）。
func (m *Manager) launchInProc(name string, mf *Manifest, port int, def builtinDef) (*Runtime, error) {
	logPath := filepath.Join(m.Home, "logs", "plugins", name+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建插件日志目录失败: %w", err)
	}
	rotateLog(logPath, maxLogBytes)
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		fmt.Fprintf(f, "=== [%s] start (in-process), port=%d, %s ===\n", name, port, time.Now().Format(time.RFC3339))
		_ = f.Close()
	}
	// 内置插件以 os.Getenv("PANEL_HOME") 定位数据目录：面板进程统一注入当前 Home。
	_ = os.Setenv("PANEL_HOME", m.Home)

	bind := mf.Bind
	if bind == "" {
		bind = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("内置插件监听失败: %w", err)
	}
	srv := &http.Server{Handler: def.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	rt := &Runtime{
		name: name, port: port, pid: os.Getpid(), bind: bind,
		startedAt: time.Now(), ready: make(chan struct{}),
		inproc: true, srv: srv, stopFn: def.stop,
	}
	rt.lastUse.Store(time.Now().UnixNano())
	close(rt.ready)
	return rt, nil
}

// stopRuntime 停止一个 Runtime：进程内插件关闭其 handler/服务器，外部插件发信号杀掉。
func (m *Manager) stopRuntime(rt *Runtime) {
	if rt == nil {
		return
	}
	if !rt.inproc {
		killProc(rt)
		return
	}
	if rt.stopFn != nil {
		rt.stopFn()
	}
	if rt.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = rt.srv.Shutdown(ctx)
		_ = rt.srv.Close()
	}
}

// startupTail 取插件日志末尾若干行，用于拼「启动失败」的原因。
func startupTail(logPath string) string {
	tail, err := tailLog(logPath, 20)
	if err != nil {
		return "插件日志不可读"
	}
	if s := strings.TrimSpace(tail); s != "" {
		return s
	}
	return "插件无任何输出，可能是入口程序立即退出"
}

// reap 在插件进程退出后清理运行条目。
func (m *Manager) reap(name string, rt *Runtime) {
	_ = rt.cmd.Wait()
	m.mu.Lock()
	if cur, ok := m.runtimes[name]; ok && cur == rt {
		delete(m.runtimes, name)
		if cur.timer != nil {
			cur.timer.Stop()
		}
		m.savePortMapLocked()
	}
	m.mu.Unlock()
	m.log.Info("plugin process exited, entry cleaned", "plugin", name, "pid", rt.pid)
}

// Stop 停止插件进程并清理端口映射。
func (m *Manager) Stop(name string) error {
	m.mu.Lock()
	rt, ok := m.runtimes[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("插件未在运行: %s", name)
	}
	delete(m.runtimes, name)
	if rt.timer != nil {
		rt.timer.Stop()
	}
	m.savePortMapLocked()
	m.mu.Unlock()
	m.stopRuntime(rt)
	m.log.Info("plugin stopped", "plugin", name, "pid", rt.pid)
	return nil
}

// Restart 重启插件（保活设置不受影响）。
func (m *Manager) Restart(name string) error {
	_ = m.Stop(name)
	_, err := m.Start(name)
	return err
}

// Touch 记录插件活跃时间并重置空闲计时器（事件驱动，无常驻轮询）。
func (m *Manager) Touch(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, ok := m.runtimes[name]
	if !ok || rt == nil {
		return
	}
	rt.lastUse.Store(time.Now().UnixNano())
	if idle := m.IdleTimeout(); rt.timer != nil && idle > 0 && !m.store.IsKeepalive(name) {
		rt.timer.Reset(idle)
	}
}

// PinRuntime 标记一次「在途请求」开始（网关转发前调用，必须与 UnpinRuntime 成对）。
//
// 为什么要单独计数而不是只 Touch：WebSocket、SSE、大文件下载、Docker pull 这类
// 请求可能持续几分钟到几十分钟，期间没有新的 HTTP 请求进来，只看 lastUse 会让
// 空闲退出在连接中途把插件杀掉。在途期间直接停掉空闲计时器，最后一个请求结束时
// 再重新武装。
func (m *Manager) PinRuntime(rt *Runtime) {
	if rt == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.runtimes[rt.name]
	if !ok || cur != rt {
		return // 已被停止/替换，不要给旧 Runtime 记数
	}
	rt.inflight.Add(1)
	if rt.timer != nil {
		rt.timer.Stop()
		rt.timer = nil
	}
	rt.lastUse.Store(time.Now().UnixNano())
}

// UnpinRuntime 标记一次在途请求结束；没有在途请求后按空闲策略重新武装计时器。
func (m *Manager) UnpinRuntime(rt *Runtime) {
	if rt == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.runtimes[rt.name]
	if !ok || cur != rt {
		return
	}
	if rt.inflight.Add(-1) > 0 {
		return
	}
	rt.inflight.Store(0)
	rt.lastUse.Store(time.Now().UnixNano())
	if !m.store.IsKeepalive(rt.name) {
		m.armIdleLocked(rt)
	}
}

// Status 返回插件运行状态。
func (m *Manager) Status(name string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked(name)
}

// StatusAll 一次性返回全部插件的运行状态快照。
// 状态页/列表页要读多个插件，逐个调 Status 会反复加解锁（O(N²) 的锁竞争）。
func (m *Manager) StatusAll(names []string) map[string]Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Status, len(names))
	for _, n := range names {
		out[n] = m.statusLocked(n)
	}
	return out
}

// statusLocked 是 Status/StatusAll 的共用实现（调用方须持锁）。
func (m *Manager) statusLocked(name string) Status {
	if rt, ok := m.runtimes[name]; ok {
		// 认领的残留进程没有 reap goroutine：进程死掉后条目会一直留着，
		// 状态页显示「运行中」而网关请求实际会 502。这里顺手核对并清理。
		if rt.adopted && !sameProcess(rt) {
			delete(m.runtimes, name)
			if rt.timer != nil {
				rt.timer.Stop()
				rt.timer = nil
			}
			m.savePortMapLocked()
			m.log.Info("adopted plugin process exited, entry cleaned", "plugin", name, "pid", rt.pid)
			return Status{Running: false}
		}
		return Status{Running: true, Port: rt.port, PID: rt.pid,
			StartedAt: rt.startedAt.Format(time.RFC3339), Adopted: rt.adopted}
	}
	return Status{Running: false}
}

// ApplyKeepalive 在运行中切换保活状态：
// 开启则取消空闲计时器；关闭则按当前空闲策略重新武装。
func (m *Manager) ApplyKeepalive(name string, enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, ok := m.runtimes[name]
	if !ok || rt == nil {
		return
	}
	if enabled {
		if rt.timer != nil {
			rt.timer.Stop()
			rt.timer = nil
		}
		m.log.Info("plugin keepalive enabled", "plugin", name)
	} else {
		if rt.timer == nil {
			m.armIdleLocked(rt)
			m.log.Info("plugin keepalive disabled, idle timer armed", "plugin", name)
		}
	}
}

// Shutdown 处理核心退出：仅停止未开启保活的插件，保活插件进程保留（核心重启后由 Load 复用）。
//
// 停止是并行的：killProc 对每个插件最多要等 3 秒优雅退出，串行会让退出时间随插件数量线性增长
// （六个插件就是 18 秒，systemd 的 TimeoutStopSec 未必等得起）。
func (m *Manager) Shutdown() {
	m.mu.Lock()
	var victims []string
	for name, rt := range m.runtimes {
		if !m.store.IsKeepalive(name) {
			victims = append(victims, name)
		} else {
			m.log.Info("keep plugin alive across core shutdown", "plugin", name, "pid", rt.pid)
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, n := range victims {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			_ = m.Stop(name)
		}(n)
	}
	wg.Wait()
}

// ---------- 内部 ----------

func (m *Manager) armIdleLocked(rt *Runtime) {
	idle := m.IdleTimeout()
	if idle <= 0 {
		return
	}
	// 首次武装时扣除「已经空闲掉的时间」。
	// 不扣的话，计时器按完整 idle 起跳、到点才发现刚被访问过又顺延一轮，
	// 最坏情况下「5 分钟空闲退出」会拖成 10 分钟，与设置页的承诺对不上。
	if since := time.Since(time.Unix(0, rt.lastUse.Load())); since > 0 && since < idle {
		idle -= since
	}
	rt.timer = time.AfterFunc(idle, func() {
		m.mu.Lock()
		cur, ok := m.runtimes[rt.name]
		if !ok || cur != rt {
			m.mu.Unlock()
			return
		}
		if m.store.IsKeepalive(rt.name) {
			m.mu.Unlock()
			return
		}
		// 计时器已触发但回调排队期间用户把空闲退出改成了 0（不自动退出）：
		// 此时不能再按旧策略删进程，否则「关掉空闲退出」形同虚设。
		if m.IdleTimeout() <= 0 {
			rt.timer = nil
			m.mu.Unlock()
			return
		}
		// 有在途请求（WebSocket / SSE / 大文件 / 长任务）时绝不杀进程；
		// 计时器就此结束，等最后一个请求 Unpin 时重新武装。
		if rt.inflight.Load() > 0 {
			m.mu.Unlock()
			return
		}
		// 计时器触发时刻可能被其它 goroutine 顺延过一次，按最后活跃时间再判
		if remain := m.IdleTimeout(); remain > 0 && time.Since(time.Unix(0, rt.lastUse.Load())) < remain {
			rt.timer.Reset(remain) // 刚被 Touch 过，顺延
			m.mu.Unlock()
			return
		}
		delete(m.runtimes, rt.name)
		m.savePortMapLocked()
		m.mu.Unlock()
		m.stopRuntime(rt)
		m.log.Info("plugin idle-exited, memory released", "plugin", rt.name)
	})
}

// allocPortLocked 在端口池中寻找未被本管理器与系统占用的端口。
// bind 用于探测：插件监听 0.0.0.0 / 指定 IP 时也检查对应地址，避免端口冲突。
func (m *Manager) allocPortLocked(bind string) (int, error) {
	if bind == "" {
		bind = "127.0.0.1"
	}
	for p := m.PortLo; p <= m.PortHi; p++ {
		if _, reserved := m.reserved[p]; reserved {
			continue
		}
		inUse := false
		for _, rt := range m.runtimes {
			if rt.port == p {
				inUse = true
				break
			}
		}
		if inUse || isListening("127.0.0.1", p) || (bind != "127.0.0.1" && isListening(bind, p)) {
			continue
		}
		return p, nil
	}
	return 0, errors.New("插件端口池已耗尽")
}

// readPortMap 读取 port-map.json。
//
// 解析失败必须报错而不是静默返回空映射：这份文件决定「核心重启后要不要认领残留进程」，
// 静默当空处理会让保活插件变成孤儿进程占着端口，而用户在界面上看不到任何异常。
// 损坏的文件另存为 .corrupt 留证，避免下次写盘直接覆盖掉排查线索。
func (m *Manager) readPortMap() (map[string]PortMapEntry, error) {
	out := map[string]PortMapEntry{}
	data, err := os.ReadFile(m.portMapPath)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil // 首次运行，正常
		}
		return out, err
	}
	if len(data) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		_ = os.Rename(m.portMapPath, m.portMapPath+".corrupt")
		return map[string]PortMapEntry{}, fmt.Errorf("port-map.json 内容损坏（已留存为 port-map.json.corrupt）: %w", err)
	}
	return out, nil
}

// savePortMapLocked 把当前运行中的插件写入 port-map.json（临时文件 + 原子替换）。
func (m *Manager) savePortMapLocked() {
	out := map[string]PortMapEntry{}
	for name, rt := range m.runtimes {
		if rt.inproc {
			continue // 进程内插件随面板进程退出，无需 port-map 认领
		}
		out[name] = PortMapEntry{
			Port:      rt.port,
			PID:       rt.pid,
			StartedAt: rt.startedAt.Format(time.RFC3339),
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		m.log.Warn("序列化端口映射失败", "err", err)
		return
	}
	dir := filepath.Dir(m.portMapPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.log.Warn("创建端口映射目录失败", "path", dir, "err", err)
		return
	}
	tmp := m.portMapPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		m.log.Warn("写入端口映射失败（重启后可能无法认领插件进程）", "path", tmp, "err", err)
		return
	}
	if err := os.Rename(tmp, m.portMapPath); err != nil {
		m.log.Warn("替换端口映射失败（重启后可能无法认领插件进程）", "path", m.portMapPath, "err", err)
	}
}

// waitPort 在超时时间内轮询 TCP 端口，等待插件进程就绪。
func waitPort(bind string, port int, timeout time.Duration) error {
	addr := net.JoinHostPort(bind, strconv.Itoa(port))
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("timeout waiting for plugin port")
}

// isListening 探测指定地址的 TCP 端口是否已被监听。
func isListening(host string, port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// killProc 向插件进程发送 SIGTERM，最多等待 3 秒后 SIGKILL。
// 发送前校验进程启动时间：PID 已被系统回收复用时绝不向无关进程发信号。
// 使用 os.FindProcess + Signal（跨平台，Windows 亦可编译运行）。
func killProc(rt *Runtime) {
	if rt.pid <= 0 {
		return
	}
	proc, err := os.FindProcess(rt.pid)
	if err != nil {
		return
	}
	if !sameProcess(rt) {
		return // 原进程已不存在 / PID 被复用
	}
	if runtime.GOOS == "windows" {
		// Windows 上没有可被捕获的 SIGTERM：Signal(syscall.SIGTERM) 直接报错并被忽略，
		// 再空等 3 秒优雅窗口纯属浪费（每次 stop / restart / 卸载都白等 3 秒）。
		_ = proc.Kill()
		return
	}
	_ = proc.Signal(syscall.SIGTERM)
	for i := 0; i < 30; i++ { // 最多等 3 秒优雅退出
		time.Sleep(100 * time.Millisecond)
		if !sameProcess(rt) {
			return // 原进程已退出（或 PID 被复用），不再处理
		}
	}
	_ = proc.Signal(syscall.SIGKILL)
}

// sameProcess 确认 PID 仍是 Runtime 当初拉起的那个进程：
// 优先比较 /proc 启动节拍（unix）；无法获取时退化为存活探测。
func sameProcess(rt *Runtime) bool {
	if rt.startTick > 0 {
		if tick, ok := procStartTick(rt.pid); !ok || tick != rt.startTick {
			return false
		}
		return true
	}
	return processAlive(rt.pid)
}

// tailLog 读取日志文件最后 n 行（启动失败诊断用）。
func tailLog(path string, n int) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n"), nil
}

// rotateLog 简单轮转：文件超过 maxBytes 时把当前文件改名为 .1（覆盖旧的 .1）。
// 在每次打开日志前调用，防止日志无限增长。
func rotateLog(path string, maxBytes int64) {
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxBytes {
		_ = os.Rename(path, path+".1")
	}
}
