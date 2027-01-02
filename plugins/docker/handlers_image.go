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
	"encoding/json"
	"fmt"
	"net/http"
)

func (s *server) handleImages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "images": []any{}})
		return
	}
	out, err := s.run.Run(ctx, planImages())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取镜像列表失败："+err.Error())
		return
	}
	list, err := parseImages(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	dangling, size := 0, int64(0)
	for _, img := range list {
		if img.Dangling {
			dangling++
		}
		if n, ok := parseSize(img.Size); ok {
			size += n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": true,
		"images":    list,
		"stats":     map[string]any{"total": len(list), "dangling": dangling, "size": formatBytes(size)},
	})
}

// handleImagePull 只负责起任务：拉取镜像可能几分钟，同步返回一定被网关超时掐断。
func (s *server) handleImagePull(w http.ResponseWriter, r *http.Request) {
	if !s.requireDocker(w, r) {
		return
	}
	var req struct {
		Ref string `json:"ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ref, err := validImageRef(req.Ref)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	argv, err := planPull(ref)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	j := s.jobs.start("image.pull", ref, clientIP(r), "image.pull", "write", pullTimeout,
		func(ctx context.Context) (string, error) {
			return s.run.Run(ctx, argv)
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"job_id":      j.ID,
		"ref":         ref,
		"state":       j.State,
		"timeout_sec": int(pullTimeout.Seconds()),
		"commands":    []string{displayCommand(argv)},
	})
}

// handleImageDelete 删除镜像：confirm 必须等于镜像标签（悬空镜像没有标签，用短 ID）。
func (s *server) handleImageDelete(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	if _, err := validImageRef(ref); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := r.Context()
	out, err := s.run.Run(ctx, planImages())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取镜像列表失败："+err.Error())
		return
	}
	list, err := parseImages(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var target *Image
	for i := range list {
		img := &list[i]
		if img.ID == ref || img.ShortID == ref || img.RepoTag == ref {
			target = img
			break
		}
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, "找不到这个镜像（可能已经被删掉了，刷新一下）")
		return
	}
	// 悬空镜像的 repo:tag 是 <none>:<none>，让人手打这个没有意义，改用短 ID
	token := target.RepoTag
	if target.Dangling {
		token = target.ShortID
	}
	confirm := r.URL.Query().Get("confirm")
	if confirm == "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("删除镜像需要输入确认标识（请输入「%s」）", token))
		return
	}
	if confirm != token {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("确认标识不对：要删除这个镜像得原样输入「%s」", token))
		return
	}
	argv, err := planRemoveImage(target.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "image.rm", "destructive", token, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "image.rm", "destructive", token, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": token, "commands": []string{displayCommand(argv)}})
}
