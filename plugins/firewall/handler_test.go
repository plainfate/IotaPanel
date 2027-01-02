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
	"net/http"
	"strings"
	"testing"
)

// TestStatusReportsBackend 守「状态接口把后端、默认策略、规则数、SSH 保护一次讲清楚」。
func TestStatusReportsBackend(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	w, body := doJSON(t, s, "GET", "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("状态接口失败: %s", w.Body.String())
	}
	if body["supported"] != true {
		t.Error("应标记 supported=true")
	}
	if body["backend"] != backendNFT {
		t.Errorf("backend = %v", body["backend"])
	}
	if body["default_in"] != policyDrop {
		t.Errorf("默认入站策略应为 drop（链尾有兜底 drop 规则），实际 %v", body["default_in"])
	}
	if body["ssh_port_protected"] != true {
		t.Error("检测到 SSH 端口时应开启保护提示")
	}
	if body["rollback_window"].(float64) != 30 {
		t.Errorf("回滚窗口应为 30 秒，实际 %v", body["rollback_window"])
	}
}

// TestStatusDegraded 守降级：没有可用后端时明确说明，并只读展示端口占用。
func TestStatusDegraded(t *testing.T) {
	f := newFakeRunner()
	f.set("ss", []string{"-ltn"}, `State  Recv-Q Send-Q Local Address:Port Peer Address:Port
LISTEN 0      4096         0.0.0.0:22        0.0.0.0:*
LISTEN 0      511        127.0.0.1:8787      0.0.0.0:*
`)
	s := newTestServer(t, f, "")
	w, body := doJSON(t, s, "GET", "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("降级时也应返回 200 + 说明，实际 %d", w.Code)
	}
	if body["supported"] != false {
		t.Error("没有后端时应标记 supported=false")
	}
	if reason, _ := body["reason"].(string); !strings.Contains(reason, "未检测到") && !strings.Contains(reason, "只支持") {
		t.Errorf("应说明原因与下一步，实际 %q", reason)
	}
	ports, _ := body["listening_ports"].([]any)
	if len(ports) != 2 {
		t.Errorf("应只读展示 2 个监听端口，实际 %v", ports)
	}

	// 降级时所有写操作都必须拒绝，而不是「先点上再说」
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/apply", `{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"}}`},
		{"PUT", "/api/default-policy", `{"in":"drop","out":"accept","confirm":"yes","ssh_port":"22"}`},
		{"POST", "/api/persist", `{}`},
	} {
		w, _ := doJSON(t, s, c.method, c.path, c.body)
		if w.Code < 400 {
			t.Errorf("%s %s 在没有后端时应被拒绝，实际 %d", c.method, c.path, w.Code)
		}
	}
}

// TestRulesMarksManagedAndManual 守「面板加的 vs 系统里手工加的」区分。
func TestRulesMarksManagedAndManual(t *testing.T) {
	f := newFakeRunner()
	ufwReady(f)
	s := newTestServer(t, f, backendUFW)
	w, body := doJSON(t, s, "GET", "/api/rules", "")
	if w.Code != http.StatusOK {
		t.Fatalf("规则接口失败: %s", w.Body.String())
	}
	rules, _ := body["rules"].([]any)
	if len(rules) != 3 {
		t.Fatalf("应有 3 条规则，实际 %d", len(rules))
	}
	for _, x := range rules {
		r := x.(map[string]any)
		if _, has := r["human"]; !has {
			t.Error("每条规则都应带人话解释（human 字段）")
		}
	}
	managed := 0
	for _, x := range rules {
		if x.(map[string]any)["managed"] == true {
			managed++
		}
	}
	if managed != 0 {
		t.Errorf("清单里还没记过规则时，不该把 ufw 里已有的规则算成面板加的，实际 %d 条", managed)
	}
}

// TestPlanAddCommands 守「预览接口只返回命令、不执行任何写命令」。
func TestPlanAddCommands(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	f.reset()
	w, body := doJSON(t, s, "POST", "/api/plan", `{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("预览失败: %s", w.Body.String())
	}
	cmds, _ := body["commands"].([]any)
	if len(cmds) != 3 {
		t.Fatalf("有兜底规则时应预览出 3 条命令（摘兜底 / 加规则 / 补兜底），实际 %v", cmds)
	}
	if !strings.Contains(cmds[1].(string), "tcp dport 8080") {
		t.Errorf("预览命令应包含新规则，实际 %v", cmds)
	}
	// 关键：预览不能真的写
	if f.hasPrefix("nft", "add") || f.hasPrefix("nft", "delete") {
		t.Errorf("预览接口不该执行任何写命令，实际调用: %v", f.calls)
	}
}

// TestApplyAddAuditsAndRollsBackWindow 守 apply 的核心契约：
// 先快照 → 执行 → 返回 rollback_id/expires_in → 审计写 ok。
func TestApplyAddAuditsAndRollsBackWindow(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	w, body := doJSON(t, s, "POST", "/api/apply",
		`{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080","comment":"测试端口"},"backend":"nftables"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("应用失败: %s", w.Body.String())
	}
	if body["rollback_id"] == "" || body["rollback_id"] == nil {
		t.Error("应返回 rollback_id")
	}
	if body["expires_in"].(float64) != 30 {
		t.Errorf("expires_in 应为 30，实际 %v", body["expires_in"])
	}
	if !f.hasPrefix("nft", "add", "rule", "inet", "iotapanel", "input", "tcp", "dport", "8080") {
		t.Errorf("应真的执行了新增命令，实际调用: %v", f.calls)
	}

	// 快照必须落盘（崩溃后也能人工核对），并且记下了「应用前没有任何面板规则」
	snapFiles, err := globSnapshots()
	if err != nil || len(snapFiles) != 1 {
		t.Fatalf("应落盘一份快照，实际 %v（%v）", snapFiles, err)
	}

	recs := readAudit(t)
	if len(recs) != 1 {
		t.Fatalf("应有 1 条审计，实际 %d", len(recs))
	}
	rec := recs[0]
	for _, key := range []string{"ts", "plugin", "action", "level", "target", "result", "detail", "actor", "ip"} {
		if _, ok := rec[key]; !ok {
			t.Errorf("审计字段缺少 %q: %v", key, rec)
		}
	}
	if rec["plugin"] != pluginName {
		t.Errorf("plugin 字段不对: %v", rec["plugin"])
	}
	if rec["action"] != "rule.add" || rec["level"] != "write" || rec["result"] != "ok" {
		t.Errorf("审计内容不对: %v", rec)
	}
	if rec["ip"] != "192.168.31.26" {
		t.Errorf("应记录请求来源 IP，实际 %v", rec["ip"])
	}
}

// TestDeleteSSHProtectedNeedsForce 守「删掉放行 SSH 的规则会被拦，带 force 才放行」。
func TestDeleteSSHProtectedNeedsForce(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	_, listed := doJSON(t, s, "GET", "/api/rules", "")
	rules, _ := listed["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("前置条件：应读到 1 条规则，实际 %v", rules)
	}
	rule := rules[0].(map[string]any)
	payload := `{"op":"delete","rule":{"id":"` + rule["id"].(string) + `","action":"allow","proto":"tcp","port":"22"}}`

	// 1) 不带 force：先预览被拦（blocked + 说明），再提交被拒（400）
	w, body := doJSON(t, s, "POST", "/api/plan", payload)
	if w.Code != http.StatusOK || body["blocked"] != true {
		t.Fatalf("预览应被 SSH 保护拦住: %d %v", w.Code, body)
	}
	warns, _ := body["warnings"].([]any)
	if len(warns) == 0 || !strings.Contains(warns[0].(string), "SSH") {
		t.Errorf("应说明为什么被拦，实际 %v", body["warnings"])
	}
	w, body = doJSON(t, s, "POST", "/api/apply", payload)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("不带 force 的删除应被拒绝，实际 %d %v", w.Code, body)
	}
	if f.hasPrefix("nft", "delete", "rule") {
		t.Error("被拒绝的操作绝不能真的执行删除命令")
	}

	// 2) 带 force：允许执行
	w, body = doJSON(t, s, "POST", "/api/apply",
		strings.TrimSuffix(payload, "}")+`,"force":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("带 force 的删除应允许，实际 %d %v", w.Code, body)
	}
	if !f.hasPrefix("nft", "delete", "rule", "inet", "iotapanel", "input", "handle", "5") {
		t.Errorf("应执行按 handle 精确删除，实际调用: %v", f.calls)
	}
	recs := readAudit(t)
	if recs[len(recs)-1]["level"] != "destructive" {
		t.Errorf("删规则应记为 destructive 级别，实际 %v", recs[len(recs)-1]["level"])
	}
}

// TestApplyBackendMismatch409 守「后端在提交期间变了就 409，让用户刷新重看」。
func TestApplyBackendMismatch409(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	w, body := doJSON(t, s, "POST", "/api/apply",
		`{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"},"backend":"ufw"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("后端不一致应返回 409，实际 %d %v", w.Code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "刷新") {
		t.Errorf("应告诉用户下一步（刷新），实际 %q", msg)
	}
	if f.hasPrefix("nft", "add", "rule") {
		t.Error("后端不一致时不该执行任何命令")
	}
}

// TestDefaultPolicyValidation 守「缺一个要素就 400」。
func TestDefaultPolicyValidation(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	cases := []struct{ name, body string }{
		{"缺 confirm", `{"in":"drop","out":"accept","ssh_port":"22"}`},
		{"confirm 不是 yes", `{"in":"drop","out":"accept","confirm":"y","ssh_port":"22"}`},
		{"缺 ssh_port", `{"in":"drop","out":"accept","confirm":"yes"}`},
		{"ssh_port 不是数字", `{"in":"drop","out":"accept","confirm":"yes","ssh_port":"twenty-two"}`},
		{"ssh_port 与检测到的不一致", `{"in":"drop","out":"accept","confirm":"yes","ssh_port":"2222"}`},
		{"策略取值非法", `{"in":"maybe","out":"accept","confirm":"yes","ssh_port":"22"}`},
		{"进出都 drop", `{"in":"drop","out":"drop","confirm":"yes","ssh_port":"22"}`},
	}
	for _, c := range cases {
		w, body := doJSON(t, s, "PUT", "/api/default-policy", c.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s：应 400，实际 %d %v", c.name, w.Code, body)
			continue
		}
		if _, ok := body["error"].(string); !ok {
			t.Errorf("%s：应给出人话错误说明，实际 %v", c.name, body)
		}
	}

	// 全都给对：应真的下发 + 进入倒计时
	w, body := doJSON(t, s, "PUT", "/api/default-policy",
		`{"in":"accept","out":"accept","confirm":"yes","ssh_port":"22","backend":"nftables"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("正确的请求应成功，实际 %d %v", w.Code, body)
	}
	if body["rollback_id"] == nil || body["rollback_id"] == "" {
		t.Error("改默认策略也该进入 30 秒倒计时")
	}
	if !f.hasPrefix("nft", "delete", "rule", "inet", "iotapanel", "input", "handle", "7") {
		t.Errorf("应摘掉原来的兜底 drop 规则，实际调用: %v", f.calls)
	}
}

// TestPolicyPlanPreview 守「改默认策略也有命令预览」（只读，不执行）。
func TestPolicyPlanPreview(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	f.reset()
	w, body := doJSON(t, s, "POST", "/api/policy-plan", `{"in":"drop","out":"accept"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("预览失败: %s", w.Body.String())
	}
	cmds, _ := body["commands"].([]any)
	if len(cmds) != 2 {
		t.Fatalf("当前是 drop、目标也是 drop：应预览出「摘掉旧的兜底 + 补一条新的兜底」，实际 %v", cmds)
	}
	if !strings.Contains(cmds[0].(string), "handle 7") {
		t.Errorf("第一条应先摘掉现有的兜底规则，实际 %v", cmds)
	}
	if !strings.Contains(cmds[1].(string), "counter drop") {
		t.Errorf("第二条应补上兜底 drop，实际 %v", cmds)
	}
	if _, ok := body["human"].(string); !ok {
		t.Error("预览应带人话说明")
	}
	if f.hasPrefix("nft", "add") {
		t.Error("预览不该执行写命令")
	}
}

// TestPersist 守持久化：ufw 自带持久化（无命令 + 说明），nft 缺工具时给出下一步。
func TestPersist(t *testing.T) {
	ufwFake := newFakeRunner()
	ufwReady(ufwFake)
	ufwSrv := newTestServer(t, ufwFake, backendUFW)
	w, body := doJSON(t, ufwSrv, "POST", "/api/persist", `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("ufw 持久化应成功（无需命令），实际 %d %v", w.Code, body)
	}
	if msg, _ := body["message"].(string); !strings.Contains(msg, "ufw") {
		t.Errorf("应说明 ufw 已经持久化了，实际 %q", msg)
	}

	nftFake := newFakeRunner()
	nftReady(nftFake) // 没配 netfilter-persistent
	nftSrv := newTestServer(t, nftFake, backendNFT)
	w, body = doJSON(t, nftSrv, "POST", "/api/persist", `{}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("缺少 netfilter-persistent 时应 400 + 说明，实际 %d %v", w.Code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "netfilter-persistent") {
		t.Errorf("应告诉用户装什么，实际 %q", msg)
	}

	// 装上了就能存
	nftFake2 := newFakeRunner()
	nftReady(nftFake2)
	nftFake2.paths["netfilter-persistent"] = "/usr/sbin/netfilter-persistent"
	s2 := newTestServer(t, nftFake2, backendNFT)
	w, body = doJSON(t, s2, "POST", "/api/persist", `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("有 netfilter-persistent 时应成功，实际 %d %v", w.Code, body)
	}
	if !nftFake2.has("netfilter-persistent", "save") {
		t.Errorf("应执行 netfilter-persistent save，实际调用: %v", nftFake2.calls)
	}
}

// TestRulesShowsManualRulesFromUfw 守「面板也看得见系统里原有的 ufw 规则，但标成手工」。
func TestRulesShowsManualRulesFromUfw(t *testing.T) {
	f := newFakeRunner()
	ufwReady(f)
	s := newTestServer(t, f, backendUFW)
	// 先加一条面板规则，清单里就会记下它
	w, body := doJSON(t, s, "POST", "/api/apply",
		`{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"},"backend":"ufw"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("应用失败: %s", w.Body.String())
	}
	_, _ = doJSON(t, s, "POST", "/api/apply/"+body["rollback_id"].(string)+"/confirm", `{}`)

	// ufw 读回里已经有 8080 这条，其余仍是手工
	_, listed := doJSON(t, s, "GET", "/api/rules", "")
	rules, _ := listed["rules"].([]any)
	managed := 0
	for _, x := range rules {
		if x.(map[string]any)["managed"] == true {
			managed++
		}
	}
	if managed != 1 {
		t.Errorf("应只把面板加的那 1 条标成面板规则，实际 %d", managed)
	}
}
