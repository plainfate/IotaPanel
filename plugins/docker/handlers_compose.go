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
	"context"
	"fmt"
	"net/http"
)

func (s *server) handleComposeList(w http.ResponseWriter, r *http.Request) {
	if s.composeDir == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"supported": false,
			"reason":    "面板没有配置 PANEL_HOME，找不到 compose 目录",
			"projects":  []any{},
		})
		return
	}
	if _, ok, reason := s.probe(r.Context()); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "projects": []any{}})
		return
	}
	projects, err := scanComposeProjects(s.composeDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取 compose 目录失败："+err.Error())
		return
	}
	ctx := r.Context()
	for i := range projects {
		p := &projects[i]
		out, err := s.run.Run(ctx, planComposePS(p.File))
		if err != nil {
			p.State = "unknown"
			p.Reason = err.Error()
			continue
		}
		total, running, err := parseComposePS(out)
		if err != nil {
			p.State = "unknown"
			p.Reason = err.Error()
			continue
		}
		p.ServicesTotal = total
		p.ServicesRunning = running
		p.State = composeState(total, running)
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "compose_dir": s.composeDir, "projects": projects})
}

// handleComposeAction 起一个后台任务执行 compose 动作。
//
// down 必须带 confirm=项目名：它会删掉这个项目下的所有容器，是设计稿里点名的破坏性操作。
// 注意 up/down 都不带 --remove-orphans、down 也不带 -v，卷一律保留。
func (s *server) handleComposeAction(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	action := r.PathValue("action")
	switch action {
	case "up", "down", "restart":
	default:
		writeErr(w, http.StatusNotFound, "不支持的 compose 操作："+action)
		return
	}
	file, err := resolveComposeProject(s.composeDir, project)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if action == "down" {
		confirm := r.URL.Query().Get("confirm")
		if confirm == "" {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("停止并删除项目需要输入项目名确认（请输入「%s」）", project))
			return
		}
		if confirm != project {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("确认的项目名不对：要停止「%s」得原样输入这个名字", project))
			return
		}
	}
	if !s.requireDocker(w, r) {
		return
	}
	argv, err := planComposeAction(file, action)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	level := "write"
	if action == "down" {
		level = "destructive"
	}
	j := s.jobs.start("compose."+action, project, clientIP(r), "compose."+action, level, composeTimeout,
		func(ctx context.Context) (string, error) {
			return s.run.Run(ctx, argv)
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"job_id":      j.ID,
		"project":     project,
		"action":      action,
		"state":       j.State,
		"timeout_sec": int(composeTimeout.Seconds()),
		"commands":    []string{displayCommand(argv)},
	})
}
