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

package plugin

import (
	"bytes"
	"context"
	"os/exec"
	"testing"
	"time"
)

// TestKillCommandTreeWindows 超时/取消后必须按 PID 杀掉整棵树：
// 只 kill cmd.exe 时它派生的 ping 会继续活着并占着继承的 stdout 管道，
// 表现为 Wait 迟迟不返回（ping -n 30 ≈ 29 秒）。
func TestKillCommandTreeWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// 必须给 Stdout：exec 会为它建管道，ping 继承后若没被杀掉就会一直握着管道
	var out bytes.Buffer
	// prepareCommand 会覆盖 ctx 到期的回收方式，因此命令必须由 CommandContext 创建
	cmd := exec.CommandContext(ctx, "cmd", "/c", "ping -n 30 127.0.0.1")
	cmd.Stdout = &out
	prepareCommand(cmd)
	if cmd.Cancel == nil {
		t.Fatalf("prepareCommand 必须接管取消后的进程回收")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	// 等 ping 真正跑起来并继承管道，否则「杀掉后管道自然消失」测不出东西
	time.Sleep(300 * time.Millisecond)
	killCommandTree(cmd)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("杀掉进程树后 Wait 仍未返回，说明孙进程还在占用 stdout 管道")
	}
}
