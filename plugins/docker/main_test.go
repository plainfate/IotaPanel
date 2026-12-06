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

// 这一层测试守的是四件最容易出人命的事：
//   1. 生成的 docker 命令逐字正确（plan* 与执行分离，测试里绝不真的调用 docker）；
//   2. 删除必须带对的确认名，确认不通过时连命令都不该生成；
//   3. compose 的项目名不许穿出 $PANEL_HOME/compose（否则等于任意路径读写 + 起容器）；
//   4. 日志再大也不会把内存和浏览器搞挂，且必须明确告诉用户「被截断了」。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 假 docker ----------

// fakeRunner 是内存版 docker：记录每条命令，并返回预置输出。
type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	reply func(argv []string) (string, error)
}

func (f *fakeRunner) Run(ctx context.Context, argv []string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	f.mu.Unlock()
	if f.reply == nil {
		return "", nil
	}
	return f.reply(argv)
}

func (f *fakeRunner) all() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	copy(out, f.calls)
	return out
}

// last 返回最后一条命令（测试里断言「实际执行了什么」）。
func (f *fakeRunner) last() []string {
	calls := f.all()
	if len(calls) == 0 {
		return nil
	}
	return calls[len(calls)-1]
}

func (f *fakeRunner) contains(want []string) bool {
	for _, c := range f.all() {
		if reflect.DeepEqual(c, want) {
			return true
		}
	}
	return false
}

const (
	containerID1 = "9f3c1a2b4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8"
	containerID2 = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f89f0"
	imageID1     = "sha256:aaaabbbbccccddddeeeeffff0000111122223333444455556666777788889999"
	imageID2     = "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff"
)

// samplePS 是 `docker ps --format '{{json .}}'` 的逐行输出（与真机格式一致）。
const samplePS = `{"Command":"nginx -g daemon off;","CreatedAt":"2026-11-30 20:00:00 +0800 CST","ID":"` + containerID1 + `","Image":"ghcr.io/iotapanel/workbuddy-manager:latest","Labels":"","LocalVolumes":"1","Mounts":"appdata:/data","Names":"workbuddy-manager","Networks":"bridge","Ports":"0.0.0.0:8080->80/tcp, :::8080->80/tcp","RunningFor":"2 days ago","Size":"0B","State":"running","Status":"Up 2 days"}
{"Command":"redis-server","CreatedAt":"2026-11-29 09:30:00 +0800 CST","ID":"` + containerID2 + `","Image":"redis:7","Labels":"","LocalVolumes":"0","Mounts":"","Names":"cache","Networks":"bridge,appnet","Ports":"","RunningFor":"3 hours ago","Size":"0B","State":"exited","Status":"Exited (0) 3 hours ago"}`

const sampleImages = `{"Containers":"N/A","CreatedAt":"2026-11-25 10:00:00 +0800 CST","CreatedSince":"5 days ago","Digest":"<none>","ID":"` + imageID1 + `","Repository":"ghcr.io/iotapanel/workbuddy-manager","SharedSize":"N/A","Size":"187MB","Tag":"latest","UniqueSize":"N/A","VirtualSize":"N/A"}
{"Containers":"N/A","CreatedAt":"2026-11-20 10:00:00 +0800 CST","CreatedSince":"10 days ago","Digest":"<none>","ID":"` + imageID2 + `","Repository":"<none>","SharedSize":"N/A","Size":"1.2GB","Tag":"<none>","UniqueSize":"N/A","VirtualSize":"N/A"}`

const sampleVolumes = `{"Availability":"N/A","Driver":"local","Group":"N/A","Labels":"","Links":"N/A","Mountpoint":"/var/lib/docker/volumes/appdata/_data","Name":"appdata","Scope":"local"}
{"Availability":"N/A","Driver":"local","Group":"N/A","Labels":"","Links":"N/A","Mountpoint":"/var/lib/docker/volumes/cache-data/_data","Name":"cache-data","Scope":"local"}`

const sampleNetworks = `{"CreatedAt":"2026-11-20 10:00:00.000000000 +0800 CST","Driver":"bridge","ID":"0f0e0d0c0b0a09080706050403020100ffeeddccbbaa99887766554433221100","IPv6":"false","Internal":"false","Labels":"","Name":"bridge","Scope":"local"}
{"CreatedAt":"2026-11-21 10:00:00.000000000 +0800 CST","Driver":"bridge","ID":"1111111111111111111111111111111111111111111111111111111111111111","IPv6":"false","Internal":"false","Labels":"","Name":"appnet","Scope":"local"}`

const sampleDF = `{"Type":"Images","TotalCount":"21","Active":"3","Size":"3.9GB","Reclaimable":"1.2GB (30%)"}
{"Type":"Containers","TotalCount":"8","Active":"6","Size":"120MB","Reclaimable":"0B (0%)"}
{"Type":"Local Volumes","TotalCount":"5","Active":"2","Size":"1.055GB","Reclaimable":"0B (0%)"}
{"Type":"Build Cache","TotalCount":"10","Active":"0","Size":"0B","Reclaimable":"0B"}`

const sampleInspect = `{"Id":"` + containerID1 + `","Name":"/workbuddy-manager","Image":"sha256:abc","Created":"2026-11-28T12:00:00.000000000Z","State":{"Status":"running","Running":true,"StartedAt":"2026-11-28T12:00:01.000000000Z","FinishedAt":"0001-01-01T00:00:00Z"},"Config":{"Image":"ghcr.io/iotapanel/workbuddy-manager:latest","Cmd":["nginx","-g","daemon off;"],"Entrypoint":null},"HostConfig":{"RestartPolicy":{"Name":"unless-stopped"}},"Mounts":[{"Type":"volume","Name":"appdata","Source":"/var/lib/docker/volumes/appdata/_data","Destination":"/data","Mode":"z","RW":true},{"Type":"bind","Name":"","Source":"/etc/localtime","Destination":"/etc/localtime","Mode":"ro","RW":false}],"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"8080"},{"HostIp":"::","HostPort":"8080"}],"443/tcp":null},"Networks":{"bridge":{"IPAddress":"172.17.0.2"}}}}`

const sampleComposePS = `[{"Name":"workbuddy-web-1","Service":"web","State":"running"},{"Name":"workbuddy-db-1","Service":"db","State":"exited"}]`

const sampleLogs = `2026-11-30T21:00:00.000000000Z INFO starting
2026-11-30T21:01:00.000000000Z INFO ready
`

// standardReply 模拟一台「docker 版本 29.1.3、2 个容器、2 个镜像、2 个卷」的机器。
func standardReply(argv []string) (string, error) {
	if len(argv) == 0 {
		return "", nil
	}
	switch argv[0] {
	case "version":
		return "29.1.3\n", nil
	case "ps":
		return samplePS, nil
	case "images":
		return sampleImages, nil
	case "volume":
		return sampleVolumes, nil
	case "network":
		return sampleNetworks, nil
	case "system":
		return sampleDF, nil
	case "inspect":
		return sampleInspect, nil
	case "logs":
		return sampleLogs, nil
	case "compose":
		return sampleComposePS, nil
	}
	return "", nil
}

func newTestServer(reply func(argv []string) (string, error)) (*server, *fakeRunner) {
	f := &fakeRunner{reply: reply}
	return &server{run: f, jobs: newJobStore()}, f
}

func doReq(t *testing.T, s *server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	return w
}

func doJSON(t *testing.T, s *server, method, target, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	w := doReq(t, s, method, target, body)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

// setHome 把审计目录指到临时目录（audit 每次现算 path，所以改 home 立刻生效）。
//
// 走 setPanelHome 而不是直接赋值：审计可能由后台任务协程写，
// 直接赋值会和它撞上（CI 的 go test -race 抓到过）。
func setHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := setPanelHome(dir)
	t.Cleanup(func() { setPanelHome(old) })
	return dir
}

func readAudit(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "logs", auditFileName))
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	return string(b)
}

// waitAudit 等后台任务的审计落盘。
// 后台任务是「先置状态、再写审计」两段，测试只等状态就会在临时目录被回收后才写审计——
// 那正是上一版偶尔在包目录里冒出 logs/ 的原因。
func waitAudit(t *testing.T, dir, action string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "logs", auditFileName)); err == nil &&
			strings.Contains(string(b), `"action":"`+action+`"`) {
			return string(b)
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---------- 命令生成 ----------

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

// ---------- 解析 ----------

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

// ---------- compose 白名单 ----------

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

// ---------- HTTP 层 ----------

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

// composeProjectDir 准备一个临时 compose 目录，里面放一个项目。
func composeProjectDir(t *testing.T) (root, file string) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(root, "workbuddy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(file, []byte("services:\n  web:\n    image: nginx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, file
}

func waitJob(t *testing.T, s *server, id string) job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := s.jobs.get(id); ok && j.State != jobRunning {
			return j
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("任务 %s 没有在 5 秒内结束", id)
	return job{}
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

// TestIndexPage 守页面本身：浅色莫奈色板在、没有深色兜底、主题从 localStorage 读。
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
		"--bg: #f6f4ef",                    // 浅色莫奈配色
		"body[data-theme=\"ocean\"]",       // 四套色板都在
		"localStorage.getItem('mp-theme')", // 跟随面板主题
		"Docker 管理",                        // 页面标题
		"输入容器名",                            // 删除确认要手打名字
		"未安装或当前用户无 docker 权限",              // 降级文案
		"不提供",                              // 明确说明没有一键清理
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

// imageQuery 把 repo:tag 编码成查询参数（冒号在 URL 里必须转义，否则部分代理会截断）。
func imageQuery(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, ":", "%3A"), "/", "%2F")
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
