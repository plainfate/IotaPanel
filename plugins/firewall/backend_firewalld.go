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
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// firewalld 后端：一律用 rich rule 表达。rich rule 的字符串是一整条规则，
// 增删都靠它自己，不需要「记住序号」这种脆弱做法。
const fwcBin = "firewall-cmd"

type firewalldBackend struct{ run runner }

func (b *firewalldBackend) Name() string  { return backendFirewalld }
func (b *firewalldBackend) Label() string { return "firewalld（用 firewall-cmd 管理）" }

func (b *firewalldBackend) PlanEnsure(context.Context) ([]Command, error) { return nil, nil }

func (b *firewalldBackend) List(ctx context.Context) ([]Rule, error) {
	out, err := b.run.Run(ctx, fwcBin, "--list-rich-rules")
	if err != nil {
		return nil, fmt.Errorf("读取 firewalld 规则失败：%s", clip(strings.TrimSpace(out+" "+err.Error()), 300))
	}
	return parseFirewalldRules(out), nil
}

func (b *firewalldBackend) DefaultPolicy(ctx context.Context) (string, string, error) {
	out, err := b.run.Run(ctx, fwcBin, "--list-all")
	if err != nil {
		return "", "", fmt.Errorf("读取 firewalld 区域信息失败：%s", clip(strings.TrimSpace(out+" "+err.Error()), 300))
	}
	// firewalld 只按区域管入站；出站默认放行，没有对应的「默认策略」开关。
	return fwTargetPolicy(out), policyAccept, nil
}

func (b *firewalldBackend) PlanAdd(r Rule) ([]Command, error) {
	rule, err := fwRichRule(r)
	if err != nil {
		return nil, err
	}
	return []Command{{Name: fwcBin, Args: []string{"--add-rich-rule=" + rule}}}, nil
}

func (b *firewalldBackend) PlanDelete(r Rule) ([]Command, error) {
	rule, err := fwRichRule(r)
	if err != nil {
		return nil, err
	}
	return []Command{{Name: fwcBin, Args: []string{"--remove-rich-rule=" + rule}}}, nil
}

func (b *firewalldBackend) PlanDefaultPolicy(in, out string) ([]Command, []string, error) {
	if !validPolicy(in) || !validPolicy(out) {
		return nil, nil, errPolicyValue
	}
	warnings := []string{
		"firewalld 的默认策略是按「区域（zone）」生效的，只影响入站；出站它本身不拦，out 的取值不会下发。",
	}
	if in == policyDrop {
		warnings = append(warnings, "把入站默认改成「拒绝」后，只有明确放行的端口能连进来——包括 SSH。应用后 30 秒内不确认会自动恢复。")
	}
	target := "default"
	if in == policyDrop {
		target = "DROP"
	}
	return []Command{
		{Name: fwcBin, Args: []string{"--set-target=" + target}},
	}, warnings, nil
}

func (b *firewalldBackend) PlanRestore(snap snapshot, current []Rule) ([]Command, error) {
	var cmds []Command
	for _, r := range current {
		if _, ok := lookup(snap.Rules, r); ok {
			continue
		}
		if rule, err := fwRichRule(r); err == nil {
			cmds = append(cmds, Command{Name: fwcBin, Args: []string{"--remove-rich-rule=" + rule}})
		}
	}
	for _, r := range snap.Rules {
		if _, ok := lookup(current, r); ok {
			continue
		}
		if rule, err := fwRichRule(r); err == nil {
			cmds = append(cmds, Command{Name: fwcBin, Args: []string{"--add-rich-rule=" + rule}})
		}
	}
	target := "default"
	if snap.DefaultIn == policyDrop {
		target = "DROP"
	}
	cmds = append(cmds, Command{Name: fwcBin, Args: []string{"--set-target=" + target}})
	return cmds, nil
}

func (b *firewalldBackend) PlanPersist(context.Context) ([]Command, error) {
	// --runtime-to-permanent 把当前运行时配置整体写成永久配置。
	return []Command{{Name: fwcBin, Args: []string{"--runtime-to-permanent"}}}, nil
}

func (b *firewalldBackend) PersistHint() string {
	return "firewalld 的运行时规则在重启后丢失，需要 --runtime-to-permanent 写进永久配置。"
}

var errFWProtoAny = errors.New("firewalld 的端口规则必须指定协议（tcp 或 udp）：请别选「任何协议」")

// fwRichRule 生成 rich rule 字符串。
//
// 整条规则作为一个 argv 元素传给 firewall-cmd（不经过 shell），
// 里面的引号是 firewalld 语法本身要求的，不是 shell 的转义。
func fwRichRule(r Rule) (string, error) {
	family := "ipv4"
	if r.isIPv6() {
		family = "ipv6"
	}
	parts := []string{"rule", fmt.Sprintf("family=%q", family)}
	if r.Source != "" {
		parts = append(parts, fmt.Sprintf("source address=%q", r.Source))
	}
	if r.Port != "" {
		if r.Proto == protoAny {
			return "", errFWProtoAny
		}
		parts = append(parts, fmt.Sprintf("port port=%q protocol=%q", r.portRange("-"), r.Proto))
	}
	if r.Action == actionDeny {
		parts = append(parts, "reject")
	} else {
		parts = append(parts, "accept")
	}
	return strings.Join(parts, " "), nil
}

var (
	reFwFamily = regexp.MustCompile(`family="(ipv4|ipv6)"`)
	reFwSource = regexp.MustCompile(`source (?:not )?address="([^"]+)"`)
	reFwPort   = regexp.MustCompile(`port port="([0-9-]+)"`)
	reFwProto  = regexp.MustCompile(`protocol="(tcp|udp)"`)
	reFwAction = regexp.MustCompile(`\b(accept|reject|drop)$`)
	reFwTarget = regexp.MustCompile(`(?m)^\s*target:\s*(\S+)\s*$`)
)

// parseFirewalldRules 解析 `firewall-cmd --list-rich-rules`。
// 只认得出「端口 / 来源 + accept|reject|drop」这一种形态：别的 rich rule
// （转发、限速、富日志）我们既不展示也不删，避免误解成面板的规则。
func parseFirewalldRules(out string) []Rule {
	var rules []Rule
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		am := reFwAction.FindStringSubmatch(t)
		if am == nil {
			continue
		}
		r := Rule{Raw: t, Proto: protoAny}
		switch am[1] {
		case "accept":
			r.Action = actionAllow
		default:
			r.Action = actionDeny
		}
		if m := reFwSource.FindStringSubmatch(t); m != nil {
			r.Source = m[1]
		}
		if m := reFwPort.FindStringSubmatch(t); m != nil {
			r.Port = strings.ReplaceAll(m[1], "-", ":")
		}
		if m := reFwProto.FindStringSubmatch(t); m != nil {
			r.Proto = m[1]
		}
		if r.Port == "" && r.Source == "" {
			continue // 全局类规则（例如整段放行）不是面板表达的形态，跳过
		}
		r.ID = ruleID(r)
		rules = append(rules, r)
	}
	return rules
}

func fwTargetPolicy(listAll string) string {
	m := reFwTarget.FindStringSubmatch(listAll)
	if m == nil {
		return policyAccept
	}
	switch strings.ToUpper(m[1]) {
	case "DROP", "REJECT":
		return policyDrop
	}
	return policyAccept
}
