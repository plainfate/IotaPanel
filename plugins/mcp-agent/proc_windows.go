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

// 进程树管理（Windows）。Windows 没有「进程组信号」，
// 只 kill cmd.exe 会留下它派生的程序（并继续占着继承的 stdout 管道），
// 所以超时/取消后交给 taskkill /T 按 PID 杀整棵树。Unix 见 proc_unix.go。

package plugin

import (
	"os/exec"
	"strconv"
)

// prepareCommand 在启动前把「超时=杀整棵树」挂到命令上，必须在 cmd.Start/Run 之前调用。
// 它覆盖的是 ctx 到期后的回收方式，所以 cmd 必须由 exec.CommandContext 创建
// （exec 会拒绝 Start 一个「有 Cancel 但没有 ctx」的命令）。
func prepareCommand(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		killCommandTree(cmd)
		return nil
	}
}

// killCommandTree 用 taskkill /T /F 结束进程树。
func killCommandTree(cmd *exec.Cmd) {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	// taskkill 是系统自带工具；万一不可用（被裁剪的系统/无权限），
	// 退化到只杀直接子进程，至少不能让 Wait 无限等下去。
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run(); err != nil {
		_ = cmd.Process.Kill()
	}
}
