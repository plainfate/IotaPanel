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

// nftables 后端：只用一张自己的表 inet iotapanel。
//
// 为什么另起一张表而不是往 inet filter 里加规则：一旦动别人的表，
// 「删掉面板加的规则」就变成「重写整份规则集」，这是最容易把用户网络搞挂的操作。
// 自己的表里只有自己的规则，删除就是精确删一条。
const (
	nftFamily   = "inet"
	nftTable    = "iotapanel"
	nftChainIn  = "input"
	nftChainOut = "output"

	nftPolicyIn  = "iota:policy-in"
	nftPolicyOut = "iota:policy-out"
)

type nftBackend struct {
	run runner

	// 上一次 List 读到的现场：兜底「默认策略」规则的 handle 及其动作。
	// 新规则必须排在兜底规则前面，否则会出现「加了一条放行，却依然连不上」——
	// 这是防火墙插件最典型的静默故障（规则生效了，但永远轮不到它）。
	polIn, polOut       string
	polInAct, polOutAct string
}

func (b *nftBackend) Name() string { return backendNFT }
func (b *nftBackend) Label() string {
	return "nftables（独立表 " + nftFamily + " " + nftTable + "）"
}

func nftCmd(args ...string) Command { return Command{Name: "nft", Args: args} }

// PlanEnsure 建表建链；已经存在就返回空命令。
func (b *nftBackend) PlanEnsure(ctx context.Context) ([]Command, error) {
	out, err := b.run.Run(ctx, "nft", "list", "table", nftFamily, nftTable)
	exists := err == nil
	var cmds []Command
	if !exists {
		cmds = append(cmds, nftCmd("add", "table", nftFamily, nftTable))
	}
	for _, ch := range []struct{ name, hook string }{
		{nftChainIn, "input"},
		{nftChainOut, "output"},
	} {
		if exists && strings.Contains(out, "chain "+ch.name+" {") {
			continue
		}
		cmds = append(cmds, nftCmd("add", "chain", nftFamily, nftTable, ch.name,
			"{", "type", "filter", "hook", ch.hook, "priority", "filter", ";", "policy", "accept", ";", "}"))
	}
	return cmds, nil
}

// refresh 读一遍自己的表，顺手把兜底规则的 handle 记下来。
func (b *nftBackend) refresh(ctx context.Context) ([]Rule, error) {
	out, err := b.run.Run(ctx, "nft", "-a", "list", "table", nftFamily, nftTable)
	b.polIn, b.polOut, b.polInAct, b.polOutAct = "", "", "", ""
	if err != nil {
		// 表还不存在（第一次用）不是错误：当作「没有任何规则」，
		// 否则页面一打开就一片红，用户会以为插件坏了。
		if strings.Contains(out, "No such file or directory") || strings.Contains(strings.ToLower(out), "does not exist") {
			return nil, nil
		}
		return nil, fmt.Errorf("读取 nftables 规则失败：%s", clip(strings.TrimSpace(out+" "+err.Error()), 300))
	}
	rules, policies := parseNFTList(out)
	for _, p := range policies {
		// 这里要的是 nft 的 verb（accept/drop），不是界面上的 allow/deny：
		// 它会被原样写回「兜底策略规则」，写成 deny 是一条 nft 语法错误。
		action := "accept"
		if p.Action == actionDeny {
			action = "drop"
		}
		switch p.ID {
		case nftPolicyIn:
			b.polIn, b.polInAct = p.Handle, action
		case nftPolicyOut:
			b.polOut, b.polOutAct = p.Handle, action
		}
	}
	return rules, nil
}

func (b *nftBackend) List(ctx context.Context) ([]Rule, error) { return b.refresh(ctx) }

func (b *nftBackend) DefaultPolicy(ctx context.Context) (string, string, error) {
	if _, err := b.refresh(ctx); err != nil {
		return "", "", err
	}
	in, out := policyAccept, policyAccept
	if b.polInAct == "drop" || b.polInAct == "reject" {
		in = policyDrop
	}
	if b.polOutAct == "drop" || b.polOutAct == "reject" {
		out = policyDrop
	}
	return in, out, nil
}

func (b *nftBackend) PlanAdd(r Rule) ([]Command, error) {
	expr, err := nftRuleArgs(r)
	if err != nil {
		return nil, err
	}
	var cmds []Command
	if b.polIn != "" {
		cmds = append(cmds, nftCmd("delete", "rule", nftFamily, nftTable, nftChainIn, "handle", b.polIn))
	}
	cmds = append(cmds, nftCmd(append([]string{"add", "rule", nftFamily, nftTable, nftChainIn}, expr...)...))
	if b.polIn != "" {
		cmds = append(cmds, nftPolicyRule(nftChainIn, nftPolicyIn, b.polInAct))
	}
	return cmds, nil
}

func (b *nftBackend) PlanDelete(r Rule) ([]Command, error) {
	if r.Handle == "" {
		return nil, errNoHandle
	}
	chain := r.Chain
	if chain == "" {
		chain = nftChainIn
	}
	return []Command{nftCmd("delete", "rule", nftFamily, nftTable, chain, "handle", r.Handle)}, nil
}

// PlanDefaultPolicy 用「链尾兜底规则」表达默认策略，而不是改链的 policy。
//
// nft 没有「改已有链策略」的命令：改 policy 得删链重建，那样会连带把规则全丢掉。
// 用一条带标记的兜底规则（counter drop / 直接不加 = 允许）表达同样的语义，
// 又随时可以精确摘掉。
func (b *nftBackend) PlanDefaultPolicy(in, out string) ([]Command, []string, error) {
	if !validPolicy(in) || !validPolicy(out) {
		return nil, nil, errPolicyValue
	}
	var cmds []Command
	if b.polIn != "" {
		cmds = append(cmds, nftCmd("delete", "rule", nftFamily, nftTable, nftChainIn, "handle", b.polIn))
	}
	if in == policyDrop {
		cmds = append(cmds, nftPolicyRule(nftChainIn, nftPolicyIn, "drop"))
	}
	if b.polOut != "" {
		cmds = append(cmds, nftCmd("delete", "rule", nftFamily, nftTable, nftChainOut, "handle", b.polOut))
	}
	if out == policyDrop {
		cmds = append(cmds, nftPolicyRule(nftChainOut, nftPolicyOut, "drop"))
	}
	return cmds, nil, nil
}

func (b *nftBackend) PlanRestore(snap snapshot, _ []Rule) ([]Command, error) {
	// 只 flush 自己的表：别人的表一行都不碰。
	cmds := []Command{nftCmd("flush", "table", nftFamily, nftTable)}
	for _, r := range snap.Rules {
		expr, err := nftRuleArgs(r)
		if err != nil {
			continue // 快照里的规则理应是合法的；这里出错说明清单被手改过，跳过比中断回滚更安全
		}
		cmds = append(cmds, nftCmd(append([]string{"add", "rule", nftFamily, nftTable, nftChainIn}, expr...)...))
	}
	if snap.DefaultIn == policyDrop {
		cmds = append(cmds, nftPolicyRule(nftChainIn, nftPolicyIn, "drop"))
	}
	if snap.DefaultOut == policyDrop {
		cmds = append(cmds, nftPolicyRule(nftChainOut, nftPolicyOut, "drop"))
	}
	return cmds, nil
}

func (b *nftBackend) PlanPersist(ctx context.Context) ([]Command, error) {
	if _, err := b.run.LookPath("netfilter-persistent"); err == nil {
		return []Command{{Name: "netfilter-persistent", Args: []string{"save"}}}, nil
	}
	return nil, errors.New(b.PersistHint())
}

func (b *nftBackend) PersistHint() string {
	return "这台机器上没有 netfilter-persistent，面板不替你改写 /etc 下的系统规则文件" +
		"（那种改写很容易和别的工具互相覆盖）。二选一：安装 iptables-persistent 后重试，" +
		"或自己在系统里执行 nft list ruleset > /etc/nftables.conf 并让开机时加载它。"
}

// nftPolicyRule 生成兜底规则：counter 放在 verdict 前面是 nft 的语法要求
// （verdict 之后不能再跟语句）。
func nftPolicyRule(chain, mark, action string) Command {
	if action == "" {
		action = "drop"
	}
	return nftCmd("add", "rule", nftFamily, nftTable, chain, "counter", action, "comment", "\""+mark+"\"")
}

// nftRuleArgs 生成规则表达式（不含 add rule … 前缀）。
func nftRuleArgs(r Rule) ([]string, error) {
	var args []string
	if r.Source != "" {
		if r.isIPv6() {
			args = append(args, "ip6", "saddr", r.Source)
		} else {
			args = append(args, "ip", "saddr", r.Source)
		}
	}
	switch r.Proto {
	case protoTCP, protoUDP:
		if r.Port != "" {
			args = append(args, r.Proto, "dport", r.Port)
		} else {
			args = append(args, "meta", "l4proto", r.Proto)
		}
	case protoAny:
		if r.Port != "" {
			// 任意协议 + 端口：用 l4proto 集合配 th（传输层头）dport 表达。
			// 拆成 tcp/udp 两条也能work，但那样「删一条」会剩下半条，状态就对不上了。
			args = append(args, "meta", "l4proto", "{", "tcp,", "udp", "}", "th", "dport", r.Port)
		}
	default:
		return nil, fmt.Errorf("协议只能是 tcp、udp 或 any")
	}
	args = append(args, "counter")
	if r.Action == actionDeny {
		args = append(args, "drop")
	} else {
		args = append(args, "accept")
	}
	args = append(args, "comment", "\""+nftMark(r)+"\"")
	return args, nil
}

func nftMark(r Rule) string {
	id := r.ID
	if id == "" {
		id = ruleID(r)
	}
	return "iota:" + id
}

var (
	reNFTHandle  = regexp.MustCompile(`# handle ([0-9]+)`)
	reNFTMark    = regexp.MustCompile(`comment "(iota:[^"]*)"`)
	reNFTCounter = regexp.MustCompile(`counter packets ([0-9]+)`)
	reNFTSaddr   = regexp.MustCompile(`\bsaddr ([0-9a-fA-F:./]+)`)
	reNFTDport   = regexp.MustCompile(`dport ([0-9]+(?:-[0-9]+)?)`)
	reNFTL4Both  = regexp.MustCompile(`meta l4proto \{ tcp, udp \}`)
	reNFTL4One   = regexp.MustCompile(`meta l4proto (tcp|udp)`)
	reNFTVerdict = regexp.MustCompile(`\b(accept|drop|reject)\b`)
)

// parseNFTList 解析 `nft -a list table inet iotapanel` 的输出。
// 返回普通规则与被标记的「默认策略」规则（后者由调用方单独处理，不当作普通规则展示）。
func parseNFTList(out string) ([]Rule, []Rule) {
	var rules, policies []Rule
	chain := ""
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || t == "}" || strings.HasPrefix(t, "table ") {
			continue
		}
		if strings.HasPrefix(t, "chain ") {
			name := strings.TrimPrefix(t, "chain ")
			// `nft -a`（带 handle）的链声明行是 "chain input { # handle 1"：
			// 只 TrimSuffix("{") 会把这整串当成链名，接着拼出
			// "nft delete rule inet iotapanel 'input { # handle 1' handle 6" 这种必错的命令
			// （2026-12-06 在 174 上实测：删规则直接语法错误）。花括号之后一律丢掉。
			if i := strings.IndexByte(name, '{'); i >= 0 {
				name = name[:i]
			}
			chain = strings.TrimSpace(name)
			continue
		}
		if strings.HasPrefix(t, "type ") || strings.HasPrefix(t, "policy ") {
			continue // 链声明行
		}
		r, ok := parseNFTRuleLine(t, chain)
		if !ok {
			continue
		}
		if r.IsPolicy {
			policies = append(policies, r)
			continue
		}
		rules = append(rules, r)
	}
	return rules, policies
}

func parseNFTRuleLine(line, chain string) (Rule, bool) {
	r := Rule{Chain: chain, Raw: line}
	if m := reNFTHandle.FindStringSubmatch(line); m != nil {
		r.Handle = m[1]
	}
	if m := reNFTCounter.FindStringSubmatch(line); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			r.Hits, r.HasHits = n, true
		}
	}
	if m := reNFTMark.FindStringSubmatch(line); m != nil {
		mark := m[1] // 完整标记 iota:xxx
		r.Managed = true
		r.IsPolicy = mark == nftPolicyIn || mark == nftPolicyOut
		if r.IsPolicy {
			// 兜底策略保留完整标记，调用方按常量匹配即可（它不参与普通规则的 ID 体系）
			r.ID = mark
		} else {
			r.ID = strings.TrimPrefix(mark, "iota:")
		}
	}
	if m := reNFTSaddr.FindStringSubmatch(line); m != nil {
		r.Source = m[1]
	}
	if m := reNFTDport.FindStringSubmatch(line); m != nil {
		r.Port = strings.ReplaceAll(m[1], "-", ":")
	}
	// 协议：先看显式的 tcp/udp dport，再看 meta l4proto
	switch {
	case strings.Contains(line, "udp dport"):
		r.Proto = protoUDP
	case strings.Contains(line, "tcp dport"):
		r.Proto = protoTCP
	case reNFTL4Both.MatchString(line):
		r.Proto = protoAny
	default:
		if m := reNFTL4One.FindStringSubmatch(line); m != nil {
			r.Proto = m[1]
		} else {
			r.Proto = protoAny
		}
	}
	verdicts := reNFTVerdict.FindAllStringSubmatch(line, -1)
	if len(verdicts) == 0 {
		return Rule{}, false // 跳转/返回这类规则不归我们管，也不展示成普通规则
	}
	last := verdicts[len(verdicts)-1][1]
	switch last {
	case "accept":
		r.Action = actionAllow
	case "drop", "reject":
		r.Action = actionDeny
	}
	if r.ID == "" {
		r.ID = ruleID(r)
	}
	return r, true
}
