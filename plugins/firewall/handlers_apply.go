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
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *server) handleApply(w http.ResponseWriter, r *http.Request) {
	var req applyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx := r.Context()
	s.mu.Lock()
	defer s.mu.Unlock()

	be, snap, listed, err := s.beginChange(ctx, req.Backend)
	var changed *backendChangedError
	if errors.As(err, &changed) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "backend": changed.current})
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	out, err := s.buildPlan(ctx, be, listed, req.Op, req.Rule, req.Force)
	if err != nil {
		audit(r, planAction(req.Op), planLevel(req.Op), out.Rule.auditTarget(), "failed", err.Error())
		code := http.StatusBadRequest
		if errors.Is(err, errRuleGone) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error(), "warnings": out.Warnings})
		return
	}

	ensure, err := be.PlanEnsure(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	all := append(append([]Command{}, ensure...), out.Commands...)
	if err := s.runCommands(ctx, all); err != nil {
		audit(r, planAction(req.Op), planLevel(req.Op), out.Rule.auditTarget(), "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	managed := s.markedManaged(be, listed)
	if strings.EqualFold(req.Op, "add") {
		managed = append(managed, out.Rule)
	} else {
		managed = without(managed, out.Rule)
	}
	if err := s.store.Save(be.Name(), managed); err != nil {
		log.Printf("[%s] 保存规则清单失败: %v", pluginName, err)
	}

	id := newRollbackID()
	saveSnapshot(id, snap)
	p := &pending{
		id:      id,
		backend: be.Name(),
		snap:    snap,
		applied: managed,
		target:  out.Rule.auditTarget(),
		level:   planLevel(req.Op),
		at:      time.Now(),
	}
	s.rolls.add(p)
	s.armRollback(p)
	warnings := append([]string{}, out.Warnings...)
	if err := persistPending(p, p.at.Add(rollbackWindow)); err != nil {
		warnings = append(warnings, "回滚记录落盘失败（插件崩溃后可能无法自动回滚）: "+err.Error())
	}

	audit(r, planAction(req.Op), planLevel(req.Op), out.Rule.auditTarget(), "ok",
		"backend="+be.Name()+"；命令："+clip(strings.Join(displayCommands(all), " && "), 240))
	writeJSON(w, http.StatusOK, applyResponse{
		Backend:    be.Name(),
		RollbackID: id,
		ExpiresIn:  int(rollbackWindow / time.Second),
		Commands:   displayCommands(all),
		Warnings:   warnings,
	})
}

func (s *server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p := s.rolls.get(id)
	if p == nil {
		writeErr(w, http.StatusNotFound, "这次变更已经结束了（确认过或已回滚），刷新页面继续操作即可")
		return
	}
	p.mu.Lock()
	already := p.confirmed
	rolledBack := p.done
	p.confirmed = true
	if p.timer != nil {
		p.timer.Stop()
	}
	p.mu.Unlock()
	if rolledBack {
		writeErr(w, http.StatusConflict, "这次变更已经回滚了，没法再确认")
		return
	}
	if !already {
		audit(r, "rule.confirm", p.level, p.target, "ok", "已确认保持生效（后端 "+p.backend+"）")
	}
	// 已确认的变更不再自动回滚，落盘记录可以清理（重复确认/已回滚时删不存在也无妨）。
	removePersistedPending(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "already": already})
}

func (s *server) handleRollback(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p := s.rolls.get(id)
	if p == nil {
		writeErr(w, http.StatusNotFound, "这次变更已经结束了，没有可恢复的快照")
		return
	}
	p.mu.Lock()
	if p.done {
		p.mu.Unlock()
		writeErr(w, http.StatusConflict, "这次变更已经回滚过了")
		return
	}
	p.done = true
	if p.timer != nil {
		p.timer.Stop()
	}
	p.mu.Unlock()

	if err := s.restorePending(r.Context(), p); err != nil {
		writeErr(w, http.StatusInternalServerError, "恢复失败："+err.Error())
		return
	}
	audit(r, "rule.rollback", p.level, p.target, "rolledback", "用户点了「立即回滚」，已恢复到应用前的状态")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePolicyPlan 只生成改默认策略的命令（不执行），给弹窗做预览用。
//
// 单独开一个端点而不是复用 api/plan：这里不需要「规则」参数，
// 复用一个「op」字段会让接口含义变得含糊，也更容易被前端传错。
func (s *server) handlePolicyPlan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		In      string `json:"in"`
		Out     string `json:"out"`
		Backend string `json:"backend"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx := r.Context()
	be, pr := s.current(ctx)
	if be == nil {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": pr.Reason, "commands": []string{}})
		return
	}
	in, out, err := normalizePolicy(req.In, req.Out)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"supported": true, "error": err.Error()})
		return
	}
	if _, err := be.List(ctx); err != nil { // 先把句柄/序号读热，计划里的删除命令才指得准
		writeJSON(w, http.StatusOK, map[string]any{"supported": true, "error": err.Error()})
		return
	}
	cmds, warnings, err := be.PlanDefaultPolicy(in, out)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"supported": true, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": true,
		"backend":   be.Name(),
		"commands":  displayCommands(cmds),
		"warnings":  warnings,
		"human": "入站：" + policyWord(in) + "（没被规则命中的连接" +
			map[bool]string{true: "一律挡掉", false: "一律放行"}[in == policyDrop] + "）；出站：" + policyWord(out),
	})
}

func (s *server) handleDefaultPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		In      string `json:"in"`
		Out     string `json:"out"`
		Confirm string `json:"confirm"`
		SSHPort string `json:"ssh_port"`
		Backend string `json:"backend"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx := r.Context()
	sshPorts := s.sshPortsOf(ctx)
	if strings.TrimSpace(req.Confirm) != "yes" {
		writeErr(w, http.StatusBadRequest,
			"改默认策略是高危操作：请在弹窗里勾上「我确认要改默认策略」再来（请求要带 confirm=\"yes\"）")
		return
	}
	sshPort := strings.TrimSpace(req.SSHPort)
	if sshPort == "" {
		writeErr(w, http.StatusBadRequest, "请填写当前 SSH 端口：万一改错，你还能知道该放行哪个端口才连得回来")
		return
	}
	if _, err := strconv.Atoi(sshPort); err != nil {
		writeErr(w, http.StatusBadRequest, "SSH 端口要填数字，例如 22")
		return
	}
	if len(sshPorts) > 0 && !contains(sshPorts, sshPort) {
		writeErr(w, http.StatusBadRequest,
			"你填的 SSH 端口 "+sshPort+" 和系统里检测到的（"+strings.Join(sshPorts, "、")+"）不一致。"+
				"请确认后再试——这一步就是为了防止把你自己关在门外。")
		return
	}
	in, out, err := normalizePolicy(req.In, req.Out)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	be, snap, listed, err := s.beginChange(ctx, req.Backend)
	var changed *backendChangedError
	if errors.As(err, &changed) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "backend": changed.current})
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cmds, warnings, err := be.PlanDefaultPolicy(in, out)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	target := "default-policy in=" + in + " out=" + out
	ensure, err := be.PlanEnsure(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	all := append(append([]Command{}, ensure...), cmds...)
	if err := s.runCommands(ctx, all); err != nil {
		audit(r, "policy.update", "destructive", target, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	managed := s.markedManaged(be, listed)
	id := newRollbackID()
	saveSnapshot(id, snap)
	p := &pending{id: id, backend: be.Name(), snap: snap, applied: managed, target: target, level: "destructive", at: time.Now()}
	s.rolls.add(p)
	s.armRollback(p)
	if err := persistPending(p, p.at.Add(rollbackWindow)); err != nil {
		warnings = append(warnings, "回滚记录落盘失败（插件崩溃后可能无法自动回滚）: "+err.Error())
	}

	audit(r, "policy.update", "destructive", target, "ok",
		"backend="+be.Name()+"；SSH 端口="+sshPort+"；命令："+clip(strings.Join(displayCommands(all), " && "), 240))
	writeJSON(w, http.StatusOK, applyResponse{
		Backend:    be.Name(),
		RollbackID: id,
		ExpiresIn:  int(rollbackWindow / time.Second),
		Commands:   displayCommands(all),
		Warnings:   warnings,
	})
}

func (s *server) handlePersist(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	be, pr := s.current(ctx)
	if be == nil {
		writeErr(w, http.StatusConflict, pr.Reason)
		return
	}
	cmds, err := be.PlanPersist(ctx)
	if err != nil {
		audit(r, "rule.persist", "write", be.Name(), "failed", err.Error())
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "commands": []string{}})
		return
	}
	if err := s.runCommands(ctx, cmds); err != nil {
		audit(r, "rule.persist", "write", be.Name(), "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "rule.persist", "write", be.Name(), "ok", "命令："+clip(strings.Join(displayCommands(cmds), " && "), 200))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"commands": displayCommands(cmds),
		"message":  be.PersistHint(),
	})
}
