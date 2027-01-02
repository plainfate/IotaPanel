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
	"errors"
	"strings"
	"testing"
)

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
