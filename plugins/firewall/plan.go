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

// firewall 插件：用面板管理防火墙规则（ufw / nftables / iptables / firewalld）。
//
// 设计取舍（为什么这么写）：
//   - 只认一套后端：探测到 ufw / nft / iptables / firewalld 中的哪一个，就只操作那一个。
//     同时往两套里写规则，等于让两套规则集互相打架，出问题时没人说得清是谁先命中。
//   - nftables 用独立的表 inet iotapanel、iptables 用独立的链 IOTAPANEL：
//     自己的抽屉自己管，删除就是精确删一条，绝不重写别人的规则集。
//   - 命令生成（Plan*）与执行（runCommands）严格分离：界面上的「命令预览」、单测断言、
//     审计里的命令清单用的是同一份数据，不存在「预览一套、执行另一套」。
//   - 任何写操作都先快照 + 30 秒倒计时，不确认就自动恢复：
//     防火墙改错会直接把自己关在门外，靠人点确认不保险，得有时间兜底。
package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

// planOutcome 是一次「只生成命令、不执行」的计划结果。
type planOutcome struct {
	Rule     Rule
	Commands []Command
	Warnings []string
}

// buildPlan 生成新增/删除规则要执行的命令（供预览、单测、apply 共用）。
func (s *server) buildPlan(ctx context.Context, be backend, listed []Rule, op string, in Rule, force bool) (planOutcome, error) {
	out := planOutcome{}
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "add":
		rule, err := normalizeRule(in)
		if err != nil {
			return out, err
		}
		out.Rule = rule
		cmds, err := be.PlanAdd(rule)
		if err != nil {
			return out, err
		}
		out.Commands = cmds
		return out, nil
	case "delete":
		target, ok := findRule(listed, in)
		if !ok {
			return out, errRuleGone
		}
		out.Rule = target
		if !target.Managed {
			out.Warnings = append(out.Warnings,
				"这条规则不是面板加的（系统里原有的）。删除只针对这一条，不会动别的规则。")
		}
		if risk := sshRisk(target, s.sshPortsOf(ctx)); risk != "" {
			out.Warnings = append(out.Warnings, risk)
			if !force {
				return out, errSSHProtected
			}
		}
		cmds, err := be.PlanDelete(target)
		if err != nil {
			return out, err
		}
		out.Commands = cmds
		return out, nil
	default:
		return out, errors.New("op 只能是 add（新增规则）或 delete（删除规则）")
	}
}

type applyRequest struct {
	Op      string `json:"op"`
	Rule    Rule   `json:"rule"`
	Force   bool   `json:"force"`
	Backend string `json:"backend"`
}

type applyResponse struct {
	Backend    string   `json:"backend"`
	RollbackID string   `json:"rollback_id"`
	ExpiresIn  int      `json:"expires_in"`
	Commands   []string `json:"commands"`
	Warnings   []string `json:"warnings"`
}

// beginChange 是「变更」的公共前半段：探测复核 → 快照 → 计划。
//
// 三个写入口（新增/删除、改默认策略）都走它，保证每个都先快照、都带后端复核。
func (s *server) beginChange(ctx context.Context, backendName string) (backend, snapshot, []Rule, error) {
	be, pr := s.probeNow(ctx)
	if pr.Kind == "" {
		return nil, snapshot{}, nil, errors.New(pr.Reason)
	}
	if backendName != "" && pr.Kind != backendName {
		return nil, snapshot{}, nil, &backendChangedError{submitted: backendName, current: pr.Kind}
	}
	listed, err := be.List(ctx)
	if err != nil {
		return nil, snapshot{}, nil, err
	}
	in, out, err := be.DefaultPolicy(ctx)
	if err != nil {
		return nil, snapshot{}, nil, err
	}
	snap := snapshot{Backend: be.Name(), DefaultIn: in, DefaultOut: out, Rules: s.markedManaged(be, listed), At: time.Now()}
	return be, snap, listed, nil
}

type backendChangedError struct{ submitted, current string }

func (e *backendChangedError) Error() string {
	return "防火墙后端变了（你提交时是 " + kindText(e.submitted) + "，现在检测到 " + kindText(e.current) +
		"）。请刷新页面，看清新的后端再操作。"
}

func kindText(kind string) string {
	if kind == "" {
		return "没有可用后端"
	}
	return kind
}

func planAction(op string) string {
	if strings.EqualFold(op, "add") {
		return "rule.add"
	}
	return "rule.delete"
}

// planLevel 定审计级别：删规则是破坏性的（可能立刻断掉业务），新增是普通写。
func planLevel(op string) string {
	if strings.EqualFold(op, "add") {
		return "write"
	}
	return "destructive"
}
