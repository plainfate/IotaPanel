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

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
)

// fakeRunner 是内存版 crontab，测试里替代真实的 `crontab` 命令。
type fakeRunner struct {
	content   string
	available bool
	reason    string
	writes    []string
	failWrite bool
}

func (f *fakeRunner) Available() (bool, string) { return f.available, f.reason }

func (f *fakeRunner) Read() (string, error) { return f.content, nil }

func (f *fakeRunner) Write(c string) error {
	if f.failWrite {
		return errWriteFailed
	}
	f.writes = append(f.writes, c)
	f.content = c
	return nil
}

var errWriteFailed = &writeError{}

type writeError struct{}

func (*writeError) Error() string { return "写入失败（测试用）" }

const sampleCrontab = `# 系统里原有的注释行
*/5 * * * * /usr/local/bin/backup.sh >> /var/log/backup.log 2>&1  # iota:aaaa1111 每晚备份
# 0 4 * * * /opt/clean.sh  # iota:bbbb2222 已停用的清理任务
0 4 * * 1 /usr/bin/apt-get update
@hourly /opt/poll.sh
`

// TestParseCrontab 守「面板条目」与「手工条目」的区分：
// 区分错了，面板一次保存就会把别人手工加的任务清掉（这是最不能接受的事故）。
func TestParseCrontab(t *testing.T) {
	lines := parseCrontab(sampleCrontab)
	var managed, disabled, external int
	for _, ln := range lines {
		if ln.entry == nil {
			continue
		}
		if ln.entry.Managed {
			managed++
			if !ln.entry.Enabled {
				disabled++
			}
		}
	}
	// 手工行（apt-get / @hourly）在 parseCrontab 里算 raw 行，count 由外部解析
	if managed != 2 {
		t.Fatalf("应识别 2 条面板条目，实际 %d", managed)
	}
	if disabled != 1 {
		t.Fatalf("应识别 1 条停用条目，实际 %d", disabled)
	}

	// 手工条目能被 parseExternalLine 展示出来
	for _, raw := range []string{"0 4 * * 1 /usr/bin/apt-get update", "@hourly /opt/poll.sh"} {
		e := parseExternalLine(raw)
		if e == nil {
			t.Fatalf("手工条目应能被解析展示: %q", raw)
		}
		if e.Managed {
			t.Errorf("手工条目不应被标成面板管理: %q", raw)
		}
		external++
	}
	if external != 2 {
		t.Fatalf("手工条目应为 2 条，实际 %d", external)
	}

	// 注释解析与命令还原（第一行是系统注释，要按 id 找面板条目）
	var first *Entry
	for _, ln := range lines {
		if ln.entry != nil && ln.entry.ID == "aaaa1111" {
			first = ln.entry
		}
	}
	if first == nil {
		t.Fatal("没找到 id=aaaa1111 的面板条目")
	}
	if first.ID != "aaaa1111" {
		t.Errorf("ID 解析错误: %q", first.ID)
	}
	if first.Comment != "每晚备份" {
		t.Errorf("备注解析错误: %q", first.Comment)
	}
	if first.Command != "/usr/local/bin/backup.sh >> /var/log/backup.log 2>&1" {
		t.Errorf("命令解析错误: %q", first.Command)
	}
	if first.Human != "每 5 分钟" {
		t.Errorf("人话解析错误: %q", first.Human)
	}
}

// TestRenderRoundTrip 守「写回去的行还能被自己读回来」，并且手工行一字不动。
func TestRenderRoundTrip(t *testing.T) {
	lines := parseCrontab(sampleCrontab)
	out := render(lines)
	if !strings.Contains(out, "/usr/bin/apt-get update") {
		t.Fatal("手工条目在写回时被丢了")
	}
	if !strings.Contains(out, "@hourly /opt/poll.sh") {
		t.Fatal("手工宏条目在写回时被丢了")
	}
	again := parseCrontab(out)
	if len(again) != len(lines) {
		t.Fatalf("写回后再解析行数不一致：%d vs %d", len(again), len(lines))
	}
	// 停用条目应保持停用（整行注释 + 标记）
	out2 := render(again)
	if strings.Count(out2, "# iota:") != 2 {
		t.Errorf("标记数量不对: %s", out2)
	}
	if !strings.Contains(out2, "# 0 4 * * * /opt/clean.sh") {
		t.Errorf("停用条目应保持注释形态: %s", out2)
	}
}

// TestRenderDisabledKeepsMarker 守「停用后再启用」链路：注释形态必须仍能被识别成面板条目。
func TestRenderDisabledKeepsMarker(t *testing.T) {
	lines := parseCrontab(sampleCrontab)
	var e *Entry
	for _, ln := range lines {
		if ln.entry != nil && ln.entry.ID == "aaaa1111" {
			e = ln.entry
		}
	}
	if e == nil {
		t.Fatal("没找到 id=aaaa1111 的面板条目")
	}
	e.Enabled = false
	out := render(lines)
	back := parseCrontab(out)
	found := false
	for _, ln := range back {
		if ln.entry != nil && ln.entry.ID == e.ID {
			found = true
			if ln.entry.Enabled {
				t.Error("停用后重新解析却变成启用")
			}
		}
	}
	if !found {
		t.Error("停用后的条目在重新解析时丢失（会被当成手工行）")
	}
}

// newTestServer 构造一个带假 crontab 的 server。
func newTestServer(content string) (*server, *fakeRunner) {
	f := &fakeRunner{content: content, available: true}
	return &server{run: f}, f
}

func doJSON(t *testing.T, s *server, method, target, body string) (*httptest.ResponseRecorder, map[string]any) {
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
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

// TestCreateValidation 守「写错时间/命令会被拦住并给出人话提示」。
func TestCreateValidation(t *testing.T) {
	s, _ := newTestServer(sampleCrontab)
	cases := []struct {
		body string
		want int
	}{
		{`{"schedule":"*/5 * * * *","command":"echo hi"}`, http.StatusOK},
		{`{"schedule":"","command":"echo hi"}`, http.StatusBadRequest},
		{`{"schedule":"* * * *","command":"echo hi"}`, http.StatusBadRequest},
		{`{"schedule":"*/5 * * * *","command":""}`, http.StatusBadRequest},
		{`{"schedule":"*/5 * * * *","command":"echo a\necho b"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		w, _ := doJSON(t, s, "POST", "/api/entries", c.body)
		if w.Code != c.want {
			t.Errorf("body=%s 期望 %d，实际 %d（%s）", c.body, c.want, w.Code, w.Body.String())
		}
	}
}

// TestCreateKeepsExternalLines 守核心承诺：面板加任务不能动别人的手工条目。
func TestCreateKeepsExternalLines(t *testing.T) {
	s, f := newTestServer(sampleCrontab)
	w, _ := doJSON(t, s, "POST", "/api/entries", `{"schedule":"0 5 * * *","command":"echo new","comment":"测试"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("新增失败: %s", w.Body.String())
	}
	if len(f.writes) != 1 {
		t.Fatalf("应写入 1 次，实际 %d", len(f.writes))
	}
	out := f.writes[0]
	for _, keep := range []string{"/usr/bin/apt-get update", "@hourly /opt/poll.sh", "# 系统里原有的注释行"} {
		if !strings.Contains(out, keep) {
			t.Errorf("写入后手工/注释内容丢失: %q\n%s", keep, out)
		}
	}
	if !strings.Contains(out, "echo new") {
		t.Error("新条目没有写进去")
	}
	if !strings.Contains(out, "0 5 * * *") {
		t.Error("新条目的时间表达式没有写对")
	}
}

// TestUpdateToggle 守启停链路（启用→停用→启用）。
func TestUpdateToggle(t *testing.T) {
	s, f := newTestServer(sampleCrontab)
	w, _ := doJSON(t, s, "PUT", "/api/entries/aaaa1111", `{"enabled":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("停用失败: %s", w.Body.String())
	}
	if !strings.Contains(f.writes[0], "# */5 * * * *") {
		t.Errorf("停用应写成注释行: %s", f.writes[0])
	}
	w, _ = doJSON(t, s, "PUT", "/api/entries/aaaa1111", `{"enabled":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("启用失败: %s", w.Body.String())
	}
	if strings.Contains(f.writes[1], "# */5 * * * *") {
		t.Errorf("启用后不应还是注释行: %s", f.writes[1])
	}
}

// TestDeleteAndMissing 守删除与「找不到条目时给出可操作提示」。
func TestDeleteAndMissing(t *testing.T) {
	s, f := newTestServer(sampleCrontab)
	w, _ := doJSON(t, s, "DELETE", "/api/entries/aaaa1111", "")
	if w.Code != http.StatusOK {
		t.Fatalf("删除失败: %s", w.Body.String())
	}
	if strings.Contains(f.writes[0], "aaaa1111") {
		t.Error("删除后标记仍留在 crontab 里")
	}
	w, body := doJSON(t, s, "DELETE", "/api/entries/nonexistent", "")
	if w.Code != http.StatusNotFound {
		t.Errorf("删除不存在的条目应 404，实际 %d", w.Code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "刷新") {
		t.Errorf("错误提示应告诉用户下一步（刷新），实际: %q", msg)
	}
}

// TestPreview 守前端「边输入边校验」接口。
func TestPreview(t *testing.T) {
	s, _ := newTestServer("")
	w, body := doJSON(t, s, "GET", "/api/preview?schedule="+url.QueryEscape("*/10 * * * *"), "")
	if w.Code != http.StatusOK || body["valid"] != true {
		t.Fatalf("合法表达式应通过: %d %v", w.Code, body)
	}
	if body["human"] != "每 10 分钟" {
		t.Errorf("人话 = %v", body["human"])
	}
	w, body = doJSON(t, s, "GET", "/api/preview?schedule="+url.QueryEscape("not-a-cron"), "")
	if body["valid"] != false {
		t.Errorf("非法表达式应被拒绝: %v", body)
	}
}

// TestUnavailableDegrades 守「系统没有 cron 时页面明确说明，而不是报一堆错误」。
func TestUnavailableDegrades(t *testing.T) {
	f := &fakeRunner{available: false, reason: "系统里找不到 crontab 命令"}
	s := &server{run: f}
	w, body := doJSON(t, s, "GET", "/api/entries", "")
	if w.Code != http.StatusOK {
		t.Fatalf("不可用时也应返回 200 + 说明，实际 %d", w.Code)
	}
	if body["supported"] != false {
		t.Error("应标记 supported=false")
	}
	if reason, _ := body["reason"].(string); !strings.Contains(reason, "crontab") {
		t.Errorf("应说明原因，实际 %q", reason)
	}
}

// TestRunOnceExecutes 守「立即运行一次」：真跑一次 shell 命令并回传输出。
// Windows 上没有 /bin/sh，跳过（插件本身是 Linux-only）。
func TestRunOnceExecutes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux-only：需要 /bin/sh")
	}
	s, _ := newTestServer(sampleCrontab)
	w, body := doJSON(t, s, "POST", "/api/entries/aaaa1111/run", "")
	if w.Code != http.StatusOK {
		t.Fatalf("运行接口失败: %s", w.Body.String())
	}
	if _, has := body["duration_ms"]; !has {
		t.Error("响应应包含耗时")
	}
}
