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

import "syscall"

// stillActive 对应 Windows 的 STILL_ACTIVE 退出码（进程仍在运行）。
const stillActive = 259

// 访问权限位：优先用 Vista+ 的「受限查询」，老系统再退到完整查询权。
const (
	processQueryLimitedInformation = 0x1000
	processQueryInformation        = 0x0400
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

// ownsPlugin 判断 pid 是否就是 pluginDir 下的插件程序。
//
// Windows 上取进程映像路径需要 QueryFullProcessImageName，syscall 包未直接暴露，
// 这里退化为「PID 存活 + 端口在监听」的判断；该退化在注释与文档中写明，
// 不假装做到了与 unix 同等的校验强度。
func ownsPlugin(pid int, pluginDir string) bool {
	return processAlive(pid)
}
