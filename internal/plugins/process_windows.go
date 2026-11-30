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

//go:build windows

package plugins

import (
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// stillActive 对应 Windows 的 STILL_ACTIVE 退出码（进程仍在运行）。
const stillActive = 259

// 访问权限位：优先用 Vista+ 的「受限查询」，老系统再退到完整查询权。
const (
	processQueryLimitedInformation = 0x1000
	processQueryInformation        = 0x0400
)

var (
	modkernel32                    = syscall.NewLazyDLL("kernel32.dll")
	procQueryFullProcessImageNameW = modkernel32.NewProc("QueryFullProcessImageNameW")
)

// openProcess 打开进程句柄（只用于查询，不请求写权限）。
func openProcess(pid int) (syscall.Handle, error) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		h, err = syscall.OpenProcess(processQueryInformation, false, uint32(pid))
	}
	return h, err
}

// processAlive 判断进程是否存活（GetExitCodeProcess == STILL_ACTIVE）。
//
// 旧实现恒返回 true：既让 killProc 每次都要空等满 3 秒优雅窗口，
// 也会对早已退出的 PID 继续发信号（而该 PID 可能已被系统分配给别的进程）。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := openProcess(pid)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// procStartTick 用进程创建时间充当「启动节拍」，用于确认 PID 仍是当初那个进程。
// 与 unix 的 /proc/<pid>/stat 字段语义一致：同一个进程恒定，PID 复用后会变。
func procStartTick(pid int) (uint64, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := openProcess(pid)
	if err != nil {
		return 0, false
	}
	defer syscall.CloseHandle(h)
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}
	return uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime), true
}

// procImagePath 取进程映像的完整路径（kernel32!QueryFullProcessImageNameW）。
// 失败返回空串——调用方必须把它当作「无法确认」处理，而不是当作匹配。
func procImagePath(pid int) string {
	h, err := openProcess(pid)
	if err != nil {
		return ""
	}
	defer syscall.CloseHandle(h)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r, _, _ := procQueryFullProcessImageNameW.Call(
		uintptr(h), 0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:size])
}

// ownsPlugin 判断 pid 对应的进程是否真的就是 pluginDir 下的插件程序。
//
// 为什么需要：核心重启后只凭 port-map.json 里的「端口在监听 + PID 存活」认领残留进程，
// 而 PID 会被系统回收。认领错了的后果是把用户请求代理到一个毫不相干的进程上
// （例如另一个服务），既泄露数据也难以排查。旧实现只判存活，等于没校验。
//
// 取不到映像路径时返回 false（拒绝认领）：宁可把一个插件重新冷启动，
// 也不要把流量交给一个身份不明的进程。
func ownsPlugin(pid int, pluginDir string) bool {
	exe := procImagePath(pid)
	if exe == "" {
		return false
	}
	rel, err := filepath.Rel(pluginDir, exe)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
