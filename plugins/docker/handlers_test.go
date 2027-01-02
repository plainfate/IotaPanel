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
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestHandleInfo(t *testing.T) {
	s, _ := newTestServer(standardReply)
	w, body := doJSON(t, s, "GET", "/api/info", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", w.Code)
	}
	if body["supported"] != true {
		t.Fatalf("应标记 supported=true: %v", body)
	}
	if body["version"] != "29.1.3" {
		t.Errorf("版本 = %v", body["version"])
	}
	if body["containers"] != float64(2) || body["running"] != float64(1) {
		t.Errorf("容器统计不对: %v / %v", body["containers"], body["running"])
	}
	if body["images"] != float64(2) {
		t.Errorf("镜像数 = %v", body["images"])
	}
	if du, _ := body["disk_usage"].(string); !strings.HasSuffix(du, "GB") {
		t.Errorf("磁盘占用 = %q", du)
	}
}

// TestUnavailableDegrades 守「没装 docker 时页面说清原因，而不是报一堆错」。
func TestUnavailableDegrades(t *testing.T) {
	s, _ := newTestServer(func(argv []string) (string, error) {
		return "", errDockerMissing
	})
	w, body := doJSON(t, s, "GET", "/api/info", "")
	if w.Code != http.StatusOK {
		t.Fatalf("不可用时应返回 200 + 说明，实际 %d", w.Code)
	}
	if body["supported"] != false {
		t.Error("应标记 supported=false")
	}
	reason, _ := body["reason"].(string)
	if !strings.Contains(reason, "未安装或当前用户无 docker 权限") {
		t.Errorf("应给出设计稿要求的那句话，实际 %q", reason)
	}

	w, body = doJSON(t, s, "GET", "/api/containers", "")
	if w.Code != http.StatusOK || body["supported"] != false {
		t.Errorf("容器列表也要降级返回: %d %v", w.Code, body)
	}
	// 写操作必须直接拒绝，且说明原因
	w, _ = doJSON(t, s, "POST", "/api/containers/web/start", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("docker 不可用时写操作应 503，实际 %d", w.Code)
	}
}

func TestHandleContainers(t *testing.T) {
	s, f := newTestServer(standardReply)
	w, body := doJSON(t, s, "GET", "/api/containers", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", w.Code)
	}
	list, _ := body["containers"].([]any)
	if len(list) != 2 {
		t.Fatalf("容器数 = %d", len(list))
	}
	if !reflect.DeepEqual(f.last(), []string{"ps", "--no-trunc", "--format", "{{json .}}"}) {
		t.Errorf("不带 all 时不该加 --all: %q", f.last())
	}
	_, _ = doJSON(t, s, "GET", "/api/containers?all=1", "")
	if !reflect.DeepEqual(f.last(), []string{"ps", "--all", "--no-trunc", "--format", "{{json .}}"}) {
		t.Errorf("all=1 时应带 --all: %q", f.last())
	}
}

func TestHandleContainerDetail(t *testing.T) {
	s, _ := newTestServer(standardReply)
	w, body := doJSON(t, s, "GET", "/api/containers/workbuddy-manager", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d（%s）", w.Code, w.Body.String())
	}
	c, _ := body["container"].(map[string]any)
	if c["name"] != "workbuddy-manager" {
		t.Errorf("详情名字 = %v", c["name"])
	}

	// docker 说没有这个容器时回 404，而不是 500
	s2, _ := newTestServer(func(argv []string) (string, error) {
		if argv[0] == "inspect" {
			return "", dockerError("Error response from daemon: No such container: ghost", 1)
		}
		return standardReply(argv)
	})
	w, _ = doJSON(t, s2, "GET", "/api/containers/ghost", "")
	if w.Code != http.StatusNotFound {
		t.Errorf("找不到容器应 404，实际 %d", w.Code)
	}
}

// TestContainerLogsCommandAndTruncation 守日志两条：命令参数正确、超大日志被截断且带提示。
func TestContainerLogsCommandAndTruncation(t *testing.T) {
	s, f := newTestServer(standardReply)
	w := doReq(t, s, "GET", "/api/containers/workbuddy-manager/logs?tail=50", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("日志应是纯文本，实际 %q", ct)
	}
	if !reflect.DeepEqual(f.last(), []string{"logs", "--tail", "50", "--timestamps", "workbuddy-manager"}) {
		t.Errorf("日志命令不对: %q", f.last())
	}
	if !strings.Contains(w.Body.String(), "INFO ready") {
		t.Errorf("日志内容缺失: %q", w.Body.String())
	}
	if w.Header().Get("X-Logs-Truncated") != "" {
		t.Error("小日志不该带截断标记")
	}

	// 超长日志：截断 + 提示
	huge := strings.Repeat("2026-11-30T21:00:00Z 很长的一行输出 abcdefghijklmnopqrstuvwxyz\n", 20000)
	s2, _ := newTestServer(func(argv []string) (string, error) {
		if argv[0] == "logs" {
			return huge, nil
		}
		return standardReply(argv)
	})
	w = doReq(t, s2, "GET", "/api/containers/workbuddy-manager/logs?tail=200", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "已截断") {
		t.Error("超长日志必须带「已截断」提示")
	}
	if len(body) > maxLogBytes+512 {
		t.Errorf("响应体 %d 超过上限 %d", len(body), maxLogBytes)
	}
	if w.Header().Get("X-Logs-Truncated") != "1" {
		t.Error("截断时应带 X-Logs-Truncated 头")
	}

	// tail 参数非法时回落默认值，而不是报错
	s3, f3 := newTestServer(standardReply)
	doReq(t, s3, "GET", "/api/containers/workbuddy-manager/logs?tail=abc", "")
	if !reflect.DeepEqual(f3.last(), []string{"logs", "--tail", "200", "--timestamps", "workbuddy-manager"}) {
		t.Errorf("非法 tail 应回落 200: %q", f3.last())
	}
	// 容器不存在 → 404 + 纯文本说明
	s4, _ := newTestServer(func(argv []string) (string, error) {
		if argv[0] == "logs" {
			return "", dockerError("Error response from daemon: No such container: ghost", 1)
		}
		return standardReply(argv)
	})
	w = doReq(t, s4, "GET", "/api/containers/ghost/logs", "")
	if w.Code != http.StatusNotFound {
		t.Errorf("不存在的容器应 404，实际 %d", w.Code)
	}
}

// TestContainerAction 守启停：状态先判、命令参数对、审计落盘。
func TestContainerAction(t *testing.T) {
	homeDir := setHome(t)
	s, f := newTestServer(standardReply)

	w, body := doJSON(t, s, "POST", "/api/containers/workbuddy-manager/stop", "")
	if w.Code != http.StatusOK {
		t.Fatalf("停止失败: %d %s", w.Code, w.Body.String())
	}
	// 重要：执行时用的是完整 ID（用户给的可能是名字或截断 ID）
	if !reflect.DeepEqual(f.last(), []string{"stop", containerID1}) {
		t.Errorf("stop 命令不对: %q", f.last())
	}
	if cmds, _ := body["commands"].([]any); len(cmds) != 1 {
		t.Errorf("响应应带上执行的命令: %v", body)
	}

	// 已经停了的容器再停 → 409 说清情况，不执行 stop 命令
	w, body = doJSON(t, s, "POST", "/api/containers/cache/stop", "")
	if w.Code != http.StatusConflict {
		t.Errorf("已停止的容器再停应 409，实际 %d", w.Code)
	}
	if f.contains([]string{"stop", containerID2}) {
		t.Error("状态检查不通过时不该执行 stop 命令")
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "停止") {
		t.Errorf("提示应讲人话: %q", msg)
	}

	// 截断 ID 也能定位（前缀匹配）
	if w, _ := doJSON(t, s, "POST", "/api/containers/"+containerID1[:12]+"/restart", ""); w.Code != http.StatusOK {
		t.Errorf("用短 ID 重启应成功，实际 %d", w.Code)
	}
	if !reflect.DeepEqual(f.last(), []string{"restart", containerID1}) {
		t.Errorf("restart 命令不对: %q", f.last())
	}

	// 不允许的动作
	if w, _ := doJSON(t, s, "POST", "/api/containers/workbuddy-manager/exec", ""); w.Code != http.StatusNotFound {
		t.Errorf("exec 应 404，实际 %d", w.Code)
	}
	// 参数非法
	if w, _ := doJSON(t, s, "POST", "/api/containers/--privileged/stop", ""); w.Code != http.StatusBadRequest {
		t.Errorf("非法容器名应 400，实际 %d", w.Code)
	}

	// 审计：写操作 level=write
	logText := readAudit(t, homeDir)
	if !strings.Contains(logText, `"action":"container.stop"`) || !strings.Contains(logText, `"level":"write"`) {
		t.Errorf("审计缺少 container.stop 记录: %s", logText)
	}
}

// TestContainerDeleteConfirm 守「删除必须输入容器名」这条红线。
func TestContainerDeleteConfirm(t *testing.T) {
	homeDir := setHome(t)
	s, f := newTestServer(standardReply)

	// 1) 不带 confirm
	w, body := doJSON(t, s, "DELETE", "/api/containers/workbuddy-manager", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("不带 confirm 应 400，实际 %d", w.Code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "workbuddy-manager") {
		t.Errorf("提示里应告诉用户该输入什么: %q", msg)
	}
	// 2) confirm 不匹配
	for _, bad := range []string{"workbuddy", "WORKBUDDY-MANAGER", "cache", "1"} {
		w, _ := doJSON(t, s, "DELETE", "/api/containers/workbuddy-manager?confirm="+bad, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("confirm=%q 应 400，实际 %d", bad, w.Code)
		}
	}
	// 确认没通过时，一条 rm 都不许发出去
	for _, c := range f.all() {
		if len(c) > 0 && c[0] == "rm" {
			t.Fatalf("确认不通过却执行了删除: %q", c)
		}
	}
	// 3) 正确 confirm
	w, _ = doJSON(t, s, "DELETE", "/api/containers/workbuddy-manager?confirm=workbuddy-manager", "")
	if w.Code != http.StatusOK {
		t.Fatalf("正确确认应删除成功: %d %s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(f.last(), []string{"rm", containerID1}) {
		t.Errorf("rm 命令不对: %q", f.last())
	}
	// rm 绝不能带 -f
	if strings.Contains(strings.Join(f.last(), " "), "-f") {
		t.Error("删除容器不该带 -f（会绕过「先停止」）")
	}
	// 4) 审计必须是 destructive
	logText := readAudit(t, homeDir)
	if !strings.Contains(logText, `"action":"container.rm"`) || !strings.Contains(logText, `"level":"destructive"`) {
		t.Errorf("审计缺少 destructive 记录: %s", logText)
	}
	// 5) 找不到容器 → 404
	if w, _ := doJSON(t, s, "DELETE", "/api/containers/ghost?confirm=ghost", ""); w.Code != http.StatusNotFound {
		t.Errorf("不存在的容器应 404，实际 %d", w.Code)
	}
}

func TestHandleImages(t *testing.T) {
	s, _ := newTestServer(standardReply)
	w, body := doJSON(t, s, "GET", "/api/images", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", w.Code)
	}
	stats, _ := body["stats"].(map[string]any)
	if stats["total"] != float64(2) || stats["dangling"] != float64(1) {
		t.Errorf("镜像统计不对: %v", stats)
	}
}

// TestImageDeleteConfirm 守「删镜像要输入镜像标签；悬空镜像用短 ID」。
func TestImageDeleteConfirm(t *testing.T) {
	setHome(t)
	s, f := newTestServer(standardReply)

	// 不带 confirm
	if w, _ := doJSON(t, s, "DELETE", "/api/images/aaaabbbbcccc", ""); w.Code != http.StatusBadRequest {
		t.Errorf("不带 confirm 应 400，实际 %d", w.Code)
	}
	// confirm 与标签不符
	if w, _ := doJSON(t, s, "DELETE", "/api/images/aaaabbbbcccc?confirm=latest", ""); w.Code != http.StatusBadRequest {
		t.Errorf("confirm 不符应 400，实际 %d", w.Code)
	}
	// 正确：完整 repo:tag
	w, _ := doJSON(t, s, "DELETE", "/api/images/aaaabbbbcccc?confirm="+imageQuery("ghcr.io/iotapanel/workbuddy-manager:latest"), "")
	if w.Code != http.StatusOK {
		t.Fatalf("正确确认应成功: %d %s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(f.last(), []string{"rmi", imageID1}) {
		t.Errorf("rmi 命令不对: %q", f.last())
	}
	// 悬空镜像：用短 ID 作为确认标识
	if w, _ := doJSON(t, s, "DELETE", "/api/images/111122223333?confirm=111122223333", ""); w.Code != http.StatusOK {
		t.Errorf("悬空镜像用短 ID 确认应成功，实际 %d %s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(f.last(), []string{"rmi", imageID2}) {
		t.Errorf("悬空镜像 rmi 命令不对: %q", f.last())
	}
	// 不存在的镜像
	if w, _ := doJSON(t, s, "DELETE", "/api/images/deadbeefdead?confirm=deadbeefdead", ""); w.Code != http.StatusNotFound {
		t.Errorf("不存在的镜像应 404，实际 %d", w.Code)
	}
}

// TestVolumeDelete 守「只允许删未使用卷」。
func TestVolumeDelete(t *testing.T) {
	setHome(t)
	s, f := newTestServer(standardReply)

	w, body := doJSON(t, s, "DELETE", "/api/volumes/appdata?confirm=1", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("在用的卷应 409，实际 %d（%s）", w.Code, w.Body.String())
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "容器在用") {
		t.Errorf("提示应说明原因: %q", msg)
	}
	for _, c := range f.all() {
		if len(c) > 0 && c[0] == "volume" && len(c) > 1 && c[1] == "rm" {
			t.Fatalf("在用的卷却执行了删除: %q", c)
		}
	}
	// 缺少 confirm=1
	if w, _ := doJSON(t, s, "DELETE", "/api/volumes/cache-data", ""); w.Code != http.StatusBadRequest {
		t.Errorf("缺少 confirm=1 应 400，实际 %d", w.Code)
	}
	// 未使用的卷可以删
	if w, _ := doJSON(t, s, "DELETE", "/api/volumes/cache-data?confirm=1", ""); w.Code != http.StatusOK {
		t.Fatalf("未使用的卷应可删: %d %s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(f.last(), []string{"volume", "rm", "cache-data"}) {
		t.Errorf("volume rm 命令不对: %q", f.last())
	}
	// 不存在的卷
	if w, _ := doJSON(t, s, "DELETE", "/api/volumes/nope?confirm=1", ""); w.Code != http.StatusNotFound {
		t.Errorf("不存在的卷应 404，实际 %d", w.Code)
	}
}

func TestHandleVolumesAndNetworks(t *testing.T) {
	s, _ := newTestServer(standardReply)
	_, body := doJSON(t, s, "GET", "/api/volumes", "")
	list, _ := body["volumes"].([]any)
	if len(list) != 2 {
		t.Fatalf("卷数 = %d", len(list))
	}
	first, _ := list[0].(map[string]any)
	if first["name"] != "appdata" || first["in_use"] != true {
		t.Errorf("appdata 应被标记为在用: %v", first)
	}
	stats, _ := body["stats"].(map[string]any)
	if stats["in_use"] != float64(1) {
		t.Errorf("在用卷数 = %v", stats["in_use"])
	}

	_, body = doJSON(t, s, "GET", "/api/networks", "")
	nets, _ := body["networks"].([]any)
	if len(nets) != 2 {
		t.Fatalf("网络数 = %d", len(nets))
	}
	br, _ := nets[0].(map[string]any)
	if br["name"] != "bridge" || br["containers"] != float64(2) {
		t.Errorf("bridge 上应有 2 个容器: %v", br)
	}
}

func TestComposeList(t *testing.T) {
	root, file := composeProjectDir(t)
	s, _ := newTestServer(standardReply)
	s.composeDir = root

	w, body := doJSON(t, s, "GET", "/api/compose", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", w.Code)
	}
	projects, _ := body["projects"].([]any)
	if len(projects) != 1 {
		t.Fatalf("项目数 = %d", len(projects))
	}
	p, _ := projects[0].(map[string]any)
	if p["name"] != "workbuddy" {
		t.Errorf("项目名 = %v", p["name"])
	}
	if p["file"] != file {
		t.Errorf("compose 文件 = %v，期望 %s", p["file"], file)
	}
	if p["services_total"] != float64(2) || p["services_running"] != float64(1) {
		t.Errorf("服务统计不对: %v/%v", p["services_running"], p["services_total"])
	}
	if p["state"] != "partial" {
		t.Errorf("状态 = %v", p["state"])
	}

	// 没配 PANEL_HOME（composeDir 为空）时也要降级说明
	s2, _ := newTestServer(standardReply)
	_, body = doJSON(t, s2, "GET", "/api/compose", "")
	if body["supported"] != false {
		t.Error("没有 compose 目录时应标记 supported=false")
	}
}

// TestComposeDownConfirm 守「down 必须输入项目名」，并且真正执行的是白名单里的文件。
func TestComposeDownConfirm(t *testing.T) {
	homeDir := setHome(t)
	root, file := composeProjectDir(t)
	s, f := newTestServer(standardReply)
	s.composeDir = root

	// 不带 confirm
	if w, _ := doJSON(t, s, "POST", "/api/compose/workbuddy/down", ""); w.Code != http.StatusBadRequest {
		t.Errorf("没有 confirm 应 400，实际 %d", w.Code)
	}
	// confirm 不匹配
	if w, _ := doJSON(t, s, "POST", "/api/compose/workbuddy/down?confirm=other", ""); w.Code != http.StatusBadRequest {
		t.Errorf("confirm 不符应 400，实际 %d", w.Code)
	}
	for _, c := range f.all() {
		if len(c) > 0 && c[0] == "compose" {
			t.Fatalf("确认不通过却调用了 compose: %q", c)
		}
	}
	// 正确确认 → 后台任务
	w, body := doJSON(t, s, "POST", "/api/compose/workbuddy/down?confirm=workbuddy", "")
	if w.Code != http.StatusOK {
		t.Fatalf("应启动任务: %d %s", w.Code, w.Body.String())
	}
	id, _ := body["job_id"].(string)
	if id == "" {
		t.Fatal("响应应包含 job_id")
	}
	j := waitJob(t, s, id)
	if j.State != jobDone {
		t.Fatalf("任务应完成，实际 %s（%s）", j.State, j.Error)
	}
	if !f.contains([]string{"compose", "-f", file, "down"}) {
		t.Errorf("没有执行预期的 compose down: %q", f.all())
	}
	// 后台任务是「先置状态、再写审计」两段，所以这里等审计落盘再断言；
	// 同时守住审计写进 setHome 指定的临时目录（而不是插件包目录）。
	if a := waitAudit(t, homeDir, "compose.down"); !strings.Contains(a, `"target":"workbuddy"`) {
		t.Errorf("审计应记录 target=workbuddy: %s", a)
	}

	// 项目不存在 / 越界 → 400
	if w, _ := doJSON(t, s, "POST", "/api/compose/not-exist/up", ""); w.Code != http.StatusBadRequest {
		t.Errorf("不存在的项目应 400，实际 %d", w.Code)
	}
	if w, _ := doJSON(t, s, "POST", "/api/compose/workbuddy/destroy", ""); w.Code != http.StatusNotFound {
		t.Errorf("未知动作应 404，实际 %d", w.Code)
	}

	// up 走确认后也应该能跑起来
	w, body = doJSON(t, s, "POST", "/api/compose/workbuddy/up", "")
	if w.Code != http.StatusOK {
		t.Fatalf("up 应启动任务: %d", w.Code)
	}
	if j := waitJob(t, s, body["job_id"].(string)); j.State != jobDone {
		t.Errorf("up 任务应完成: %s", j.State)
	}
	if !f.contains([]string{"compose", "-f", file, "up", "-d"}) {
		t.Errorf("没有执行预期的 compose up: %q", f.all())
	}
}

// TestImagePullJob 守拉取镜像走后台任务（否则会被网关 30 秒超时掐断）。
func TestImagePullJob(t *testing.T) {
	setHome(t)
	s, f := newTestServer(func(argv []string) (string, error) {
		if argv[0] == "pull" {
			return "latest: Pulling from library/nginx\nDigest: sha256:abc\nStatus: Downloaded newer image for nginx:latest\n", nil
		}
		return standardReply(argv)
	})
	w, body := doJSON(t, s, "POST", "/api/images/pull", `{"ref":"nginx:latest"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("拉取应返回任务: %d %s", w.Code, w.Body.String())
	}
	id, _ := body["job_id"].(string)
	if id == "" {
		t.Fatal("响应应包含 job_id")
	}
	if body["timeout_sec"] != float64(600) {
		t.Errorf("拉取超时应是 10 分钟，实际 %v", body["timeout_sec"])
	}
	j := waitJob(t, s, id)
	if j.State != jobDone {
		t.Fatalf("任务应成功，实际 %s（%s）", j.State, j.Error)
	}
	if !f.contains([]string{"pull", "nginx:latest"}) {
		t.Errorf("没有执行 pull: %q", f.all())
	}
	if !strings.Contains(j.Output, "Downloaded newer image") {
		t.Errorf("任务输出应保留 docker 的进度: %q", j.Output)
	}

	// 非法镜像名
	if w, _ := doJSON(t, s, "POST", "/api/images/pull", `{"ref":"-evil"}`); w.Code != http.StatusBadRequest {
		t.Errorf("非法镜像名应 400，实际 %d", w.Code)
	}
	// 坏请求体
	if w, _ := doJSON(t, s, "POST", "/api/images/pull", `{`); w.Code != http.StatusBadRequest {
		t.Errorf("坏请求体应 400，实际 %d", w.Code)
	}
	// 任务不存在
	if w, _ := doJSON(t, s, "GET", "/api/jobs/nope", ""); w.Code != http.StatusNotFound {
		t.Errorf("未知任务应 404，实际 %d", w.Code)
	}
}

// TestIndexPage 守页面本身：接入共享主题（配色与深浅由面板统一管理）、没有深色兜底。
func TestIndexPage(t *testing.T) {
	s, _ := newTestServer(standardReply)
	w := doReq(t, s, "GET", "/", "")
	if w.Code != http.StatusOK {
		t.Fatalf("页面状态码 = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	page := w.Body.String()
	for _, want := range []string{
		"/css/panel-theme.css", // 共享主题配色（5 套主题 + 深浅模式）
		"/js/panel-theme.js",   // 跟随面板主题
		"Docker 管理",            // 页面标题
		"输入容器名",                // 删除确认要手打名字
		"未安装或当前用户无 docker 权限",  // 降级文案
		"不提供",                  // 明确说明没有一键清理
	} {
		if !strings.Contains(page, want) {
			t.Errorf("页面缺少 %q", want)
		}
	}
	// 上一版用深色兜底被投诉过，这里守住「不要深色兜底」
	if strings.Contains(page, "prefers-color-scheme: dark") {
		t.Error("页面不该再带深色兜底")
	}
}
