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
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

func (s *server) handleContainers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "containers": []any{}})
		return
	}
	all := r.URL.Query().Get("all") == "1"
	out, err := s.run.Run(ctx, planPS(all))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取容器列表失败："+err.Error())
		return
	}
	list, err := parseContainers(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	running := 0
	for _, c := range list {
		if c.running() {
			running++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported":  true,
		"all":        all,
		"containers": list,
		"stats":      map[string]int{"total": len(list), "running": running},
	})
}

func (s *server) handleContainerDetail(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	argv, err := planInspect(ref)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := s.run.Run(r.Context(), argv)
	if err != nil {
		if errors.Is(err, errNoSuchContainer) {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	d, err := parseInspect(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "container": d})
}

// handleContainerLogs 返回纯文本日志（尾部读取 + 512KB 上限）。
// 用 text/plain 而不是包一层 JSON：日志里的换行、引号、控制字符不该再被转义一次。
func (s *server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	tail := defaultTail
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= maxTail {
			tail = n
		}
	}
	argv, err := planLogs(ref, tail)
	if err != nil {
		writeText(w, http.StatusBadRequest, "读取日志失败："+err.Error())
		return
	}
	out, err := s.run.Run(r.Context(), argv)
	if err != nil {
		if errors.Is(err, errNoSuchContainer) {
			writeText(w, http.StatusNotFound, err.Error())
			return
		}
		writeText(w, http.StatusInternalServerError, "读取日志失败："+err.Error())
		return
	}
	body, truncated := capTail(out, maxLogBytes)
	if strings.TrimSpace(body) == "" {
		body = "（这个容器暂时没有输出）"
	}
	if truncated {
		w.Header().Set("X-Logs-Truncated", "1")
	}
	writeText(w, http.StatusOK, body)
}

func (s *server) handleContainerAction(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	action := r.PathValue("action")
	switch action {
	case "start", "stop", "restart":
	default:
		writeErr(w, http.StatusNotFound, "不支持的操作："+action)
		return
	}
	if _, err := validContainerRef(ref); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	ctx := r.Context()
	c, err := s.findContainer(ctx, ref)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeErr(w, http.StatusNotFound, "找不到这个容器（可能已经被删掉了，刷新一下）")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 先看状态再动手：对已经在跑的容器再点「启动」不该报错，而该告诉用户它本来就在跑
	switch {
	case action == "start" && c.running():
		writeErr(w, http.StatusConflict, "这个容器已经在运行了，不需要启动。")
		return
	case action == "stop" && !c.running():
		writeErr(w, http.StatusConflict, "这个容器已经是停止状态了。")
		return
	}
	argv, err := planContainerAction(action, c.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "container."+action, "write", c.Name, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "container."+action, "write", c.Name, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"name":     c.Name,
		"action":   action,
		"commands": []string{displayCommand(argv)},
	})
}

// handleContainerDelete 删除容器：必须把容器名原样输进来才算确认。
// 这一条是设计稿 §5.3 的硬要求，也是「误点一次就少一个生产容器」的唯一防线。
func (s *server) handleContainerDelete(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	if _, err := validContainerRef(ref); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := r.Context()
	c, err := s.findContainer(ctx, ref)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeErr(w, http.StatusNotFound, "找不到这个容器（可能已经被删掉了，刷新一下）")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	confirm := r.URL.Query().Get("confirm")
	if confirm == "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("删除容器需要输入容器名确认（请输入「%s」）", c.Name))
		return
	}
	if confirm != c.Name {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("确认的容器名不对：要删除「%s」得原样输入这个名字", c.Name))
		return
	}
	argv, err := planRemoveContainer(c.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "container.rm", "destructive", c.Name, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "container.rm", "destructive", c.Name, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": c.Name, "commands": []string{displayCommand(argv)}})
}
