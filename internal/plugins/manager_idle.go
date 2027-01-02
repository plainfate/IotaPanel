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
	"time"
)

// IdleTimeout 返回当前空闲退出时间（0 = 不自动退出）。
func (m *Manager) IdleTimeout() time.Duration { return time.Duration(m.idle.Load()) }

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
		killProc(rt)
		m.log.Info("plugin idle-exited, memory released", "plugin", rt.name)
	})
}
