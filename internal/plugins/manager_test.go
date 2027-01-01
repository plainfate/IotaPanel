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
	"bytes"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// mockStore 实现 Store 接口，供管理器单元测试使用。
type mockStore struct {
	installed map[string]bool
	keepalive map[string]bool
}

func newMockStore() *mockStore {
	return &mockStore{installed: map[string]bool{}, keepalive: map[string]bool{}}
}
func (m *mockStore) IsInstalled(name string) bool           { return m.installed[name] }
func (m *mockStore) IsKeepalive(name string) bool           { return m.keepalive[name] }
func (m *mockStore) SetKeepalive(name string, v bool) error { m.keepalive[name] = v; return nil }

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestIsListening(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if !isListening("127.0.0.1", port) {
		t.Fatalf("listening port %d not detected", port)
	}
	// 释放后不应再被判定为占用
	closedPort := port
	ln.Close()
	if isListening("127.0.0.1", closedPort) {
		t.Fatalf("closed port %d still detected", closedPort)
	}
}

func TestRotateLog(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 100), 0o644); err != nil {
		t.Fatal(err)
	}
	rotateLog(p, 50) // 超限 → 轮转
	if _, err := os.Stat(p); err == nil {
		t.Fatal("original log should be renamed away")
	}
	if _, err := os.Stat(p + ".1"); err != nil {
		t.Fatal("rotated backup missing")
	}
	rotateLog(p, 50) // 文件不存在 → 应无副作用、不报错
	rotateLog(p+".1", 50)
}

func TestAllocPortSkipsOccupied(t *testing.T) {
	m := NewManager(t.TempDir(), time.Minute, 20000, 20100, newMockStore(), testLogger())
	// 占用池内一个端口
	ln, err := net.Listen("tcp", "127.0.0.1:20055")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	p1, err := m.allocPortLocked("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if p1 == 20055 {
		t.Fatal("allocated an occupied port")
	}
	// 占用后（模拟插件占用），再次分配不得重复
	rt := &Runtime{name: "x", port: p1}
	m.runtimes["x"] = rt
	p2, err := m.allocPortLocked("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if p2 == p1 {
		t.Fatalf("allocated the same port twice: %d", p2)
	}
}

// TestHelperProcessSleep 是一个「自我派生」的子进程入口：
// 测试会以自身可执行文件 + 环境变量标记的方式启动它，让它睡眠若干秒。
// 这样无需依赖外部的 sleep/sh 命令，Windows/macOS/Linux 皆可运行。
func TestHelperProcessSleep(t *testing.T) {
	if os.Getenv("GO_TEST_HELPER_SLEEP") != "1" {
		return // 作为普通测试运行时什么都不做
	}
	d, _ := time.ParseDuration(os.Getenv("GO_TEST_SLEEP_FOR"))
	if d <= 0 {
		d = 30 * time.Second
	}
	time.Sleep(d)
	os.Exit(0)
}

// startSleepProcess 启动一个真实存活的子进程（跨平台，不依赖外部命令）。
func startSleepProcess(t *testing.T, d time.Duration) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("获取测试二进制路径失败: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=TestHelperProcessSleep")
	cmd.Env = append(os.Environ(),
		"GO_TEST_HELPER_SLEEP=1",
		"GO_TEST_SLEEP_FOR="+d.String(),
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动辅助子进程失败: %v", err)
	}
	return cmd
}

func TestSameProcess(t *testing.T) {
	cmd := startSleepProcess(t, 30*time.Second)
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	rt := &Runtime{pid: cmd.Process.Pid}
	rt.startTick, _ = procStartTick(rt.pid)

	// 存活进程必须被认为「是同一进程」
	if !sameProcess(rt) {
		t.Fatal("存活进程应被判定为同一进程")
	}

	// 进程退出后不应再被认作同一进程（避免 PID 复用误杀无辜进程）。
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcess(rt) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Windows 上 processAlive 恒为 true（无轻量存活性查询），此处退化为跳过
	if runtime.GOOS == "windows" {
		t.Skip("Windows 无轻量进程存活查询，存活性判断退化为保守等待（见 process_windows.go）")
	}
	t.Fatal("已退出进程不应再被判定为同一进程")
}

// TestAllocPortSkipsReserved 守住端口预留：启动中的插件端口在登记进 runtimes 之前
// 也必须被跳过，否则并发冷启动的两个插件会拿到同一个端口。
func TestAllocPortSkipsReserved(t *testing.T) {
	m := NewManager(t.TempDir(), time.Minute, 20000, 20100, newMockStore(), testLogger())
	p1, err := m.allocPortLocked("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	m.reserved[p1] = "starting-plugin"
	p2, err := m.allocPortLocked("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if p2 == p1 {
		t.Fatalf("allocPortLocked 返回了已预留端口 %d", p1)
	}
}

// TestIdleExitSkipsInflight 守住「在途请求期间不空闲退出」。
func TestIdleExitSkipsInflight(t *testing.T) {
	m := NewManager(t.TempDir(), 40*time.Millisecond, 20000, 20100, newMockStore(), testLogger())
	rt := &Runtime{name: "x", port: 20000}
	rt.lastUse.Store(time.Now().UnixNano())
	m.runtimes["x"] = rt
	m.mu.Lock()
	m.armIdleLocked(rt)
	m.mu.Unlock()

	m.PinRuntime(rt)
	time.Sleep(150 * time.Millisecond)
	m.mu.Lock()
	_, still := m.runtimes["x"]
	m.mu.Unlock()
	if !still {
		t.Fatal("有在途请求时插件被空闲退出杀掉了")
	}

	m.UnpinRuntime(rt)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		_, ok := m.runtimes["x"]
		m.mu.Unlock()
		if !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("最后一个请求结束后空闲计时器没有重新武装")
}

// TestSetIdleRearmsAndCancels 守住 SetIdle 对已武装计时器生效：
// 改小要能提前退出，改成 0 要能取消自动退出。
func TestSetIdleRearmsAndCancels(t *testing.T) {
	m := NewManager(t.TempDir(), time.Hour, 20000, 20100, newMockStore(), testLogger())
	rt := &Runtime{name: "x", port: 20000}
	rt.lastUse.Store(time.Now().UnixNano())
	m.runtimes["x"] = rt
	m.mu.Lock()
	m.armIdleLocked(rt)
	m.mu.Unlock()

	m.SetIdle(40 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		_, ok := m.runtimes["x"]
		m.mu.Unlock()
		if !ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.mu.Lock()
	_, still := m.runtimes["x"]
	m.mu.Unlock()
	if still {
		t.Fatal("SetIdle 调小后计时器未重设，插件没有按时退出")
	}

	// 改成 0：已武装的计时器必须被取消。窗口取长一点，避免测试机调度延迟
	// 让计时器在 SetIdle(0) 之前就触发，变成测调度而不是测逻辑。
	m2 := NewManager(t.TempDir(), 200*time.Millisecond, 20000, 20100, newMockStore(), testLogger())
	rt2 := &Runtime{name: "y", port: 20001}
	rt2.lastUse.Store(time.Now().UnixNano())
	m2.runtimes["y"] = rt2
	m2.mu.Lock()
	m2.armIdleLocked(rt2)
	m2.mu.Unlock()
	m2.SetIdle(0)
	time.Sleep(350 * time.Millisecond)
	m2.mu.Lock()
	_, still = m2.runtimes["y"]
	m2.mu.Unlock()
	if !still {
		t.Fatal("SetIdle(0) 后插件仍被空闲退出")
	}
}

// TestAdoptedProcessDeathDetected 守住「核心重启后认领的保活插件崩溃能被发现」。
func TestAdoptedProcessDeathDetected(t *testing.T) {
	cmd := startSleepProcess(t, 30*time.Second)
	rt := &Runtime{name: "x", pid: cmd.Process.Pid, adopted: true}
	rt.startTick, _ = procStartTick(rt.pid)
	m := NewManager(t.TempDir(), time.Minute, 20000, 20100, newMockStore(), testLogger())
	m.runtimes["x"] = rt

	if st := m.Status("x"); !st.Running {
		t.Fatal("存活进程应显示运行中")
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()

	if st := m.Status("x"); st.Running {
		t.Fatal("已死亡的认领进程仍显示运行中")
	}
	m.mu.Lock()
	_, ok := m.runtimes["x"]
	m.mu.Unlock()
	if ok {
		t.Fatal("死亡的认领进程条目没有被清理")
	}
}
