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
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"iotapanel/internal/config"
)

const (
	readinessTimeout = 6 * time.Second
	// maxLogBytes 插件日志单文件上限（超限启动时轮转保留一份 .1）
	maxLogBytes = 20 << 20
)

// ErrNotRunning 表示停止目标本来就没有在运行。重启、卸载、关闭时可以把它
// 当成正常情况，其他停止错误则必须向上返回或记录。
var ErrNotRunning = errors.New("插件未在运行")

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

// IsStarting 报告该插件是否有正在进行的冷启动。
// 安装/更新插件前用它避开「一边拉起旧二进制、一边替换目录」的竞态。
func (m *Manager) IsStarting(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.starting[name]
	return ok
}

// WaitStarting 等待指定插件当前的启动流程结束。
//
// 没有启动中的调用时立即返回；ctx 超时返回 ctx.Err()，由调用方决定是否重试。
// 调用方不应在持有安装锁时等待，避免一个慢插件阻塞其他安装/更新。
func (m *Manager) WaitStarting(ctx context.Context, name string) error {
	m.mu.Lock()
	sc := m.starting[name]
	m.mu.Unlock()
	if sc == nil {
		return nil
	}
	select {
	case <-sc.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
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
		// 取不到启动节拍时保持 0，sameProcess 会退化为进程存活探测。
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
	go m.reap(name, rt)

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
	cmdPath := filepath.Join(pluginDir, mf.Command)
	if _, err := os.Stat(cmdPath); err != nil {
		// Windows 兜底：manifest 写的是 bin/foo 而磁盘上是 bin/foo.exe 时也能启动。
		// 正规打包流程（build.sh）会给 Windows 目标同时改好后缀，这里只是容错，
		// 覆盖「手动拷贝插件目录」这类不经过打包脚本的路径。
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
		if closeErr := logFile.Close(); closeErr != nil {
			m.log.Warn("关闭插件日志文件失败", "plugin", name, "err", closeErr)
		}
		return nil, fmt.Errorf("启动插件进程失败: %w", err)
	}
	fmt.Fprintf(logFile, "\n=== [%s] start, port=%d, pid=%d, %s ===\n",
		name, port, cmd.Process.Pid, time.Now().Format(time.RFC3339))
	// 子进程已持有自己的句柄副本，父进程这份要立刻关掉，
	// 否则每次冷启动都泄漏一个 fd（日志轮转也会因此失败）
	if err := logFile.Close(); err != nil {
		m.log.Warn("关闭插件日志文件失败（子进程已启动）", "plugin", name, "err", err)
	}

	rt := &Runtime{
		name: name, cmd: cmd, port: port, pid: cmd.Process.Pid, bind: mf.Bind,
		startedAt: time.Now(), ready: make(chan struct{}),
	}
	// 取不到启动节拍时保持 0，sameProcess 会退化为进程存活探测。
	rt.startTick, _ = procStartTick(rt.pid)
	rt.lastUse.Store(time.Now().UnixNano())

	// 等端口就绪（冷启动等待窗口）。失败原因挂在 rt.readyErr 上再关闭 ready，
	// 让所有等待者拿到同一个原因，而不是各自去猜。
	if err := waitPort(mf.Bind, port, readinessTimeout); err != nil {
		rt.readyErr = fmt.Errorf("插件启动超时（%v）：%s", readinessTimeout, startupTail(logPath))
		close(rt.ready)
		killProc(rt)
		if err := cmd.Wait(); err != nil {
			m.log.Debug("回收启动超时的插件进程", "plugin", name, "err", err)
		}
		return nil, rt.readyErr
	}
	// 端口「有人在听」不等于「我们的插件在听」：若插件 bind 失败已退出，而恰好有别的
	// 进程占着这个端口，waitPort 会误判就绪，请求就会串到别的服务上。这里复核一次
	// 进程身份；已退出的直接判启动失败。
	if !sameProcess(rt) {
		rt.readyErr = fmt.Errorf("插件启动后立即退出：%s", startupTail(logPath))
		close(rt.ready)
		killProc(rt)
		if err := cmd.Wait(); err != nil {
			m.log.Debug("回收启动失败的插件进程", "plugin", name, "err", err)
		}
		return nil, rt.readyErr
	}
	close(rt.ready)
	launched = true
	return rt, nil
}

// reap 在插件进程退出后清理运行条目。
func (m *Manager) reap(name string, rt *Runtime) {
	if err := rt.cmd.Wait(); err != nil {
		m.log.Debug("插件进程退出", "plugin", name, "err", err)
	}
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
		return fmt.Errorf("%w: %s", ErrNotRunning, name)
	}
	delete(m.runtimes, name)
	if rt.timer != nil {
		rt.timer.Stop()
	}
	m.savePortMapLocked()
	m.mu.Unlock()
	killProc(rt)
	m.log.Info("plugin stopped", "plugin", name, "pid", rt.pid)
	return nil
}

// Restart 重启插件（保活设置不受影响）。
func (m *Manager) Restart(name string) error {
	if err := m.Stop(name); err != nil && !errors.Is(err, ErrNotRunning) {
		return err
	}
	_, err := m.Start(name)
	return err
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
			if err := m.Stop(name); err != nil && !errors.Is(err, ErrNotRunning) {
				m.log.Warn("停止插件失败", "plugin", name, "err", err)
			}
		}(n)
	}
	wg.Wait()
}

// ---------- 内部 ----------
