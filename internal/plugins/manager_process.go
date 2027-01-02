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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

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
		if renameErr := os.Rename(m.portMapPath, m.portMapPath+".corrupt"); renameErr != nil {
			m.log.Warn("保存损坏的端口映射文件失败", "err", renameErr)
			return map[string]PortMapEntry{}, fmt.Errorf("port-map.json 内容损坏（改名留存也失败: %v）: %w", renameErr, err)
		}
		return map[string]PortMapEntry{}, fmt.Errorf("port-map.json 内容损坏（已留存为 port-map.json.corrupt）: %w", err)
	}
	return out, nil
}

// savePortMapLocked 把当前运行中的插件写入 port-map.json（临时文件 + 原子替换）。
func (m *Manager) savePortMapLocked() {
	out := map[string]PortMapEntry{}
	for name, rt := range m.runtimes {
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
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !time.Now().Before(deadline) {
			return errors.New("timeout waiting for plugin port")
		}
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		<-ticker.C
	}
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
		// 进程也可能在检查与 Kill 之间自行退出；失败只说明目标已不在。
		_ = proc.Kill()
		return
	}
	// 进程可能在检查与发信号之间退出；Signal 失败只说明目标已不在，后续 sameProcess 会确认。
	_ = proc.Signal(syscall.SIGTERM)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for i := 0; i < 30; i++ { // 最多等 3 秒优雅退出
		<-ticker.C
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
		if err := os.Rename(path, path+".1"); err != nil {
			log.Printf("[plugins] 轮转插件日志失败（%s）: %v", path, err)
		}
	}
}
