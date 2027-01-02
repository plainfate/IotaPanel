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

package main

import (
	"context"
	"log"
	"os/exec"
	"sync"
	"time"
)

// composeSubcmd 是 compose 在 argv 里的第一段。
const composeSubcmd = "compose"

// 这台机器上的 compose 属于哪种形态，启动时探测一次（见 detectCompose）。
//
// 为什么必须探测：20.10 时代的发行版（比如 174 上的 Armbian）只装了 Python 版
// docker-compose 这个独立可执行文件，`docker compose` 会直接回 "is not a docker command"；
// 而新系统又常常只有 v2 插件、没有 v1。面板两种都得能用，不能只认自己开发机那一种。
const (
	composeV2 = iota // docker compose ...（docker-compose-plugin）
	composeV1        // docker-compose ...（独立可执行文件）
)

// 这两项由启动时的探测写入，之后只读；但测试会临时改写它们，
// 而 compose 任务跑在后台协程里 —— 与 home 同理，读写都要过锁，否则 -race 会报。
var (
	composeMu     sync.RWMutex
	composeKind   = composeV2
	composeV1Path string
)

// setComposeCmd 记录「compose 怎么调」；只该在启动或测试里调用。
func setComposeCmd(kind int, v1Path string) {
	composeMu.Lock()
	defer composeMu.Unlock()
	composeKind, composeV1Path = kind, v1Path
}

// currentCompose 返回当前 compose 形态（并发安全）。
func currentCompose() (int, string) {
	composeMu.RLock()
	defer composeMu.RUnlock()
	return composeKind, composeV1Path
}

// composeProbeTimeout 是探测 compose 形态的超时：只是跑一次 `version`，不该拖住启动。
const composeProbeTimeout = 5 * time.Second

// composeExec 决定 compose 这条命令到底怎么落地：
//   - 返回空 bin：按原样交给 docker 执行（v2：`docker compose …`）
//   - 返回非空 bin：改用这个可执行文件，并去掉 argv 开头的 "compose"（v1：`docker-compose …`）
//
// 抽成纯函数，是为了能直接断言「同一份 plan 在两种机器上分别落到哪条命令」，
// 不必真的去装一份 docker-compose。
func composeExec(argv []string) (bin string, args []string) {
	kind, v1Path := currentCompose()
	if kind == composeV1 && v1Path != "" && len(argv) > 0 && argv[0] == composeSubcmd {
		return v1Path, argv[1:]
	}
	return "", argv
}

// detectCompose 探测这台机器上的 compose 属于哪种形态，返回 (kind, v1 可执行文件路径)。
//
// 探测不到就按 v2 处理：让用户看到 docker 自己那句「不支持 compose」的报错，
// 而不是我们凭空猜一个形态、把真实原因盖掉。
func detectCompose(dockerPath string) (int, string) {
	probe := func(bin string, args ...string) bool {
		if bin == "" {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), composeProbeTimeout)
		defer cancel()
		return exec.CommandContext(ctx, bin, args...).Run() == nil
	}
	v1Path, v1Err := exec.LookPath("docker-compose")
	v2OK := probe(dockerPath, composeSubcmd, "version")
	v1OK := v1Err == nil && probe(v1Path, "version")
	// 探测结果必须留痕：用户报「compose 用不了」时，第一件事就是看这行到底选了哪个。
	log.Printf("[%s] compose 探测: docker=%q(v2=%v)；docker-compose=%q(v1=%v, lookpath=%v)",
		pluginName, dockerPath, v2OK, v1Path, v1OK, v1Err)
	if v2OK {
		return composeV2, ""
	}
	if v1OK {
		return composeV1, v1Path
	}
	return composeV2, ""
}
