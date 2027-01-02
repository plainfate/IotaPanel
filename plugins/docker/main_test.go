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

// ---------- 解析 ----------

// ---------- compose 白名单 ----------

// ---------- HTTP 层 ----------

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

// imageQuery 把 repo:tag 编码成查询参数（冒号在 URL 里必须转义，否则部分代理会截断）。
func imageQuery(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, ":", "%3A"), "/", "%2F")
}
