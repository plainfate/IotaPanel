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
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"time"
)

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	be, pr := s.current(ctx)
	ssh := s.sshPortsOf(ctx)
	res := map[string]any{
		"supported":          be != nil,
		"backend":            pr.Kind,
		"backend_label":      backendLabel(pr),
		"probe_detail":       pr.Detail,
		"reason":             pr.Reason,
		"platform":           runtime.GOOS,
		"ssh_ports":          ssh,
		"ssh_port_protected": len(ssh) > 0,
		"rollback_window":    int(rollbackWindow / time.Second),
	}
	if be == nil {
		res["count"] = 0
		res["listening_ports"] = s.listeningPorts(ctx)
		writeJSON(w, http.StatusOK, res)
		return
	}
	rules, err := be.List(ctx)
	if err != nil {
		res["warning"] = err.Error()
	}
	flagged := s.flagManaged(be, rules)
	managed := 0
	for _, x := range flagged {
		if x.Managed {
			managed++
		}
	}
	res["count"] = len(flagged)
	res["managed_count"] = managed
	res["manual_count"] = len(flagged) - managed
	if in, out, err := be.DefaultPolicy(ctx); err == nil {
		res["default_in"] = in
		res["default_out"] = out
		res["default_in_text"] = policyWord(in)
		res["default_out_text"] = policyWord(out)
	}
	writeJSON(w, http.StatusOK, res)
}

type ruleView struct {
	Rule
	Human   string `json:"human"`
	Warning string `json:"warning,omitempty"`
}

func (s *server) handleRules(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	be, pr := s.current(ctx)
	if be == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"supported": false, "reason": pr.Reason, "rules": []any{},
			"listening_ports": s.listeningPorts(ctx),
		})
		return
	}
	listed, err := be.List(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	managed := s.flagManaged(be, listed)
	ssh := s.sshPortsOf(ctx)
	views := make([]ruleView, 0, len(managed))
	for _, x := range managed {
		v := ruleView{Rule: x, Human: x.human()}
		if !x.Managed {
			v.Human = "（系统里原有的规则，不是面板加的）" + v.Human
		}
		if risk := sshRisk(x, ssh); risk != "" {
			v.Warning = risk
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported":     true,
		"backend":       be.Name(),
		"backend_label": be.Label(),
		"rules":         views,
		"ssh_ports":     ssh,
		"count":         len(views),
	})
}

func (s *server) handlePlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Op    string `json:"op"`
		Rule  Rule   `json:"rule"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx := r.Context()
	be, pr := s.current(ctx)
	if be == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"supported": false, "reason": pr.Reason, "commands": []string{},
			"listening_ports": s.listeningPorts(ctx),
		})
		return
	}
	listed, err := be.List(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out, err := s.buildPlan(ctx, be, listed, req.Op, req.Rule, req.Force)
	res := map[string]any{
		"supported": true,
		"backend":   be.Name(),
		"op":        req.Op,
		"commands":  displayCommands(out.Commands),
		"warnings":  out.Warnings,
		"blocked":   errors.Is(err, errSSHProtected),
		"human":     out.Rule.human(),
	}
	if err != nil {
		res["error"] = err.Error()
		writeJSON(w, http.StatusOK, res) // 预览失败也是「预览结果」，用 200 + error 字段，前端好渲染
		return
	}
	writeJSON(w, http.StatusOK, res)
}
