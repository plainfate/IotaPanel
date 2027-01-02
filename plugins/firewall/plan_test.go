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

// TestNFTPlanAdd 逐条断言 nft 后端生成的命令参数。
func TestNFTPlanAdd(t *testing.T) {
	r, err := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	b := &nftBackend{run: newFakeRunner()}
	cmds, err := b.PlanAdd(r)
	if err != nil {
		t.Fatalf("PlanAdd 失败: %v", err)
	}
	want := []string{"add", "rule", "inet", "iotapanel", "input", "tcp", "dport", "8080",
		"counter", "accept", "comment", `"iota:` + r.ID + `"`}
	if len(cmds) != 1 {
		t.Fatalf("应只生成 1 条命令（没有兜底策略规则时），实际 %d: %v", len(cmds), cmds)
	}
	if cmds[0].Name != "nft" {
		t.Errorf("命令名应为 nft，实际 %q", cmds[0].Name)
	}
	if strings.Join(cmds[0].Args, " ") != strings.Join(want, " ") {
		t.Errorf("nft 命令参数不对\n实际: %v\n期望: %v", cmds[0].Args, want)
	}
}

// TestNFTPlanAddWithDenyAndSource 覆盖「拒绝 + 来源限制 + IPv6」这条分支。
func TestNFTPlanAddWithDenyAndSource(t *testing.T) {
	r, err := normalizeRule(Rule{Action: "deny", Proto: "tcp", Port: "3306", Source: "10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	b := &nftBackend{run: newFakeRunner()}
	cmds, err := b.PlanAdd(r)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"add", "rule", "inet", "iotapanel", "input", "ip", "saddr", "10.0.0.0/8",
		"tcp", "dport", "3306", "counter", "drop", "comment", `"iota:` + r.ID + `"`}
	if strings.Join(cmds[0].Args, " ") != strings.Join(want, " ") {
		t.Errorf("参数不对\n实际: %v\n期望: %v", cmds[0].Args, want)
	}

	v6, err := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "22", Source: "fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	cmds, err = b.PlanAdd(v6)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cmds[0].Args, " "), "ip6 saddr fd00::/8") {
		t.Errorf("IPv6 来源应使用 ip6 saddr，实际 %v", cmds[0].Args)
	}
}

// TestNFTPlanAddKeepsPolicyLast 守最容易踩的坑：兜底 drop 规则必须留在链尾，
// 否则新加的放行规则永远轮不到（「加了规则却没生效」的经典原因）。
func TestNFTPlanAddKeepsPolicyLast(t *testing.T) {
	r, _ := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "8443"})
	b := &nftBackend{run: newFakeRunner(), polIn: "7", polInAct: "drop"}
	cmds, err := b.PlanAdd(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 3 {
		t.Fatalf("有兜底规则时应生成 3 条命令（摘下来 / 加新规则 / 补回去），实际 %d: %v", len(cmds), cmds)
	}
	wantFirst := "delete rule inet iotapanel input handle 7"
	if got := strings.Join(cmds[0].Args, " "); got != wantFirst {
		t.Errorf("第一条应先摘掉兜底规则：实际 %q，期望 %q", got, wantFirst)
	}
	last := strings.Join(cmds[2].Args, " ")
	if !strings.Contains(last, "counter drop") || !strings.Contains(last, nftPolicyIn) {
		t.Errorf("最后一条应把兜底 drop 规则补回链尾，实际 %q", last)
	}
}

// TestNFTPlanDelete 守「按 handle 精确删一条」。
func TestNFTPlanDelete(t *testing.T) {
	b := &nftBackend{run: newFakeRunner()}
	cmds, err := b.PlanDelete(Rule{Handle: "12", Chain: "input", Managed: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"delete", "rule", "inet", "iotapanel", "input", "handle", "12"}
	if len(cmds) != 1 || strings.Join(cmds[0].Args, " ") != strings.Join(want, " ") {
		t.Fatalf("删除命令不对: %v", cmds)
	}
	if _, err := b.PlanDelete(Rule{ID: "x"}); !errors.Is(err, errNoHandle) {
		t.Errorf("没有句柄时应报错要求刷新，实际 %v", err)
	}
}

// TestNFTParseList 守「读回来的规则能被正确识别，尤其是自己加的 vs 手工的」。
func TestNFTParseList(t *testing.T) {
	rules, policies := parseNFTList(nftListWithPolicy)
	if len(rules) != 1 {
		t.Fatalf("应解析出 1 条普通规则，实际 %d: %v", len(rules), rules)
	}
	r := rules[0]
	if !r.Managed {
		t.Error("带 iota: 注释的规则应算面板加的")
	}
	if r.Proto != protoTCP || r.Port != "22" || r.Action != actionAllow {
		t.Errorf("解析结果不对: %+v", r)
	}
	if r.Handle != "5" {
		t.Errorf("handle 应解析为 5，实际 %q", r.Handle)
	}
	if !r.HasHits || r.Hits != 5 {
		t.Errorf("命中数应解析为 5，实际 %d（known=%v）", r.Hits, r.HasHits)
	}
	if len(policies) != 1 || policies[0].ID != nftPolicyIn || policies[0].Handle != "7" {
		t.Fatalf("兜底策略规则应被单独识别: %+v", policies)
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

func TestNFTParseListWithHandles(t *testing.T) {
	rules, policies := parseNFTList(nftListWithChainHandles)
	if len(policies) != 0 {
		t.Fatalf("这份输出里没有兜底策略，实际解析出 %d 条: %v", len(policies), policies)
	}
	if len(rules) != 1 {
		t.Fatalf("应解析出 1 条普通规则，实际 %d: %v", len(rules), rules)
	}
	r := rules[0]
	if r.Chain != nftChainIn {
		t.Fatalf("链名应解析为 %q，实际 %q（带 handle 的链声明行没被处理干净）", nftChainIn, r.Chain)
	}
	if r.Handle != "3" {
		t.Errorf("handle 应解析为 3，实际 %q", r.Handle)
	}

	// 真正要守的：解析出来的链名能拼出一条合法的删除命令
	b := &nftBackend{run: newFakeRunner()}
	cmds, err := b.PlanDelete(r)
	if err != nil {
		t.Fatal(err)
	}
	want := "delete rule inet iotapanel input handle 3"
	if len(cmds) != 1 || strings.Join(cmds[0].Args, " ") != want {
		t.Fatalf("删除命令不对\n实际: %v\n期望: %s", cmds, want)
	}
}

// TestNFTPlanDefaultPolicy 守「改默认策略 = 摘掉旧的兜底规则，按新策略决定要不要补一条」。
func TestNFTPlanDefaultPolicy(t *testing.T) {
	b := &nftBackend{run: newFakeRunner(), polIn: "7", polInAct: "drop"}
	cmds, _, err := b.PlanDefaultPolicy(policyAccept, policyAccept)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 1 || strings.Join(cmds[0].Args, " ") != "delete rule inet iotapanel input handle 7" {
		t.Fatalf("改成 accept 只需要摘掉兜底规则，实际 %v", cmds)
	}

	b2 := &nftBackend{run: newFakeRunner()}
	cmds, _, err = b2.PlanDefaultPolicy(policyDrop, policyAccept)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 1 {
		t.Fatalf("改成 drop 应只补一条兜底规则，实际 %v", cmds)
	}
	got := strings.Join(cmds[0].Args, " ")
	if !strings.Contains(got, "add rule inet iotapanel input") || !strings.Contains(got, "counter drop") {
		t.Errorf("兜底 drop 规则参数不对: %q", got)
	}

	if _, _, err := b2.PlanDefaultPolicy("nope", policyAccept); err == nil {
		t.Error("非法策略值应被拒绝")
	}
}

// TestNFTPlanRestore 守「恢复只动自己的表」。
func TestNFTPlanRestore(t *testing.T) {
	b := &nftBackend{run: newFakeRunner()}
	snap := snapshot{Backend: backendNFT, DefaultIn: policyDrop, DefaultOut: policyAccept}
	cmds, err := b.PlanRestore(snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 2 {
		t.Fatalf("应生成 flush + 兜底 drop 两条命令，实际 %v", cmds)
	}
	if got := strings.Join(cmds[0].Args, " "); got != "flush table inet iotapanel" {
		t.Errorf("第一条应是只 flush 自己的表，实际 %q", got)
	}
}

// TestIPTablesPlanAddDelete 逐条断言 iptables 后端的命令参数。
func TestIPTablesPlanAddDelete(t *testing.T) {
	r, err := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "22", Source: "192.168.31.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	b := &iptablesBackend{run: newFakeRunner()}
	cmds, err := b.PlanAdd(r)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-A", "IOTAPANEL", "-s", "192.168.31.0/24", "-p", "tcp", "-m", "tcp",
		"--dport", "22", "-m", "comment", "--comment", "iota:" + r.ID, "-j", "ACCEPT"}
	if len(cmds) != 1 {
		t.Fatalf("应只生成 1 条命令，实际 %v", cmds)
	}
	if cmds[0].Name != "iptables" {
		t.Errorf("命令名应为 iptables，实际 %q", cmds[0].Name)
	}
	if strings.Join(cmds[0].Args, " ") != strings.Join(want, " ") {
		t.Errorf("iptables 命令参数不对\n实际: %v\n期望: %v", cmds[0].Args, want)
	}

	// 删除按链内序号精确命中（-D 是「删第一条匹配的」，用序号才真的只删这一条）
	dels, err := b.PlanDelete(Rule{RuleNum: 3, Chain: iptChainIn})
	if err != nil {
		t.Fatal(err)
	}
	if len(dels) != 1 || strings.Join(dels[0].Args, " ") != "-D IOTAPANEL 3" {
		t.Fatalf("删除命令不对: %v", dels)
	}
	if _, err := b.PlanDelete(Rule{}); !errors.Is(err, errNoHandle) {
		t.Errorf("没有序号时应报错要求刷新，实际 %v", err)
	}

	// 任意协议 + 端口：iptables 表达不了，必须明确报错而不是偷偷拆两条
	if _, err := normalizeRule(Rule{Action: "allow", Proto: "any", Port: "53"}); err != nil {
		t.Fatalf("规范化不该失败: %v", err)
	}
	anyProto, _ := normalizeRule(Rule{Action: "allow", Proto: "any", Port: "53"})
	if _, err := b.PlanAdd(anyProto); err == nil {
		t.Error("iptables 后端对「任意协议 + 端口」应明确报错")
	}
}

// TestIPTablesParseList 守「读回 iptables -S 的输出」。
func TestIPTablesParseList(t *testing.T) {
	out := `-N IOTAPANEL
-A IOTAPANEL -s 192.168.31.0/24 -p tcp -m tcp --dport 22 -m comment --comment iota:aa11bb22cc33 -j ACCEPT
-A IOTAPANEL -m comment --comment iota:policy-in -j DROP
`
	rules, pol := parseIptablesList(out, iptChainIn)
	if len(rules) != 1 {
		t.Fatalf("应解析出 1 条普通规则，实际 %d: %v", len(rules), rules)
	}
	if rules[0].RuleNum != 1 || rules[0].Port != "22" || rules[0].Source != "192.168.31.0/24" {
		t.Errorf("解析结果不对: %+v", rules[0])
	}
	if !rules[0].Managed || rules[0].ID != "aa11bb22cc33" {
		t.Errorf("面板规则识别不对: %+v", rules[0])
	}
	if pol.num != 2 || pol.action != "DROP" {
		t.Errorf("兜底策略应识别为第 2 条 DROP，实际 %+v", pol)
	}
}

// TestIPTablesBrokenChainTreatedAsEmpty 守「iptables 读不出自己的链」时不要整个插件瘫掉。
//
// 2026-12-06 在 174 上查清的真实形态：那台机器同时挂着 iptables-legacy 与 nft 两套表，
// 于是 `iptables -S <任何它找不到的链>` 回的不是 "No chain/target/match by that name"，
// 而是 "chain `X' in table `filter' is incompatible, use 'nft' tool."（随便编个链名也一样）。
// 旧实现只认 "no chain"，于是把「没找到」当成致命故障，连只读的规则列表都打不开。
func TestIPTablesBrokenChainTreatedAsEmpty(t *testing.T) {
	brokenChain := func(chain string) string {
		return "iptables v1.8.9 (nf_tables): chain `" + chain + "' in table `filter' is incompatible, use 'nft' tool.\n"
	}
	boom := errors.New("exit status 1")

	f := newFakeRunner()
	for _, ch := range []string{iptChainIn, iptChainOut} {
		f.setErr("iptables", []string{"-S", ch}, brokenChain(ch), boom)
	}
	b := &iptablesBackend{run: f}
	rules, err := b.List(context.Background())
	if err != nil {
		t.Fatalf("读不出链时不该报错（应当作空链处理），实际: %v", err)
	}
	if len(rules) != 0 {
		t.Fatalf("应被当作空链（0 条规则），实际 %d 条: %v", len(rules), rules)
	}

	// PlanEnsure 只该 -N：实测对不存在的链先 -F 也会回同样的 incompatible，
	// 多这一步会把一次正常的首次使用直接变成失败。
	f2 := newFakeRunner()
	for _, ch := range []string{iptChainIn, iptChainOut} {
		f2.setErr("iptables", []string{"-S", ch}, brokenChain(ch), boom)
	}
	b2 := &iptablesBackend{run: f2}
	cmds, err := b2.PlanEnsure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range cmds {
		got = append(got, c.Name+" "+strings.Join(c.Args, " "))
	}
	want := []string{"iptables -N IOTAPANEL", "iptables -N IOTAPANEL_OUT"}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("首次使用的建链命令不对\n实际: %v\n期望: %v", got, want)
	}
}

// TestUFWPlan 逐条断言 ufw 后端的命令参数。
func TestUFWPlan(t *testing.T) {
	b := &ufwBackend{run: newFakeRunner()}
	cases := []struct {
		name string
		rule Rule
		want []string
	}{
		{"只放行端口", Rule{Action: "allow", Proto: "tcp", Port: "22"}, []string{"allow", "22/tcp"}},
		{"任意协议端口", Rule{Action: "allow", Proto: "any", Port: "53"}, []string{"allow", "53"}},
		{"端口段", Rule{Action: "deny", Proto: "tcp", Port: "1000:2000"}, []string{"deny", "1000:2000/tcp"}},
		{"来源+端口", Rule{Action: "allow", Proto: "tcp", Port: "22", Source: "192.168.31.0/24"},
			[]string{"allow", "from", "192.168.31.0/24", "to", "any", "port", "22", "proto", "tcp"}},
		{"只按来源", Rule{Action: "deny", Proto: "any", Source: "10.1.2.3/32"},
			[]string{"deny", "from", "10.1.2.3/32"}},
	}
	for _, c := range cases {
		r, err := normalizeRule(c.rule)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		cmds, err := b.PlanAdd(r)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(cmds) != 1 || strings.Join(cmds[0].Args, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s：参数不对\n实际: %v\n期望: %v", c.name, cmds, c.want)
		}
		dels, err := b.PlanDelete(r)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		wantDel := append([]string{"delete"}, c.want...)
		if strings.Join(dels[0].Args, " ") != strings.Join(wantDel, " ") {
			t.Errorf("%s：删除参数不对\n实际: %v\n期望: %v", c.name, dels, wantDel)
		}
	}

	// ufw 表达不了的形态要明确报错，不能悄悄生成一条「看起来对」的命令
	if _, err := b.PlanAdd(Rule{Action: "allow", Proto: "any"}); err == nil {
		t.Error("ufw 的全局放行应被拒绝")
	}
	if _, err := b.PlanAdd(Rule{Action: "allow", Proto: "tcp"}); err == nil {
		t.Error("ufw 的「只按协议」应被拒绝")
	}
}

// TestUFWParseStatusAndDefaults 守 ufw 的读回（含 (v6) 去重与默认策略解析）。
func TestUFWParseStatusAndDefaults(t *testing.T) {
	f := newFakeRunner()
	ufwReady(f)
	b := &ufwBackend{run: f}
	ctx := context.Background()
	rules, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 3 {
		t.Fatalf("v6 行应被跳过、共 3 条规则，实际 %d: %v", len(rules), rules)
	}
	if rules[0].Port != "22" || rules[0].Proto != protoTCP || rules[0].Action != actionAllow {
		t.Errorf("第一条解析不对: %+v", rules[0])
	}
	if rules[2].Action != actionDeny || rules[2].Port != "3306" {
		t.Errorf("拒绝规则解析不对: %+v", rules[2])
	}
	in, out, err := b.DefaultPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if in != policyDrop || out != policyAccept {
		t.Errorf("默认策略解析不对: in=%s out=%s", in, out)
	}
}

// TestFirewalldPlan 逐条断言 firewalld 的 rich rule 参数（整条规则必须是一个 argv 元素）。
func TestFirewalldPlan(t *testing.T) {
	b := &firewalldBackend{run: newFakeRunner()}
	r, err := normalizeRule(Rule{Action: "allow", Proto: "tcp", Port: "8443", Source: "192.168.31.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	cmds, err := b.PlanAdd(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `--add-rich-rule=rule family="ipv4" source address="192.168.31.0/24" port port="8443" protocol="tcp" accept`
	if len(cmds) != 1 || cmds[0].Args[0] != want {
		t.Fatalf("rich rule 参数不对\n实际: %v\n期望: %s", cmds, want)
	}
	dels, err := b.PlanDelete(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dels[0].Args[0], "--remove-rich-rule=") {
		t.Errorf("删除命令不对: %v", dels)
	}

	anyProto, _ := normalizeRule(Rule{Action: "allow", Proto: "any", Port: "53"})
	if _, err := b.PlanAdd(anyProto); !errors.Is(err, errFWProtoAny) {
		t.Errorf("firewalld 对「任意协议 + 端口」应明确报错，实际 %v", err)
	}
}
