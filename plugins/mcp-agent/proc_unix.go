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

//go:build !windows

// 进程树管理（Unix：Linux / macOS，以及其它非 Windows 平台，避免多平台编译缺符号）。
// exec.CommandContext 默认只 kill 直接子进程，`sh -c "sleep 999"` 里的 sleep
// 会活下来变成孤儿进程，并仍然占着 stdout 管道；所以这里让子进程自成一组，
// 超时/取消时按「进程组」一次性杀掉。Windows 见 proc_windows.go。

package plugin

import (
	"os/exec"
	"syscall"
)

// prepareCommand 在启动前给命令装上「整组回收」能力，必须在 cmd.Start/Run 之前调用。
// 它覆盖的是 ctx 到期后的回收方式，所以 cmd 必须由 exec.CommandContext 创建
// （exec 会拒绝 Start 一个「有 Cancel 但没有 ctx」的命令）。现有调用方都走 shellCommand /
// metricsCommand，两者都用 CommandContext。
func prepareCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Setpgid 让子进程成为新进程组的组长（pgid == pid），
	// 它派生的孙进程默认继承同一进程组，这样一次信号就能覆盖整棵进程树。
	cmd.SysProcAttr.Setpgid = true
	// 覆盖 CommandContext 默认的「只杀直接子进程」，改为杀整组
	cmd.Cancel = func() error {
		killCommandTree(cmd)
		return nil
	}
}

// killCommandTree 杀掉命令所在的整个进程组。
func killCommandTree(cmd *exec.Cmd) {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	// 负 pid 表示「发给该进程组的所有成员」；组已被回收时返回 ESRCH，
	// 此时退回杀单个进程，保证调用方至少不会卡在等管道上。
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}
