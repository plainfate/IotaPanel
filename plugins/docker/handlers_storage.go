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
)

func (s *server) handleVolumes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "volumes": []any{}})
		return
	}
	out, err := s.run.Run(ctx, planVolumes())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取卷列表失败："+err.Error())
		return
	}
	list, err := parseVolumes(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	res := map[string]any{"supported": true, "volumes": list}
	// 「哪些卷在用」要靠容器列表倒推；这一步失败不该让卷列表整个打不开，
	// 只是把 in_use 全部标成 false 并附带说明（删除时后端还会再校验一次）。
	if ps, err := s.run.Run(ctx, planPS(true)); err != nil {
		res["note"] = "读取容器列表失败，卷的「是否在用」不可信：" + err.Error()
	} else if cs, err := parseContainers(ps); err == nil {
		used := usedVolumes(cs)
		inUse := 0
		for i := range list {
			list[i].InUse = used[list[i].Name]
			if list[i].InUse {
				inUse++
			}
		}
		res["volumes"] = list
		res["stats"] = map[string]int{"total": len(list), "in_use": inUse}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleNetworks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "networks": []any{}})
		return
	}
	out, err := s.run.Run(ctx, planNetworks())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取网络列表失败："+err.Error())
		return
	}
	list, err := parseNetworks(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 网络上有几个容器同样从容器列表倒推（network ls 不给这个信息）
	if ps, err := s.run.Run(ctx, planPS(true)); err == nil {
		if cs, err := parseContainers(ps); err == nil {
			counts := networksInUse(cs)
			for i := range list {
				list[i].Containers = counts[list[i].Name]
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "networks": list})
}

// handleVolumeDelete 只允许删「没有任何容器在用」的卷。
// 这条检查必须由面板自己做：docker volume rm 对在用卷只会报一句英文，
// 用户不知道是哪个容器占着，也不知道该先做什么。
func (s *server) handleVolumeDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	name, err := validVolumeName(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.URL.Query().Get("confirm") != "1" {
		writeErr(w, http.StatusBadRequest, "删除卷需要二次确认（confirm=1）：卷里的数据删掉就找不回来了")
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := r.Context()
	volOut, err := s.run.Run(ctx, planVolumes())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取卷列表失败："+err.Error())
		return
	}
	vols, err := parseVolumes(volOut)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	for _, v := range vols {
		if v.Name == name {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "找不到这个卷（可能已经被删掉了，刷新一下）")
		return
	}
	psOut, err := s.run.Run(ctx, planPS(true))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取容器列表失败（没法确认这个卷是否在用）："+err.Error())
		return
	}
	cs, err := parseContainers(psOut)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if usedVolumes(cs)[name] {
		writeErr(w, http.StatusConflict, "这个卷还有容器在用，不能删除。先停止并删除那些容器，再回来删卷。")
		return
	}
	argv, err := planRemoveVolume(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "volume.rm", "destructive", name, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "volume.rm", "destructive", name, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": name, "commands": []string{displayCommand(argv)}})
}
