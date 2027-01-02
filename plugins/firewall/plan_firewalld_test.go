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
