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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestPlanCommands 逐字断言生成的参数。
// 这些断言是「命令预览」与「双确认」能被信任的前提：界面显示什么，就必须执行什么。
func TestPlanCommands(t *testing.T) {
	cases := []struct {
		name string
		got  []string
		err  error
		want []string
	}{
		{"version", planVersion(), nil, []string{"version", "--format", "{{.Server.Version}}"}},
		{"ps", planPS(false), nil, []string{"ps", "--no-trunc", "--format", "{{json .}}"}},
		{"ps all", planPS(true), nil, []string{"ps", "--all", "--no-trunc", "--format", "{{json .}}"}},
		{"images", planImages(), nil, []string{"images", "--no-trunc", "--format", "{{json .}}"}},
		{"volumes", planVolumes(), nil, []string{"volume", "ls", "--format", "{{json .}}"}},
		{"networks", planNetworks(), nil, []string{"network", "ls", "--format", "{{json .}}"}},
		{"df", planDiskUsage(), nil, []string{"system", "df", "--format", "{{json .}}"}},
		{"compose ps", planComposePS("/p/compose/app/docker-compose.yml"), nil,
			[]string{"compose", "-f", "/p/compose/app/docker-compose.yml", "ps", "--all", "--format", "json"}},
	}
	logs, err := planLogs("workbuddy-manager", 50)
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"logs", logs, err, []string{"logs", "--tail", "50", "--timestamps", "workbuddy-manager"}})

	stop, err := planContainerAction("stop", "workbuddy-manager")
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"stop", stop, err, []string{"stop", "workbuddy-manager"}})

	rm, err := planRemoveContainer("workbuddy-manager")
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"rm", rm, err, []string{"rm", "workbuddy-manager"}})

	pull, err := planPull("nginx:latest")
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"pull", pull, err, []string{"pull", "nginx:latest"}})

	inspect, err := planInspect("workbuddy-manager")
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"inspect", inspect, err, []string{"inspect", "--format", "{{json .}}", "workbuddy-manager"}})

	volRm, err := planRemoveVolume("appdata")
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"volume rm", volRm, err, []string{"volume", "rm", "appdata"}})

	composeDown, err := planComposeAction("/p/compose/app/compose.yaml", "down")
	cases = append(cases, struct {
		name string
		got  []string
		err  error
		want []string
	}{"compose down", composeDown, err,
		[]string{"compose", "-f", "/p/compose/app/compose.yaml", "down"}})

	for _, c := range cases {
		if c.err != nil {
			t.Fatalf("%s: 不该报错: %v", c.name, c.err)
		}
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: 命令不对\n got=%q\nwant=%q", c.name, c.got, c.want)
		}
	}

	// compose down 绝不能带 -v：卷默认保留是「误点 down 不丢数据」的底线
	if strings.Contains(strings.Join(composeDown, " "), "-v") {
		t.Errorf("compose down 不该带 -v（会删卷）: %q", composeDown)
	}
}

// TestPlanRejectsBadInput 守「参数注入」：以 - 开头的值会被 docker 当成选项。
func TestPlanRejectsBadInput(t *testing.T) {
	badRefs := []string{"", " ", "--privileged", "-f", "web;rm -rf /", "web$(id)", "a b", "../etc", "web\nstop"}
	for _, ref := range badRefs {
		if _, err := planContainerAction("stop", ref); err == nil {
			t.Errorf("容器操作参数 %q 应被拒绝", ref)
		}
		if _, err := planRemoveContainer(ref); err == nil {
			t.Errorf("删除容器参数 %q 应被拒绝", ref)
		}
		if _, err := planLogs(ref, 10); err == nil {
			t.Errorf("日志参数 %q 应被拒绝", ref)
		}
		if _, err := planInspect(ref); err == nil {
			t.Errorf("inspect 参数 %q 应被拒绝", ref)
		}
	}
	for _, ref := range []string{"", "-x", "nginx latest", "nginx;id", "a|b"} {
		if _, err := planPull(ref); err == nil {
			t.Errorf("拉取参数 %q 应被拒绝", ref)
		}
	}
	for _, name := range []string{"", "-v", "a b", "../x"} {
		if _, err := planRemoveVolume(name); err == nil {
			t.Errorf("删卷参数 %q 应被拒绝", name)
		}
	}
	if _, err := planContainerAction("exec", "web"); err == nil {
		t.Error("exec 不在允许的动作里，应被拒绝")
	}
	if _, err := planComposeAction("/x/compose.yaml", "destroy"); err == nil {
		t.Error("未知 compose 动作应被拒绝")
	}
}

// TestComposeWhitelist 守「compose 项目只能来自 $PANEL_HOME/compose」。
// 这条一旦破了，面板就成了「读取机器上任意文件并据此起容器」的入口。
func TestComposeWhitelist(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "workbuddy"), 0o755); err != nil {
		t.Fatal(err)
	}
	composeFile := filepath.Join(root, "workbuddy", "docker-compose.yml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 只有 override 文件的目录不算项目
	if err := os.MkdirAll(filepath.Join(root, "half"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "half", "docker-compose.override.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := resolveComposeProject(root, "workbuddy")
	if err != nil {
		t.Fatalf("合法项目应通过: %v", err)
	}
	if !within(root, got) || filepath.Base(got) != "docker-compose.yml" {
		t.Errorf("解析结果不对: %q", got)
	}

	bad := []string{
		"../../../etc/passwd",
		"..",
		".",
		"a/b",
		"/etc/passwd",
		"workbuddy/../../etc",
		"",
		"work buddy",
		"half", // 只有 override 文件
		"not-exist",
	}
	for _, p := range bad {
		if _, err := resolveComposeProject(root, p); err == nil {
			t.Errorf("项目名 %q 应被拒绝", p)
		}
	}

	projects, err := scanComposeProjects(root)
	if err != nil {
		t.Fatalf("扫目录失败: %v", err)
	}
	if len(projects) != 1 || projects[0].Name != "workbuddy" {
		t.Errorf("应只扫出 workbuddy 一个项目: %+v", projects)
	}
}

// TestWithin 单独覆盖「路径包含」判断：软链接用例在 Windows 上要管理员权限才能建，
// 所以把这条护栏的判定逻辑单独测一遍，保证它在任何平台上都被验过。
func TestWithin(t *testing.T) {
	root := filepath.Join(t.TempDir(), "compose")
	in := []string{
		filepath.Join(root, "a", "docker-compose.yml"),
		filepath.Join(root, "a"),
		root,
	}
	for _, p := range in {
		if !within(root, p) {
			t.Errorf("%q 应被判定在 %q 之内", p, root)
		}
	}
	out := []string{
		root + "2",                               // 前缀相同但不是子目录
		filepath.Join(root, "..", "outside.yml"), // 上跳
		filepath.Join(filepath.Dir(root), "x"),
		"/etc/passwd",
	}
	for _, p := range out {
		if within(root, p) {
			t.Errorf("%q 不该被判定在 %q 之内", p, root)
		}
	}
}

// TestComposeSymlinkEscape 守「软链接不能把项目指到目录外」。
func TestComposeSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "outside-compose.yml")
	if err := os.WriteFile(secret, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "evil")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "docker-compose.yml")); err != nil {
		t.Skipf("该平台不允许创建软链接，跳过越界用例: %v", err)
	}
	if _, err := resolveComposeProject(root, "evil"); err == nil {
		t.Fatal("指向目录外的软链接必须被拒绝")
	}
}

// TestPlanEndpoint 守「确认弹窗显示的就是将执行的命令」。
func TestPlanEndpoint(t *testing.T) {
	root, file := composeProjectDir(t)
	s, _ := newTestServer(standardReply)
	s.composeDir = root

	cases := []struct {
		query string
		want  string
	}{
		{"op=container.stop&target=workbuddy-manager", "docker stop workbuddy-manager"},
		{"op=container.rm&target=workbuddy-manager", "docker rm workbuddy-manager"},
		{"op=image.pull&target=nginx:latest", "docker pull nginx:latest"},
		{"op=volume.rm&target=appdata", "docker volume rm appdata"},
		{"op=compose.down&target=workbuddy", "docker compose -f " + file + " down"},
	}
	for _, c := range cases {
		w, body := doJSON(t, s, "GET", "/api/plan?"+c.query, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: 状态码 %d", c.query, w.Code)
		}
		cmds, _ := body["commands"].([]any)
		if len(cmds) != 1 || cmds[0] != c.want {
			t.Errorf("%s: 命令 = %v，期望 %q", c.query, cmds, c.want)
		}
		if warn, _ := body["warning"].(string); warn == "" {
			t.Errorf("%s: 确认弹窗必须有风险提示", c.query)
		}
	}
	// 未知操作与注入参数
	if w, _ := doJSON(t, s, "GET", "/api/plan?op=system.prune", ""); w.Code != http.StatusBadRequest {
		t.Errorf("未知 op 应 400，实际 %d", w.Code)
	}
	if w, _ := doJSON(t, s, "GET", "/api/plan?op=container.stop&target=--privileged", ""); w.Code != http.StatusBadRequest {
		t.Errorf("注入参数应 400，实际 %d", w.Code)
	}
	if w, _ := doJSON(t, s, "GET", "/api/plan?op=compose.up&target=..%2F..%2Fetc", ""); w.Code != http.StatusBadRequest {
		t.Errorf("越界项目名应 400，实际 %d", w.Code)
	}
}

// TestComposeExecPicksInstalledCompose 守「老机器只装了 docker-compose 时 compose 也得能用」。
//
// 2026-12-06 在 174 上撞到的真实形态：那台机器只有 Python 版 docker-compose 1.29.2，
// 硬调 `docker compose -f …` 会回 "unknown shorthand flag: 'f' in -f"，
// 于是整套 compose 功能在真机上等于不存在（本地测试全绿也发现不了）。
func TestComposeExecPicksInstalledCompose(t *testing.T) {
	oldKind, oldPath := currentCompose()
	t.Cleanup(func() { setComposeCmd(oldKind, oldPath) })

	argv := planComposePS("/p/compose/app/docker-compose.yml")
	if len(argv) < 2 || argv[0] != composeSubcmd || argv[1] != "-f" {
		t.Fatalf("compose 的 argv 应以 compose -f 开头，实际 %v", argv)
	}

	// 新版（docker compose）：保持走 docker，不换可执行文件
	setComposeCmd(composeV2, "")
	if bin, args := composeExec(argv); bin != "" {
		t.Errorf("v2 不该换可执行文件，实际 %q", bin)
	} else if strings.Join(args, " ") != strings.Join(argv, " ") {
		t.Errorf("v2 的 argv 不该被改写，实际 %v", args)
	}
	if got := displayCommand(argv); !strings.HasPrefix(got, "docker compose -f ") {
		t.Errorf("v2 的展示命令应写 docker compose，实际 %q", got)
	}

	// 旧版（docker-compose）：换成独立可执行文件，并去掉开头的 compose 段
	setComposeCmd(composeV1, "/usr/bin/docker-compose")
	bin, args := composeExec(argv)
	if bin != "/usr/bin/docker-compose" {
		t.Fatalf("v1 应改用 docker-compose，实际 %q", bin)
	}
	if len(args) == 0 || args[0] != "-f" {
		t.Fatalf("v1 的 argv 应去掉 compose 段、直接从 -f 开始，实际 %v", args)
	}
	if got := displayCommand(argv); !strings.HasPrefix(got, "docker-compose -f ") {
		t.Errorf("v1 的展示命令应写 docker-compose（照抄能跑通），实际 %q", got)
	}

	// 探测不到 docker-compose 时不能把 argv 改坏
	setComposeCmd(composeV1, "")
	if bin, _ := composeExec(argv); bin != "" {
		t.Errorf("没探测到 docker-compose 时不该改写，实际 %q", bin)
	}

	// 非 compose 的子命令一律不受影响
	setComposeCmd(composeV1, "/usr/bin/docker-compose")
	if bin, _ := composeExec([]string{"ps", "--format", "{{json .}}"}); bin != "" {
		t.Errorf("非 compose 命令不该被改写，实际 %q", bin)
	}
}
