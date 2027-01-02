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

package plugin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestKillCommandTreeKillsGrandchild 超时必须连孙进程一起杀：
// 后台子 shell 是 sh 的孙进程，只杀 sh 的话它会活到 1 秒后并把 marker 写出来。
// 用「孙进程是否留下痕迹」判断，而不是轮询 pid 是否存在——
// 后者在没人 reaps 僵尸进程的环境（容器里测试进程当 PID 1）会误判。
func TestKillCommandTreeKillsGrandchild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	marker := filepath.Join(t.TempDir(), "grandchild-alive")
	// prepareCommand 会覆盖 ctx 到期的回收方式，因此命令必须由 CommandContext 创建
	cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 1 && echo alive > "`+marker+`" & wait`)
	prepareCommand(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("unix 上必须让子进程自成进程组，否则无法整组回收")
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("本环境无法启动 sh: %v", err)
	}
	// 等后台任务真正 fork 出来，否则「还没起来就被杀」测不出东西
	time.Sleep(300 * time.Millisecond)
	killCommandTree(cmd)
	_ = cmd.Wait()
	// 留足「孙进程若还活着就一定会写出 marker」的时间
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		_ = os.Remove(marker)
		t.Fatalf("孙进程仍然写出了 %s：进程树没有被杀干净", filepath.Base(marker))
	}
}
