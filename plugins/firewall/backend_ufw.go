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

// ufw 后端：直接用 ufw 自己的命令。ufw 已经在管理 iptables/nft 规则集，
// 我们绝不绕过它去写底层规则（那会和 ufw 的状态互相打架）。
const ufwBin = "ufw"

type ufwBackend struct{ run runner }

func (b *ufwBackend) Name() string  { return backendUFW }
func (b *ufwBackend) Label() string { return "ufw（用 ufw 自己的命令管理）" }

// PlanEnsure：ufw 没有「表/链」的概念，无需准备。
func (b *ufwBackend) PlanEnsure(context.Context) ([]Command, error) { return nil, nil }

func (b *ufwBackend) List(ctx context.Context) ([]Rule, error) {
	out, err := b.run.Run(ctx, ufwBin, "status", "numbered")
	if err != nil {
		return nil, fmt.Errorf("读取 ufw 规则失败：%s", clip(strings.TrimSpace(out+" "+err.Error()), 300))
	}
	return parseUFWStatus(out), nil
}

func (b *ufwBackend) DefaultPolicy(ctx context.Context) (string, string, error) {
	out, err := b.run.Run(ctx, ufwBin, "status", "verbose")
	if err != nil {
		return "", "", fmt.Errorf("读取 ufw 默认策略失败：%s", clip(strings.TrimSpace(out+" "+err.Error()), 300))
	}
	return parseUFWDefaults(out)
}

func (b *ufwBackend) PlanAdd(r Rule) ([]Command, error) {
	args, err := ufwRuleArgs(r)
	if err != nil {
		return nil, err
	}
	return []Command{{Name: ufwBin, Args: args}}, nil
}

func (b *ufwBackend) PlanDelete(r Rule) ([]Command, error) {
	args, err := ufwRuleArgs(r)
	if err != nil {
		return nil, err
	}
	// ufw 的删除是「按规则内容删」：这里传和添加时一模一样的参数，
	// 真正删掉的就是同一条规则；删完再让界面刷新一遍，用户可以自己核对。
	return []Command{{Name: ufwBin, Args: append([]string{"delete"}, args...)}}, nil
}

func (b *ufwBackend) PlanDefaultPolicy(in, out string) ([]Command, []string, error) {
	if !validPolicy(in) || !validPolicy(out) {
		return nil, nil, errPolicyValue
	}
	cmds := []Command{
		{Name: ufwBin, Args: []string{"default", ufwPolicyArg(in), "incoming"}},
		{Name: ufwBin, Args: []string{"default", ufwPolicyArg(out), "outgoing"}},
	}
	var warnings []string
	if in == policyDrop {
		warnings = append(warnings, "把入站默认改成「拒绝」后，只有明确放行的端口才能连进来——包括你现在用的 SSH 端口。"+
			"应用后 30 秒内不点「保持生效」就会自动恢复。")
	}
	return cmds, warnings, nil
}

func (b *ufwBackend) PlanRestore(snap snapshot, current []Rule) ([]Command, error) {
	var cmds []Command
	// 先删「应用之后多出来的」，再补「应用之后少掉的」；顺序不能反，
	// 否则补回来的规则可能立刻又被删一次。
	for _, r := range current {
		if _, ok := lookup(snap.Rules, r); ok {
			continue
		}
		if args, err := ufwRuleArgs(r); err == nil {
			cmds = append(cmds, Command{Name: ufwBin, Args: append([]string{"delete"}, args...)})
		}
	}
	for _, r := range snap.Rules {
		if _, ok := lookup(current, r); ok {
			continue
		}
		if args, err := ufwRuleArgs(r); err == nil {
			cmds = append(cmds, Command{Name: ufwBin, Args: args})
		}
	}
	cmds = append(cmds,
		Command{Name: ufwBin, Args: []string{"default", ufwPolicyArg(snap.DefaultIn), "incoming"}},
		Command{Name: ufwBin, Args: []string{"default", ufwPolicyArg(snap.DefaultOut), "outgoing"}},
	)
	return cmds, nil
}

func (b *ufwBackend) PlanPersist(context.Context) ([]Command, error) {
	// ufw 每次改动都会立刻写进 /etc/ufw 下的规则文件，没有额外的「保存」动作。
	return nil, nil
}

func (b *ufwBackend) PersistHint() string {
	return "ufw 的每次改动都会立刻写进 /etc/ufw，已经持久化了，不需要额外保存。"
}

func ufwPolicyArg(p string) string {
	if p == policyDrop {
		return "deny"
	}
	return "allow"
}

// ufwRuleArgs 生成一条 ufw 规则的参数（添加与删除共用，保证删的是同一条）。
func ufwRuleArgs(r Rule) ([]string, error) {
	verb := "allow"
	if r.Action == actionDeny {
		verb = "deny"
	}
	rangePort := strings.Contains(r.Port, ":")

	switch {
	case r.Port == "" && r.Source == "":
		return nil, errors.New("ufw 必须填端口或来源：它按「端口 / 来源」放行或拒绝，没有「一条规则管全部协议」的写法")
	case r.Port == "":
		// ufw 的「只按来源」规则不区分协议；要限制协议就得连端口一起写。
		if r.Proto != protoAny {
			return nil, errors.New("ufw 的「只按来源」规则不分协议：请把协议选成 any，或同时填上端口")
		}
		return []string{verb, "from", r.Source}, nil
	case r.Source == "":
		if rangePort && r.Proto == protoAny {
			return nil, errors.New("ufw 的端口段规则要指定协议（tcp 或 udp）")
		}
		spec := r.Port
		if r.Proto != protoAny {
			spec += "/" + r.Proto
		}
		return []string{verb, spec}, nil
	default:
		if rangePort && r.Proto == protoAny {
			return nil, errors.New("ufw 的端口段规则要指定协议（tcp 或 udp）")
		}
		args := []string{verb, "from", r.Source, "to", "any", "port", r.Port}
		if r.Proto != protoAny {
			args = append(args, "proto", r.Proto)
		}
		return args, nil
	}
}

var (
	// 例：[ 2] 22/tcp                     ALLOW IN    Anywhere
	reUFWRow     = regexp.MustCompile(`^\[\s*([0-9]+)\]\s+(.+?)\s{2,}(ALLOW|DENY|REJECT|LIMIT)\s+(IN|OUT|FWD)\s+(.+)$`)
	reUFWDefault = regexp.MustCompile(`Default:\s*([a-z]+)\s*\(incoming\),\s*([a-z]+)\s*\(outgoing\)`)
)

// parseUFWStatus 解析 `ufw status numbered`。
//
// 跳过 (v6) 行：ufw 给每条 v4 规则自动配一条 v6 规则，两条都展示只会让列表翻倍、
// 让用户以为同一条规则加了两遍（删除时 ufw 也是一次删掉 v4+v6）。
func parseUFWStatus(out string) []Rule {
	var rules []Rule
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.Contains(t, "(v6)") {
			continue
		}
		m := reUFWRow.FindStringSubmatch(t)
		if m == nil || m[4] == "FWD" {
			continue
		}
		r := Rule{Raw: t}
		switch m[3] {
		case "ALLOW":
			r.Action = actionAllow
		case "DENY", "REJECT":
			r.Action = actionDeny
		default:
			continue // LIMIT 之类不是我们表达得出的规则形态，不展示（也就不会被误删）
		}
		r.Proto, r.Port = parseUFWTo(m[2])
		r.Source = parseUFWFrom(m[5])
		if r.Port == "" && r.Source == "" {
			// 应用配置（例如 OpenSSH）这类行我们看不懂，宁可不展示，也不做任何推断
			continue
		}
		r.ID = ruleID(r)
		rules = append(rules, r)
	}
	return rules
}

// parseUFWTo 把 "22/tcp"、"1000:2000/udp"、"8080"、"Anywhere" 拆成协议 + 端口。
func parseUFWTo(s string) (string, string) {
	s = strings.TrimSpace(s)
	port, proto, found := strings.Cut(s, "/")
	if found {
		switch proto {
		case protoTCP, protoUDP:
			return proto, strings.TrimSpace(port)
		default:
			return protoAny, strings.TrimSpace(port)
		}
	}
	if portNumberRe.MatchString(s) || portRangeRe.MatchString(s) {
		return protoAny, s
	}
	return protoAny, ""
}

// parseUFWFrom 从 "Anywhere"、"192.168.31.0/24"、"10.0.0.0/8 on eth0" 里取来源。
func parseUFWFrom(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, " on "); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if s == "" || strings.EqualFold(s, "Anywhere") {
		return ""
	}
	normalized, err := normalizeSource(s)
	if err != nil {
		return "" // 认不出来的来源（应用名、接口名）一律当「任意」，不猜
	}
	return normalized
}

func parseUFWDefaults(out string) (string, string, error) {
	m := reUFWDefault.FindStringSubmatch(out)
	if m == nil {
		return "", "", errors.New("读不懂 ufw status verbose 的输出，无法判断当前默认策略（请确认 ufw 已安装且以 root 运行面板）")
	}
	return ufwPolicyWord(m[1]), ufwPolicyWord(m[2]), nil
}

func ufwPolicyWord(s string) string {
	switch strings.ToLower(s) {
	case "deny", "reject", "drop":
		return policyDrop
	}
	return policyAccept
}
