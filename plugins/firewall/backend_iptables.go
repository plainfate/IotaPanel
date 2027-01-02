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
	"strconv"
	"strings"
)

// iptables 后端：只用两条自己的链，各自在 INPUT / OUTPUT 头部挂一次。
//
// 为什么用自定义链而不是直接往 INPUT 里塞规则：INPUT 里是用户（或别的工具）的规则，
// 我们一旦往里面加/删，就没法保证「删掉面板的规则 = 系统回到原样」。
// 自定义链是我们的独立抽屉：跳转只挂一次，抽屉里只放自己的东西。
const (
	iptBin      = "iptables"
	iptChainIn  = "IOTAPANEL"
	iptChainOut = "IOTAPANEL_OUT"

	iptPolicyIn  = "iota:policy-in"
	iptPolicyOut = "iota:policy-out"
)

type iptablesBackend struct {
	run runner

	// 兜底「默认策略」规则在链里的序号（1 起）与动作，来自最近一次 List。
	polInNum, polOutNum int
	polInAct, polOutAct string
}

func (b *iptablesBackend) Name() string { return backendIPTables }
func (b *iptablesBackend) Label() string {
	return "iptables（独立链 " + iptChainIn + " / " + iptChainOut + "）"
}

func iptCmd(args ...string) Command { return Command{Name: iptBin, Args: args} }

// iptChainUnreadable 判断「这条链在 iptables-nft 视角里读不出来」。
//
// 2026-12-06 在 174 上查清的真实形态：那台机器同时挂着 iptables-legacy 与 nft 两套表，
// 于是 `iptables -S <任何它找不到的链>` 并不回 "No chain/target/match by that name"，
// 而是回 "chain `X' in table `filter' is incompatible, use 'nft' tool."。
// 实测：随便编一个 NOSUCHCHAIN123 也是这句话；而真正存在的链（如 -N 刚建的）能正常读出来。
//
// 所以这句话的含义是「这条链不归 iptables-nft 管，或者压根不存在」，不是致命故障：
// 当作空链即可，PlanEnsure 的 -N 会把它建出来（实测 -N 在这台机器上能成功）。
func iptChainUnreadable(low string) bool {
	return strings.Contains(low, "incompatible")
}

// iptRuleCmd 拼一条「-A/-D <链> <规则参数…>」的命令。
func iptRuleCmd(op, chain string, args ...string) Command {
	return Command{Name: iptBin, Args: append([]string{op, chain}, args...)}
}

func (b *iptablesBackend) PlanEnsure(ctx context.Context) ([]Command, error) {
	var cmds []Command
	for _, ch := range []struct{ name, parent string }{
		{iptChainIn, "INPUT"},
		{iptChainOut, "OUTPUT"},
	} {
		if _, err := b.run.Run(ctx, iptBin, "-S", ch.name); err != nil {
			// 无论是「链不存在」还是「链读不出来」，处理都一样：建一条。
			// 这里不能顺手加 -F/-X：实测 174 上对不存在的链执行 -F 也会回同样的
			// incompatible 错误，反而把一次正常的首次使用变成失败。
			cmds = append(cmds, iptCmd("-N", ch.name))
		}
		// -C 只是「这条跳转在不在」的只读检查；跳转重复挂两次会让每条规则被执行两遍（命中计数也会翻倍）。
		if _, err := b.run.Run(ctx, iptBin, "-C", ch.parent, "-j", ch.name); err != nil {
			cmds = append(cmds, iptCmd("-I", ch.parent, "1", "-j", ch.name))
		}
	}
	return cmds, nil
}

func (b *iptablesBackend) refresh(ctx context.Context) ([]Rule, error) {
	var rules []Rule
	b.polInNum, b.polOutNum, b.polInAct, b.polOutAct = 0, 0, "", ""
	for _, ch := range []string{iptChainIn, iptChainOut} {
		out, err := b.run.Run(ctx, iptBin, "-S", ch)
		if err != nil {
			low := strings.ToLower(out + " " + err.Error())
			// 链还不存在（第一次用）不是错误：当作空链处理。
			if strings.Contains(low, "no chain") {
				continue
			}
			// 链存在但解析不了（见 iptChainUnreadable）：同样当作空链。
			// 否则一条残链就能让整个插件连只读的规则列表都打不开。
			if iptChainUnreadable(low) {
				continue
			}
			return nil, fmt.Errorf("读取 iptables 链 %s 失败：%s", ch, clip(strings.TrimSpace(out+" "+err.Error()), 300))
		}
		parsed, pol := parseIptablesList(out, ch)
		rules = append(rules, parsed...)
		if pol.num > 0 {
			if ch == iptChainIn {
				b.polInNum, b.polInAct = pol.num, pol.action
			} else {
				b.polOutNum, b.polOutAct = pol.num, pol.action
			}
		}
	}
	return rules, nil
}

func (b *iptablesBackend) List(ctx context.Context) ([]Rule, error) { return b.refresh(ctx) }

func (b *iptablesBackend) DefaultPolicy(ctx context.Context) (string, string, error) {
	if _, err := b.refresh(ctx); err != nil {
		return "", "", err
	}
	in, out := policyAccept, policyAccept
	if b.polInAct == "DROP" || b.polInAct == "REJECT" {
		in = policyDrop
	}
	if b.polOutAct == "DROP" || b.polOutAct == "REJECT" {
		out = policyDrop
	}
	return in, out, nil
}

func (b *iptablesBackend) PlanAdd(r Rule) ([]Command, error) {
	args, err := iptablesRuleArgs(r)
	if err != nil {
		return nil, err
	}
	var cmds []Command
	if b.polInNum > 0 {
		// 兜底规则必须排在链尾：先摘下来，追加新规则，再补回去。
		// 少了这一步，「加一条放行」会被前面的 DROP 直接吃掉，用户只会看到「怎么还是连不上」。
		cmds = append(cmds, iptCmd("-D", iptChainIn, strconv.Itoa(b.polInNum)))
	}
	cmds = append(cmds, iptRuleCmd("-A", iptChainIn, args...))
	if b.polInNum > 0 {
		cmds = append(cmds, iptRuleCmd("-A", iptChainIn, policyRuleArgs(iptPolicyIn, b.polInAct)...))
	}
	return cmds, nil
}

func (b *iptablesBackend) PlanDelete(r Rule) ([]Command, error) {
	if r.RuleNum <= 0 {
		return nil, errNoHandle
	}
	chain := r.Chain
	if chain == "" {
		chain = iptChainIn
	}
	// 按序号删：iptables 的 -D 是「删第一条匹配的」，用序号才真的是「删这一条」。
	return []Command{iptCmd("-D", chain, strconv.Itoa(r.RuleNum))}, nil
}

func (b *iptablesBackend) PlanDefaultPolicy(in, out string) ([]Command, []string, error) {
	if !validPolicy(in) || !validPolicy(out) {
		return nil, nil, errPolicyValue
	}
	var cmds []Command
	if b.polInNum > 0 {
		cmds = append(cmds, iptCmd("-D", iptChainIn, strconv.Itoa(b.polInNum)))
	}
	if in == policyDrop {
		cmds = append(cmds, iptRuleCmd("-A", iptChainIn, policyRuleArgs(iptPolicyIn, "DROP")...))
	}
	if b.polOutNum > 0 {
		cmds = append(cmds, iptCmd("-D", iptChainOut, strconv.Itoa(b.polOutNum)))
	}
	if out == policyDrop {
		cmds = append(cmds, iptRuleCmd("-A", iptChainOut, policyRuleArgs(iptPolicyOut, "DROP")...))
	}
	return cmds, nil, nil
}

func (b *iptablesBackend) PlanRestore(snap snapshot, _ []Rule) ([]Command, error) {
	// -F 只清空我们自己的链；INPUT/OUTPUT 里别人的规则一行都不碰。
	cmds := []Command{iptCmd("-F", iptChainIn), iptCmd("-F", iptChainOut)}
	for _, r := range snap.Rules {
		args, err := iptablesRuleArgs(r)
		if err != nil {
			continue
		}
		cmds = append(cmds, iptRuleCmd("-A", iptChainIn, args...))
	}
	if snap.DefaultIn == policyDrop {
		cmds = append(cmds, iptRuleCmd("-A", iptChainIn, policyRuleArgs(iptPolicyIn, "DROP")...))
	}
	if snap.DefaultOut == policyDrop {
		cmds = append(cmds, iptRuleCmd("-A", iptChainOut, policyRuleArgs(iptPolicyOut, "DROP")...))
	}
	return cmds, nil
}

func (b *iptablesBackend) PlanPersist(ctx context.Context) ([]Command, error) {
	if _, err := b.run.LookPath("netfilter-persistent"); err == nil {
		return []Command{{Name: "netfilter-persistent", Args: []string{"save"}}}, nil
	}
	return nil, errors.New(b.PersistHint())
}

func (b *iptablesBackend) PersistHint() string {
	return "这台机器上没有 netfilter-persistent，面板不替你改写 /etc 下的系统规则文件。" +
		"二选一：安装 iptables-persistent 后重试，或自己执行 iptables-save > /etc/iptables/rules.v4 并让开机流程加载它。"
}

func policyRuleArgs(mark, target string) []string {
	if target == "" {
		target = "DROP"
	}
	return []string{"-m", "comment", "--comment", mark, "-j", target}
}

func iptMark(r Rule) string {
	id := r.ID
	if id == "" {
		id = ruleID(r)
	}
	return "iota:" + id
}

var errIPv6Unsupported = errors.New("iptables 后端只处理 IPv4：要限制 IPv6 来源请换 nftables 或 ufw 后端")

// iptablesRuleArgs 生成一条规则的全部匹配与动作参数（新增与删除共用同一份，
// 保证「预览看到的」和「真正下发的」严格一致）。
func iptablesRuleArgs(r Rule) ([]string, error) {
	var args []string
	if r.Source != "" {
		if r.isIPv6() {
			return nil, errIPv6Unsupported
		}
		args = append(args, "-s", r.Source)
	}
	switch r.Proto {
	case protoTCP, protoUDP:
		args = append(args, "-p", r.Proto)
		if r.Port != "" {
			args = append(args, "-m", r.Proto, "--dport", r.portRange(":"))
		}
	case protoAny:
		if r.Port != "" {
			// iptables 的 --dport 必须挂在某个具体协议的 match 上，
			// 一条规则覆盖不了 tcp+udp；这里宁可明确报错，也不偷偷拆成两条
			// （拆了以后「删一条」会剩下半条，清单和现实就对不上了）。
			return nil, errors.New("iptables 后端没法用一条规则同时覆盖 TCP 和 UDP 的端口：请把协议选成 tcp 或 udp（两个都要就加两条规则）")
		}
	default:
		return nil, fmt.Errorf("协议只能是 tcp、udp 或 any")
	}
	args = append(args, "-m", "comment", "--comment", iptMark(r))
	if r.Action == actionDeny {
		args = append(args, "-j", "DROP")
	} else {
		args = append(args, "-j", "ACCEPT")
	}
	return args, nil
}

var (
	reIptDport   = regexp.MustCompile(`--dport ([0-9]+(?::[0-9]+)?)`)
	reIptSrc     = regexp.MustCompile(`(?:^|\s)-s ([^\s]+)`)
	reIptProto   = regexp.MustCompile(`(?:^|\s)-p ([a-z0-9]+)`)
	reIptTarget  = regexp.MustCompile(`(?:^|\s)-j ([A-Za-z]+)`)
	reIptComment = regexp.MustCompile(`--comment ([^\s]+)`)
)

type iptPolicy struct {
	num    int
	action string
}

// parseIptablesList 解析 `iptables -S <chain>` 的输出。
// 规则序号按 -A 行出现的顺序从 1 数起，和 `iptables -D <chain> <num>` 的编号一致。
func parseIptablesList(out, chain string) ([]Rule, iptPolicy) {
	var rules []Rule
	var pol iptPolicy
	num := 0
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "-A ") {
			continue
		}
		num++
		r := Rule{Chain: chain, RuleNum: num, Raw: t}
		if m := reIptComment.FindStringSubmatch(t); m != nil && strings.HasPrefix(m[1], "iota:") {
			mark := m[1]
			r.Managed = true
			r.IsPolicy = mark == iptPolicyIn || mark == iptPolicyOut
			if r.IsPolicy {
				r.ID = mark // 兜底策略保留完整标记，调用方按常量匹配
			} else {
				r.ID = strings.TrimPrefix(mark, "iota:")
			}
		}
		if m := reIptSrc.FindStringSubmatch(t); m != nil {
			r.Source = m[1]
		}
		if m := reIptProto.FindStringSubmatch(t); m != nil {
			switch m[1] {
			case protoTCP, protoUDP:
				r.Proto = m[1]
			default:
				r.Proto = protoAny
			}
		} else {
			r.Proto = protoAny
		}
		if m := reIptDport.FindStringSubmatch(t); m != nil {
			r.Port = m[1]
		}
		target := ""
		if m := reIptTarget.FindStringSubmatch(t); m != nil {
			target = m[1]
		}
		switch target {
		case "ACCEPT":
			r.Action = actionAllow
		case "DROP", "REJECT":
			r.Action = actionDeny
		default:
			continue // 跳转/自定义目标不归我们管
		}
		if r.ID == "" {
			r.ID = ruleID(r)
		}
		if r.IsPolicy {
			pol = iptPolicy{num: num, action: target}
			continue
		}
		rules = append(rules, r)
	}
	return rules, pol
}
