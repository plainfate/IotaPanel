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
	"fmt"
	"strconv"
	"strings"
)

func planVersion() []string {
	return []string{"version", "--format", "{{.Server.Version}}"}
}

// planPS 列出容器。--no-trunc 是为了拿到完整 ID：删除时用截断 ID 会有歧义。
func planPS(all bool) []string {
	argv := []string{"ps"}
	if all {
		argv = append(argv, "--all")
	}
	return append(argv, "--no-trunc", "--format", "{{json .}}")
}

func planInspect(ref string) ([]string, error) {
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"inspect", "--format", "{{json .}}", ref}, nil
}

func planLogs(ref string, tail int) ([]string, error) {
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	if tail <= 0 {
		tail = 200
	}
	return []string{"logs", "--tail", strconv.Itoa(tail), "--timestamps", ref}, nil
}

// planContainerAction 生成 start / stop / restart。
func planContainerAction(action, ref string) ([]string, error) {
	switch action {
	case "start", "stop", "restart":
	default:
		return nil, fmt.Errorf("不支持的容器操作: %q", action)
	}
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{action, ref}, nil
}

// planRemoveContainer 故意不带 -f：强制删除运行中的容器等于绕过「先停止」这一步，
// 而 rm -f 之后容器里没落盘的数据就没了，中间没有任何可逆的环节。
func planRemoveContainer(ref string) ([]string, error) {
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"rm", ref}, nil
}

func planImages() []string {
	return []string{"images", "--no-trunc", "--format", "{{json .}}"}
}

func planPull(ref string) ([]string, error) {
	ref, err := validImageRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"pull", ref}, nil
}

func planRemoveImage(ref string) ([]string, error) {
	ref, err := validImageRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"rmi", ref}, nil
}

func planVolumes() []string {
	return []string{"volume", "ls", "--format", "{{json .}}"}
}

func planRemoveVolume(name string) ([]string, error) {
	name, err := validVolumeName(name)
	if err != nil {
		return nil, err
	}
	return []string{"volume", "rm", name}, nil
}

func planNetworks() []string {
	return []string{"network", "ls", "--format", "{{json .}}"}
}

func planDiskUsage() []string {
	return []string{"system", "df", "--format", "{{json .}}"}
}

// planCompose 生成 compose 的 argv（第一段固定是 compose，怎么落地由 execRunner.resolve 决定）。
// file 只能来自 resolveComposeProject 的白名单解析结果，不接受用户原串。
func planCompose(file string, args ...string) []string {
	argv := make([]string, 0, 2+len(args)+1)
	argv = append(argv, composeSubcmd, "-f", file)
	return append(argv, args...)
}

func planComposePS(file string) []string {
	return planCompose(file, "ps", "--all", "--format", "json")
}

// planComposeAction 生成 compose 的三个项目级动作。
// down 不带 -v：卷默认保留，这是「误点 down 不至于丢数据库」的底线。
func planComposeAction(file, action string) ([]string, error) {
	switch action {
	case "up":
		return planCompose(file, "up", "-d"), nil
	case "down":
		return planCompose(file, "down"), nil
	case "restart":
		return planCompose(file, "restart"), nil
	}
	return nil, fmt.Errorf("不支持的 compose 操作: %q", action)
}

// displayCommand 把 argv 拼成给人看的一行（仅用于确认弹窗与审计，永远不拿它去执行）。
func displayCommand(argv []string) string {
	// 确认弹窗里要显示这台机器上「真正会执行」的那条命令：
	// 只有旧版 compose 时写 docker compose 会骗人，用户照着敲是跑不通的。
	if bin, args := composeExec(argv); bin != "" {
		return "docker-compose " + strings.Join(args, " ")
	}
	return "docker " + strings.Join(argv, " ")
}
