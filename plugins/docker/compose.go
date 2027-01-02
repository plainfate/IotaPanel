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

package plugin

// 本文件只管 compose 项目：扫目录、白名单校验、解析 `compose ps` 的结果。
//
// 为什么这么紧张「项目名 → 文件路径」这一步：`docker compose -f <任意路径>` 能读取机器上任何
// compose 文件，而 `up` 会按文件里的配置拉起容器（可挂载宿主目录、可 privileged）。
// 所以项目名必须是 $PANEL_HOME/compose 下的一个子目录名，且解析出的真实路径还要再确认一次仍在
// 这个目录里（防软链接把 /etc/passwd 之类的东西带进来）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// composeFileNames 是允许的 compose 文件名（docker compose 的默认约定）。
// 只认这四种，避免把目录里的 override 文件或随手放的备份 yml 当成项目。
var composeFileNames = []string{"docker-compose.yml", "docker-compose.yaml", "compose.yaml", "compose.yml"}

// composeProject 是界面上的一行「Compose 项目」。
type composeProject struct {
	Name            string `json:"name"`
	Dir             string `json:"dir"`
	File            string `json:"file"`
	ServicesTotal   int    `json:"services_total"`
	ServicesRunning int    `json:"services_running"`
	State           string `json:"state"`            // running | partial | stopped | unknown
	Reason          string `json:"reason,omitempty"` // 状态读不到时的人话原因
}

// composeRoot 返回 compose 项目目录（$PANEL_HOME/compose）。
func composeRoot(home string) string {
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, "compose")
}

// resolveComposeProject 把项目名解析成 compose 文件的真实路径，越界一律拒绝。
func resolveComposeProject(root, project string) (string, error) {
	if root == "" {
		return "", errors.New("面板没有配置 PANEL_HOME，找不到 compose 目录")
	}
	project = strings.TrimSpace(project)
	if !projectNameRe.MatchString(project) || project == "." || project == ".." {
		return "", fmt.Errorf("项目名不合法（只能是 compose 目录下的一个子目录名）: %q", project)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("compose 目录不可用: %w", err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", fmt.Errorf("compose 目录不存在或不可读（%s）: %w", rootAbs, err)
	}
	for _, name := range composeFileNames {
		candidate := filepath.Join(rootReal, project, name)
		if fi, err := os.Lstat(candidate); err != nil || fi.IsDir() {
			continue
		}
		real, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		if !within(rootReal, real) {
			return "", fmt.Errorf("compose 文件的真实路径不在面板 compose 目录下（像是指向别处的软链接），已拒绝: %s", real)
		}
		if fi, err := os.Stat(real); err != nil || fi.IsDir() {
			continue
		}
		return real, nil
	}
	return "", fmt.Errorf("在 compose 目录下没找到项目 %q 的 compose 文件（只认 %s）",
		project, strings.Join(composeFileNames, " / "))
}

// within 判断 path 是否落在 root 之内。
// 用 filepath.Rel 而不是字符串前缀：否则 /home/panel/compose2 会被当成 /home/panel/compose 的子路径。
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// scanComposeProjects 扫出 compose 目录下的所有项目（按名字排序，界面顺序稳定）。
func scanComposeProjects(root string) ([]composeProject, error) {
	if root == "" {
		return nil, errors.New("面板没有配置 PANEL_HOME，找不到 compose 目录")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []composeProject{}, nil
		}
		return nil, err
	}
	var out []composeProject
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		file, err := resolveComposeProject(root, name)
		if err != nil {
			continue // 没有 compose 文件的子目录不是项目，跳过即可
		}
		out = append(out, composeProject{
			Name: name,
			Dir:  filepath.Dir(file),
			File: file,
		})
	}
	sortComposeProjects(out)
	return out, nil
}

// sortComposeProjects 按项目名升序（简单插入排序，项目数量是个位数，不值得 import sort）。
func sortComposeProjects(list []composeProject) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Name < list[j-1].Name; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

// composePSRow 是 `docker compose ps --format json` 的一行。
type composePSRow struct {
	Name    string `json:"Name"`
	Service string `json:"Service"`
	State   string `json:"State"`
	Status  string `json:"Status"`
}

// parseComposePS 统计项目里「容器总数 / 运行数」。
//
// 兼容两种输出：新版 compose 输出一个 JSON 数组，旧版逐行输出 JSON 对象——
// 面板要能在用户机器上的任意 docker 版本上工作，不能只认自己开发机的格式。
func parseComposePS(out string) (total, running int, err error) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return 0, 0, nil
	}
	var rows []composePSRow
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
			return 0, 0, fmt.Errorf("解析 compose 状态失败: %w", err)
		}
	} else {
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var row composePSRow
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				return 0, 0, fmt.Errorf("解析 compose 状态失败（这一行不是合法 JSON）: %s", truncateForErr(line))
			}
			rows = append(rows, row)
		}
	}
	for _, r := range rows {
		total++
		if r.State == "running" {
			running++
		}
	}
	return total, running, nil
}

// composeState 把「运行数 / 总数」说成一个状态词，前端据此上色。
func composeState(total, running int) string {
	switch {
	case total == 0:
		return "stopped"
	case running == total:
		return "running"
	case running == 0:
		return "stopped"
	default:
		return "partial"
	}
}
