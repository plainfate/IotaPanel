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
	"strings"
	"testing"
)

func TestParseContainers(t *testing.T) {
	list, err := parseContainers(samplePS)
	if err != nil {
		t.Fatalf("解析容器失败: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("应解析出 2 个容器，实际 %d", len(list))
	}
	first := list[0]
	if first.Name != "workbuddy-manager" {
		t.Errorf("容器名 = %q", first.Name)
	}
	if first.Image != "ghcr.io/iotapanel/workbuddy-manager:latest" {
		t.Errorf("镜像 = %q", first.Image)
	}
	if first.State != "running" || !first.running() {
		t.Errorf("状态解析错误: %q", first.State)
	}
	if first.PortsHuman != "8080→80/tcp" {
		t.Errorf("端口应去掉 IPv4/IPv6 重复项，实际 %q", first.PortsHuman)
	}
	if first.Created != "2026-11-30 20:00:00 +0800 CST" {
		t.Errorf("创建时间 = %q", first.Created)
	}
	if first.ShortID != containerID1[:12] {
		t.Errorf("短 ID = %q", first.ShortID)
	}
	if list[1].PortsHuman != "" {
		t.Errorf("没有端口映射时应为空，实际 %q", list[1].PortsHuman)
	}

	// 卷与网络的「在用情况」都从容器列表倒推
	used := usedVolumes(list)
	if !used["appdata"] {
		t.Error("appdata 卷应被识别为在用")
	}
	if used["cache-data"] {
		t.Error("cache-data 没有被挂载，不该算在用")
	}
	counts := networksInUse(list)
	if counts["bridge"] != 2 {
		t.Errorf("bridge 上应有 2 个容器，实际 %d", counts["bridge"])
	}
	if counts["appnet"] != 1 {
		t.Errorf("appnet 上应有 1 个容器，实际 %d", counts["appnet"])
	}
}

func TestParseContainersRejectsBrokenJSON(t *testing.T) {
	if _, err := parseContainers(`{"ID":"x"`); err == nil {
		t.Error("坏 JSON 应报错，而不是静默当成空列表")
	}
	if list, err := parseContainers("\n\n  \n"); err != nil || len(list) != 0 {
		t.Errorf("空输出应得到空列表: %v %d", err, len(list))
	}
}

func TestHumanPorts(t *testing.T) {
	cases := map[string]string{
		"0.0.0.0:8080->80/tcp, :::8080->80/tcp":       "8080→80/tcp",
		"0.0.0.0:7864->7864/tcp":                      "7864→7864/tcp",
		"0.0.0.0:8080->80/tcp, 0.0.0.0:8443->443/tcp": "8080→80/tcp，8443→443/tcp",
		"0.0.0.0:53->53/udp, [::]:53->53/udp":         "53→53/udp",
		"":                                            "",
		"80/tcp":                                      "80/tcp",
		"0.0.0.0:6379->6379/tcp, :::6379->6379/tcp, 9000/tcp": "6379→6379/tcp，9000/tcp",
	}
	for in, want := range cases {
		if got := humanPorts(in); got != want {
			t.Errorf("humanPorts(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestParseImages(t *testing.T) {
	list, err := parseImages(sampleImages)
	if err != nil {
		t.Fatalf("解析镜像失败: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("应解析出 2 个镜像，实际 %d", len(list))
	}
	if list[0].RepoTag != "ghcr.io/iotapanel/workbuddy-manager:latest" || list[0].Dangling {
		t.Errorf("第一个镜像解析错误: %+v", list[0])
	}
	if !list[1].Dangling || list[1].RepoTag != "<none>:<none>" {
		t.Errorf("悬空镜像应被标记: %+v", list[1])
	}
	if list[1].ShortID != "111122223333" {
		t.Errorf("悬空镜像的短 ID = %q", list[1].ShortID)
	}
}

func TestParseVolumesAndNetworks(t *testing.T) {
	vols, err := parseVolumes(sampleVolumes)
	if err != nil || len(vols) != 2 {
		t.Fatalf("解析卷失败: %v %d", err, len(vols))
	}
	if vols[0].Name != "appdata" || vols[0].Driver != "local" {
		t.Errorf("卷解析错误: %+v", vols[0])
	}
	if !strings.Contains(vols[0].Mountpoint, "/volumes/appdata/_data") {
		t.Errorf("挂载点 = %q", vols[0].Mountpoint)
	}
	nets, err := parseNetworks(sampleNetworks)
	if err != nil || len(nets) != 2 {
		t.Fatalf("解析网络失败: %v %d", err, len(nets))
	}
	if nets[0].Name != "bridge" || nets[0].Scope != "local" {
		t.Errorf("网络解析错误: %+v", nets[0])
	}
	if len(nets[0].ID) != 12 {
		t.Errorf("网络 ID 应截短到 12 位: %q", nets[0].ID)
	}
}

func TestParseDiskUsageAndSize(t *testing.T) {
	rows, total, err := parseDiskUsage(sampleDF)
	if err != nil {
		t.Fatalf("解析磁盘占用失败: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("应有 4 行，实际 %d", len(rows))
	}
	var want int64
	for _, s := range []string{"3.9GB", "120MB", "1.055GB", "0B"} {
		n, ok := parseSize(s)
		if !ok {
			t.Fatalf("parseSize(%q) 失败", s)
		}
		want += n
	}
	if total != want {
		t.Errorf("总占用 = %d，期望 %d（%s vs %s）", total, want, formatBytes(total), formatBytes(want))
	}
	if got := formatBytes(total); !strings.HasSuffix(got, "GB") {
		t.Errorf("5GB 级别的占用应显示成 GB，实际 %q", got)
	}
	for _, s := range []string{"0B", "1KB", "1.5MB", "2GiB"} {
		if _, ok := parseSize(s); !ok {
			t.Errorf("parseSize(%q) 应成功", s)
		}
	}
	for _, s := range []string{"", "N/A", "abc"} {
		if _, ok := parseSize(s); ok {
			t.Errorf("parseSize(%q) 应失败", s)
		}
	}
}

func TestParseInspect(t *testing.T) {
	d, err := parseInspect(sampleInspect)
	if err != nil {
		t.Fatalf("解析详情失败: %v", err)
	}
	if d.Name != "workbuddy-manager" {
		t.Errorf("名字应去掉前导 /，实际 %q", d.Name)
	}
	if d.State != "running" || !d.Running {
		t.Errorf("状态 = %q running=%v", d.State, d.Running)
	}
	if len(d.Mounts) != 2 {
		t.Fatalf("挂载应解析出 2 条，实际 %d", len(d.Mounts))
	}
	if d.Mounts[0].Name != "appdata" || d.Mounts[0].ReadOnly {
		t.Errorf("卷挂载解析错误: %+v", d.Mounts[0])
	}
	if !d.Mounts[1].ReadOnly {
		t.Errorf("ro 挂载应标记为只读: %+v", d.Mounts[1])
	}
	if len(d.Networks) != 1 || d.Networks[0] != "bridge" {
		t.Errorf("网络 = %v", d.Networks)
	}
	if !strings.Contains(d.Ports, "8080→80/tcp") {
		t.Errorf("端口 = %q", d.Ports)
	}
	if !strings.Contains(d.Ports, "443/tcp（仅容器网络可达）") {
		t.Errorf("只暴露在容器网络的端口应单独说明，实际 %q", d.Ports)
	}
	if d.RestartPolicy != "unless-stopped" {
		t.Errorf("重启策略 = %q", d.RestartPolicy)
	}
	// 环境变量绝不能出现在详情里（里面常有密码）
	if strings.Contains(d.Command, "PASSWORD") {
		t.Error("详情不该带环境变量")
	}
}

func TestParseComposePS(t *testing.T) {
	total, running, err := parseComposePS(sampleComposePS)
	if err != nil || total != 2 || running != 1 {
		t.Fatalf("数组格式: total=%d running=%d err=%v", total, running, err)
	}
	// 旧版 compose 逐行输出 JSON 对象，也必须能认
	ndjson := `{"Name":"p-web-1","Service":"web","State":"running"}
{"Name":"p-db-1","Service":"db","State":"running"}`
	total, running, err = parseComposePS(ndjson)
	if err != nil || total != 2 || running != 2 {
		t.Fatalf("逐行格式: total=%d running=%d err=%v", total, running, err)
	}
	if total, running, err := parseComposePS(""); err != nil || total != 0 || running != 0 {
		t.Errorf("空输出应得 0/0: %d %d %v", total, running, err)
	}
	if _, _, err := parseComposePS("not json"); err == nil {
		t.Error("坏输出应报错")
	}
}

// TestCapTail 守「日志上限」：超长日志必须被截断，并且明说被截断了。
func TestCapTail(t *testing.T) {
	line := strings.Repeat("2026-11-30T21:00:00Z 这是一行很长的日志内容 abcdefghijklmnopqrstuvwxyz\n", 40)
	big := strings.Repeat(line, 600) // ≈ 2MB
	if len(big) <= maxLogBytes {
		t.Fatalf("测试数据不够大: %d", len(big))
	}
	out, truncated := capTail(big, maxLogBytes)
	if !truncated {
		t.Fatal("超长日志应被判定为截断")
	}
	if !strings.Contains(out, "已截断") {
		t.Error("截断后必须明确告诉用户「已截断」")
	}
	if len(out) > maxLogBytes+256 {
		t.Errorf("截断后长度 %d 超过上限 %d", len(out), maxLogBytes)
	}
	if !strings.HasSuffix(out, "\n") {
		t.Error("截断结果应以完整行结尾")
	}
	// 小日志不该被动
	small := "hello\nworld\n"
	if out, truncated := capTail(small, maxLogBytes); truncated || out != small {
		t.Errorf("小日志被改动了: %q %v", out, truncated)
	}
}

// TestDockerErrorTranslation 守「docker 的英文报错要翻成能照做的人话」。
func TestDockerErrorTranslation(t *testing.T) {
	if err := dockerError("permission denied while trying to connect to the Docker daemon socket", 1); !strings.Contains(err.Error(), "权限") {
		t.Errorf("权限错误翻译不对: %v", err)
	}
	if err := dockerError("Cannot connect to the Docker daemon at unix:///var/run/docker.sock", 1); !strings.Contains(err.Error(), "docker 服务") {
		t.Errorf("服务未启动翻译不对: %v", err)
	}
	if err := dockerError("Error response from daemon: No such container: web", 1); err != errNoSuchContainer {
		t.Errorf("找不到容器应返回哨兵错误: %v", err)
	}
	if err := dockerError("Error response from daemon: conflict: unable to delete 1a2b (must be forced) - image is being used by stopped container 9f3c", 1); !strings.Contains(err.Error(), "还有容器在用") {
		t.Errorf("镜像被占用翻译不对: %v", err)
	}
	err := dockerError("some unexpected failure", 3)
	if !strings.Contains(err.Error(), "退出码 3") || !strings.Contains(err.Error(), "some unexpected failure") {
		t.Errorf("认不出来的错误应保留原文与退出码: %v", err)
	}
}
