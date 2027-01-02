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
	"strings"
	"testing"
)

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
