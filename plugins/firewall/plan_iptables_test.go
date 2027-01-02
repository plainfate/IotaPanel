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
	"errors"
	"strings"
	"testing"
)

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
