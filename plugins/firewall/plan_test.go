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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeRunner 是「假系统」：所有系统命令都记在这，永远不真的执行。
//
// 本机（Windows）上根本没有 nft/iptables/ufw，插件在测试里也绝不允许真去跑
// 防火墙命令——所以每个后端测试都靠它，命令是逐条断言的对象，而不是副作用。
type fakeRunner struct {
	mu      sync.Mutex
	paths   map[string]string // 命令名 → 路径；不在表里 = 系统里没有这个命令
	outputs map[string]string // "name arg1 arg2" → stdout
	errs    map[string]error  // "name arg1 arg2" → 错误
	calls   []fakeCall
}

type fakeCall struct {
	Name string
	Args []string
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		paths:   map[string]string{},
		outputs: map[string]string{},
		errs:    map[string]error{},
	}
}

func callKey(name string, args []string) string {
	return strings.Join(append([]string{name}, args...), " ")
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.paths[name]; ok {
		return p, nil
	}
	return "", errors.New("executable file not found in $PATH")
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{Name: name, Args: append([]string{}, args...)})
	key := callKey(name, args)
	out := f.outputs[key]
	err := f.errs[key]
	f.mu.Unlock()
	return out, err
}

// set 配一条「命令 → 输出」。
func (f *fakeRunner) set(name string, args []string, out string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outputs[callKey(name, args)] = out
}

// setErr 配一条「命令 → 报错」。
func (f *fakeRunner) setErr(name string, args []string, out string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outputs[callKey(name, args)] = out
	f.errs[callKey(name, args)] = err
}

// has 判断是否执行过某条命令（参数逐条比对）。
func (f *fakeRunner) has(name string, args ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := callKey(name, args)
	for _, c := range f.calls {
		if callKey(c.Name, c.Args) == want {
			return true
		}
	}
	return false
}

// hasPrefix 判断是否执行过「以这些参数开头」的命令（用于带注释/句柄的命令）。
func (f *fakeRunner) hasPrefix(name string, args ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.Name != name || len(c.Args) < len(args) {
			continue
		}
		ok := true
		for i, a := range args {
			if c.Args[i] != a {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (f *fakeRunner) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// newTestServer 造一个「后端固定、SSH 端口固定、审计写临时目录」的 server。
// forceKind 跳过平台探测，这样 Windows 开发机上也能测 Linux 后端的行为。
func newTestServer(t *testing.T, f *fakeRunner, kind string) *server {
	t.Helper()
	dir := t.TempDir()
	oldAudit, oldState := auditDir, stateDir
	auditDir = dir
	stateDir = dir
	t.Cleanup(func() {
		auditDir, stateDir = oldAudit, oldState
	})
	srv := &server{
		run:       f,
		probe:     &prober{},
		store:     &ruleStore{dir: filepath.Join(dir, "state")},
		rolls:     newRollbackStore(),
		forceKind: kind,
		sshPorts:  func(context.Context) []string { return []string{"22"} },
	}
	// 收尾时停掉所有倒计时：否则测试结束后定时器还会往假 runner 里发恢复命令，
	// 让「哪些命令被执行过」的断言变得不可预期。
	t.Cleanup(func() {
		srv.rolls.mu.Lock()
		defer srv.rolls.mu.Unlock()
		for _, p := range srv.rolls.items {
			if p.timer != nil {
				p.timer.Stop()
			}
		}
	})
	return srv
}

// globSnapshots 列出落盘的快照文件（<stateDir>/snapshots/ 下）。
func globSnapshots() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, "snapshots"))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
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
	r.RemoteAddr = "192.168.31.26:51234"
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

// readAudit 读审计日志（测试里指向临时目录）。
func readAudit(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(auditDir, auditFileName))
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	var recs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("审计日志行不是合法 JSON: %q", line)
		}
		recs = append(recs, rec)
	}
	return recs
}

// nftListWithPolicy 是 `nft -a list table inet iotapanel` 的典型输出：
// 一条面板加的放行规则（带 comment 与 counter），一条兜底 drop 策略（带 handle）。
const nftListWithPolicy = `table inet iotapanel {
	chain input {
		type filter hook input priority filter; policy accept;
		tcp dport 22 counter packets 5 bytes 300 accept comment "iota:aa11bb22cc33" # handle 5
		counter packets 0 bytes 0 drop comment "iota:policy-in" # handle 7
	}

	chain output {
		type filter hook output priority filter; policy accept;
	}
}
`

// nftListEmpty 是「表已建好但还没有规则」的输出。
const nftListEmpty = `table inet iotapanel {
	chain input {
		type filter hook input priority filter; policy accept;
	}

	chain output {
		type hook output priority filter; policy accept;
	}
}
`

// nftReady 把 fakeRunner 配成「nft 已装好、表也在、里面有一条放行 22 的规则」。
func nftReady(f *fakeRunner) {
	f.paths["nft"] = "/usr/sbin/nft"
	f.set("nft", []string{"list", "table", "inet", "iotapanel"}, nftListWithPolicy)
	f.set("nft", []string{"-a", "list", "table", "inet", "iotapanel"}, nftListWithPolicy)
}

// ufwReady 把 fakeRunner 配成「ufw 已启用，有一条放行 22、一条手工放行 8080」。
func ufwReady(f *fakeRunner) {
	f.paths["ufw"] = "/usr/sbin/ufw"
	f.set("ufw", []string{"status", "numbered"}, `Status: active

     To                         Action      From
     --                         ------      ----
[ 1] 22/tcp                     ALLOW IN    Anywhere
[ 2] 22/tcp (v6)                ALLOW IN    Anywhere (v6)
[ 3] 8080/tcp                   ALLOW IN    Anywhere
[ 4] 3306/tcp                   DENY IN     Anywhere
`)
	f.set("ufw", []string{"status", "verbose"}, `Status: active
Logging: on (low)
Default: deny (incoming), allow (outgoing), disabled (routed)
`)
}

// ---------- 纯函数 / 命令生成 ----------

// TestNormalizeRule 守「用户输入必须被规范化成干净字面量」：
// 端口、来源这些最后都要拼进 argv，脏字符混进去就是命令注入的入口。
func TestNormalizeRule(t *testing.T) {
	cases := []struct {
		name string
		in   Rule
		want string // 期望的错误片段；空 = 应该通过
	}{
		{"正常端口", Rule{Action: "allow", Proto: "tcp", Port: "22"}, ""},
		{"端口段用连字符", Rule{Action: "allow", Proto: "tcp", Port: "1000-2000"}, ""},
		{"来源网段", Rule{Action: "allow", Proto: "tcp", Port: "22", Source: "192.168.31.0/24"}, ""},
		{"单 IP 补成 /32", Rule{Action: "deny", Proto: "tcp", Port: "22", Source: "10.0.0.5"}, ""},
		{"动作非法", Rule{Action: "drop", Proto: "tcp", Port: "22"}, "动作"},
		{"协议非法", Rule{Action: "allow", Proto: "icmp", Port: "22"}, "协议"},
		{"端口越界", Rule{Action: "allow", Proto: "tcp", Port: "70000"}, "端口"},
		{"端口段反了", Rule{Action: "allow", Proto: "tcp", Port: "2000:1000"}, "端口段"},
		{"端口带命令", Rule{Action: "allow", Proto: "tcp", Port: "22; rm -rf /"}, "端口"},
		{"来源不是 IP", Rule{Action: "allow", Proto: "tcp", Port: "22", Source: "evil.example"}, "来源"},
		{"备注带引号", Rule{Action: "allow", Proto: "tcp", Port: "22", Comment: "a\"b"}, "备注"},
	}
	for _, c := range cases {
		_, err := normalizeRule(c.in)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s：不该报错，实际 %v", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：错误信息应包含 %q，实际 %v", c.name, c.want, err)
		}
	}

	r, err := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "1000-2000", Source: "10.0.0.5"})
	if err != nil {
		t.Fatalf("规范化失败: %v", err)
	}
	if r.Port != "1000:2000" {
		t.Errorf("端口段应规范成 1000:2000，实际 %q", r.Port)
	}
	if r.Source != "10.0.0.5/32" {
		t.Errorf("单个 IP 应补成 /32，实际 %q", r.Source)
	}
	if r.ID == "" {
		t.Error("规则应带稳定 ID")
	}
}

// TestRuleIDStable 守「同样的规则永远是同一个 ID」——托管清单靠它跨重启记住自己加过什么。
func TestRuleIDStable(t *testing.T) {
	a, _ := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "8443", Source: "192.168.31.0/24"})
	b, _ := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "8443", Source: "192.168.31.0/24", Comment: "备注不影响 ID"})
	c, _ := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "8444", Source: "192.168.31.0/24"})
	if a.ID != b.ID {
		t.Errorf("同样的规则 ID 应相同：%s vs %s", a.ID, b.ID)
	}
	if a.ID == c.ID {
		t.Error("端口不同的规则 ID 不该相同")
	}
}

// TestNFTParseListWithHandles 守「带 -a 的真实输出」——链声明行是 "chain input { # handle 1"。
//
// 2026-12-06 在 174 上实测到的坑：上面那份样例写的是 "chain input {"（没有 handle 注释），
// 于是「花括号后面还有内容」这个分支从来没被覆盖。真机上链名被解析成
// "input { # handle 1"，删除规则时拼出 "nft delete rule inet iotapanel
// 'input { # handle 1' handle 6"，直接语法错误——删规则功能整个不可用。
const nftListWithChainHandles = `table inet iotapanel {
	chain input { # handle 1
		type filter hook input priority filter; policy accept;
		tcp dport 19999 counter packets 0 bytes 0 accept comment "iota:04cf6e08f21c" # handle 3
	}

	chain output { # handle 2
		type filter hook output priority filter; policy accept;
	}
}
`
