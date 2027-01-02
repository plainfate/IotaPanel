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

// docker 插件：用面板管理这台机器上的容器、镜像、卷、网络与 compose 项目。
//
// 设计取舍（对应 docs/M3-design.md §5）：
//   - 不引 docker/docker SDK，只走 docker CLI + `--format '{{json .}}'`：
//     依赖树小、不用跟着 SDK 升级修 CVE，代价是要自己解析输出（parse* 那一层单测覆盖）；
//   - 每条命令都先 plan*() 生成参数再交给 runner：参数可预览、可单测，执行可整体替换；
//   - 全程 exec.Command 传参数数组，任何用户输入都不拼进 shell 字符串；
//   - 不提供 docker system prune / 一键清理：清理只能逐条删除，且删除必须输入目标名；
//   - 长耗时命令（拉镜像、compose up）走后台任务 + 轮询，否则会被面板网关的 30 秒首字节超时掐断。
package main

import (
	"net/http"
	"strings"
)

var planWarnings = map[string]string{
	"container.start":   "启动后容器里的服务会开始对外提供访问。",
	"container.stop":    "这个容器现在在跑，停止后业务会中断，直到你重新启动它。",
	"container.restart": "重启期间这个容器的服务会短暂中断（通常几秒）。",
	"container.rm":      "容器会被删除，容器里没写进卷的数据会一起消失。镜像和卷不受影响。",
	"image.pull":        "会从镜像仓库下载，网速慢可能要几分钟；期间页面可以继续用。",
	"image.rmi":         "镜像会被删除；还有容器在用它时 docker 会拒绝，不会误删在用的镜像。",
	"volume.rm":         "卷里的数据会永久删除，找不回来。确认没有容器在用它。",
	"compose.up":        "会按 compose 文件把项目里还没跑的服务启动起来。",
	"compose.restart":   "项目里所有服务会重启，期间不可用。",
	"compose.down":      "会删除这个项目的所有容器和它自己的网络；卷默认保留，但服务会停。",
}

// handlePlan 返回「将要执行的命令」与风险提示，供前端确认弹窗展示（不执行任何东西）。
// 这也是「参数可预览」这条设计要求的落点：用户看到的是实际会跑的那一行。
func (s *server) handlePlan(w http.ResponseWriter, r *http.Request) {
	op := r.URL.Query().Get("op")
	target := strings.TrimSpace(r.URL.Query().Get("target"))
	var argv []string
	var err error
	switch op {
	case "container.start", "container.stop", "container.restart":
		argv, err = planContainerAction(strings.TrimPrefix(op, "container."), target)
	case "container.rm":
		argv, err = planRemoveContainer(target)
	case "image.pull":
		argv, err = planPull(target)
	case "image.rmi":
		argv, err = planRemoveImage(target)
	case "volume.rm":
		argv, err = planRemoveVolume(target)
	case "compose.up", "compose.down", "compose.restart":
		var file string
		file, err = resolveComposeProject(s.composeDir, target)
		if err == nil {
			argv, err = planComposeAction(file, strings.TrimPrefix(op, "compose."))
		}
	default:
		writeErr(w, http.StatusBadRequest, "未知操作："+op)
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"op":       op,
		"target":   target,
		"commands": []string{displayCommand(argv)},
		"warning":  planWarnings[op],
	})
}
