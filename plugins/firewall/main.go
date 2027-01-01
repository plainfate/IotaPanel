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
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	pluginName     = "firewall"
	auditFileName  = "audit.jsonl"
	defaultSSHPort = "22"
	maxReadingFile = 1 << 20
)

var errBackendGone = errors.New("这个变更对应的防火墙后端已经不可用（命令被卸载或系统换了后端）")

// 面板目录：审计写 <PANEL_HOME>/logs/audit.jsonl，规则清单与快照写 <PANEL_HOME>/etc/firewall/。
// 没有 PANEL_HOME 时（多半是手动调试）就什么都不写，绝不往当前目录乱丢文件。
var (
	panelHome = os.Getenv("PANEL_HOME")
	auditDir  = dirUnderPanel("logs")
	stateDir  = dirUnderPanel(filepath.Join("etc", "firewall"))
)

func dirUnderPanel(rel string) string {
	if panelHome == "" {
		return ""
	}
	return filepath.Join(panelHome, rel)
}

// runner 抽象「执行一条系统命令」和「找一个命令」这两件事。
//
// 插件里所有系统调用都必须走它：测试换成记录型假实现，就永远不会在本机
// 真的去改防火墙（开发机是 Windows，本来也没有这些命令）。
type runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
	LookPath(name string) (string, error)
}

// execRunner 是真正执行的那个实现：exec.Command(name, args...)，
// 参数一个个传，永远不拼 shell 字符串。
type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var buf bytes.Buffer
	// stdout/stderr 合并：nft/iptables 的报错才是判断「为什么失败」的关键信息，
	// 分开收反而容易在错误提示里丢掉它。
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}

func (execRunner) LookPath(name string) (string, error) { return exec.LookPath(name) }

// server 是插件的 HTTP 服务，同时持有探测/清单/回滚三块状态。
type server struct {
	mu    sync.Mutex // 变更串行化：同时只允许一个「倒计时中的变更」，避免两次 apply 互相覆盖快照
	run   runner
	probe *prober
	store *ruleStore
	rolls *rollbackStore

	// 下面两个字段只在测试里设置：强制指定后端（跳过平台探测）、注入 SSH 端口来源。
	forceKind string
	sshPorts  func(ctx context.Context) []string
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

// ---------- 审计 ----------

// audit 追加一行审计日志（设计稿 §1.2 的字段）。写失败不影响主流程：审计是旁路，
// 不能因为磁盘满了就把一次正常的防火墙变更失败掉。
func audit(r *http.Request, action, level, target, result, detail string) {
	if auditDir == "" {
		return
	}
	rec := map[string]any{
		"ts":     time.Now().Format(time.RFC3339),
		"plugin": pluginName,
		"action": action,
		"level":  level,
		"target": clip(target, 200),
		"result": result,
		"detail": clip(detail, 300),
		"actor":  "panel-user",
		"ip":     clientIP(r),
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := os.MkdirAll(auditDir, 0o755); err != nil {
		log.Printf("[%s] 创建日志目录失败: %v", pluginName, err)
		return
	}
	f, err := os.OpenFile(filepath.Join(auditDir, auditFileName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("[%s] 写审计日志失败: %v", pluginName, err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		log.Printf("[%s] 写审计日志失败: %v", pluginName, err)
	}
}

func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	// 网关（可信反代模式）会注入真实的来源；直连时 RemoteAddr 就是真实对端。
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			xff = xff[:i]
		}
		if v := strings.TrimSpace(xff); v != "" {
			return v
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// saveSnapshot 把快照另存一份到磁盘：内存里的够回滚用，磁盘这份是给人排查用的
// （进程崩了以后，能知道「出事前到底长什么样」）。
func saveSnapshot(id string, snap snapshot) {
	if stateDir == "" {
		return
	}
	dir := filepath.Join(stateDir, "snapshots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600)
}

// ---------- 探测与后端 ----------

// current 用缓存里的探测结果（页面轮询状态时用）。
func (s *server) current(ctx context.Context) (backend, probeResult) {
	pr := s.probe.get(ctx, s.run)
	return s.backendOf(pr)
}

// probeNow 跳过缓存重新探测，并复核「用户提交时看到的后端」是否还是现在这个。
func (s *server) probeNow(ctx context.Context) (backend, probeResult) {
	pr := s.probe.fresh(ctx, s.run)
	return s.backendOf(pr)
}

func (s *server) backendOf(pr probeResult) (backend, probeResult) {
	if s.forceKind != "" {
		pr = probeResult{Kind: s.forceKind, Bin: s.forceKind, Detail: "测试注入的后端"}
	}
	if pr.Kind == "" {
		return nil, pr
	}
	return newBackend(pr.Kind, s.run), pr
}

// runCommands 按顺序执行计划好的命令；任何一步失败都立刻停下。
//
// 防火墙是多条命令叠加出来的状态，继续往下跑只会让「恢复到哪一步」更难判断。
func (s *server) runCommands(ctx context.Context, cmds []Command) error {
	for _, c := range cmds {
		out, err := s.run.Run(ctx, c.Name, c.Args...)
		if err != nil {
			msg := clip(strings.TrimSpace(out), 300)
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Errorf("执行 %s 失败：%s", c.String(), msg)
		}
	}
	return nil
}

func displayCommands(cmds []Command) []string {
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, c.String())
	}
	return out
}

// sshPortsOf 取当前 SSH 端口（测试里可注入）。
func (s *server) sshPortsOf(ctx context.Context) []string {
	if s.sshPorts != nil {
		return s.sshPorts(ctx)
	}
	return detectSSHPorts(ctx, s.run)
}

// detectSSHPorts 找当前 SSH 端口：用来在「要删掉放行 SSH 的规则」时拦一下。
//
// 先看监听端口（最接近真相），拿不到再读 sshd_config；
// 都拿不到就按 22 保守处理——宁可多提醒一次，也不要放过一次把自己关在门外的操作。
func detectSSHPorts(ctx context.Context, run runner) []string {
	seen := map[string]bool{}
	var ports []string
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > maxPort {
			return
		}
		seen[p] = true
		ports = append(ports, strconv.Itoa(n))
	}
	if out, err := run.Run(ctx, "ss", "-ltnp"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			if !strings.Contains(line, "sshd") {
				continue
			}
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			if i := strings.LastIndex(f[3], ":"); i >= 0 {
				add(f[3][i+1:])
			}
		}
	}
	if len(ports) == 0 {
		if f, err := os.Open("/etc/ssh/sshd_config"); err == nil {
			defer f.Close()
			buf := make([]byte, maxReadingFile)
			n, _ := f.Read(buf)
			for _, line := range strings.Split(string(buf[:n]), "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "#") {
					t = strings.TrimSpace(strings.TrimPrefix(t, "#"))
				}
				lower := strings.ToLower(t)
				if !strings.HasPrefix(lower, "port ") {
					continue
				}
				add(strings.TrimSpace(t[len("port "):]))
			}
		}
	}
	if len(ports) == 0 {
		add(defaultSSHPort)
	}
	sort.Strings(ports)
	return ports
}

// sshRisk 判断「删掉这条规则」会不会直接断掉当前的 SSH 连接。
func sshRisk(r Rule, sshPorts []string) string {
	if r.Action != actionAllow {
		return ""
	}
	if r.Proto != protoTCP && r.Proto != protoAny {
		return ""
	}
	for _, p := range sshPorts {
		port, err := strconv.Atoi(p)
		if err != nil {
			continue
		}
		if portCovers(r.Port, port) {
			return "这条规则正在放行 SSH 端口 " + p + "：删掉它，你现在这条连接（以及之后所有 SSH 登录）会立刻断开。" +
				"确认要这么做的话，勾上「我知道会断开连接」再提交。"
		}
	}
	return ""
}

func portCovers(spec string, port int) bool {
	if spec == "" {
		return true // 不限端口的规则也覆盖 SSH
	}
	if lo, hi, ok := strings.Cut(spec, ":"); ok {
		a, err1 := strconv.Atoi(lo)
		b, err2 := strconv.Atoi(hi)
		return err1 == nil && err2 == nil && port >= a && port <= b
	}
	n, err := strconv.Atoi(spec)
	return err == nil && n == port
}

// listeningPorts 是降级模式下唯一还能给用户的只读信息：本机在监听哪些端口。
func (s *server) listeningPorts(ctx context.Context) []string {
	out, err := s.run.Run(ctx, "ss", "-ltn")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var ports []int
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "LISTEN" {
			continue
		}
		i := strings.LastIndex(f[3], ":")
		if i < 0 {
			continue
		}
		n, err := strconv.Atoi(f[3][i+1:])
		if err != nil || n < 1 || n > maxPort || seen[strconv.Itoa(n)] {
			continue
		}
		seen[strconv.Itoa(n)] = true
		ports = append(ports, n)
	}
	sort.Ints(ports)
	out2 := make([]string, 0, len(ports))
	for _, p := range ports {
		out2 = append(out2, strconv.Itoa(p))
	}
	return out2
}

// ---------- 规则清单 ----------

// flagManaged 用「后端读回的标记 + 面板自己的清单」判断哪些规则是面板加的，
// 返回全部规则（包括系统里手工加的），只是把 Managed 标出来。
func (s *server) flagManaged(be backend, listed []Rule) []Rule {
	stored := s.store.Load(be.Name())
	out := make([]Rule, len(listed))
	copy(out, listed)
	for i := range out {
		if saved, ok := lookup(stored, out[i]); ok {
			out[i].Managed = true
			if saved.ID != "" {
				out[i].ID = saved.ID
			}
			if saved.Comment != "" {
				out[i].Comment = saved.Comment
			}
		}
	}
	return out
}

// markedManaged 只留面板托管的那批规则（快照与回滚只处理它们）。
func (s *server) markedManaged(be backend, listed []Rule) []Rule {
	all := s.flagManaged(be, listed)
	out := make([]Rule, 0, len(all))
	for _, x := range all {
		if x.Managed {
			out = append(out, x)
		}
	}
	return out
}

// findRule 在刚读到的列表里定位要操作的那条规则（拿到后端的句柄/序号）。
func findRule(listed []Rule, want Rule) (Rule, bool) {
	if want.ID != "" {
		for _, x := range listed {
			if x.ID == want.ID {
				return x, true
			}
		}
	}
	if normalized, err := normalizeRule(want); err == nil {
		for _, x := range listed {
			if sameSpec(x, normalized) {
				return x, true
			}
		}
	}
	return Rule{}, false
}

var (
	errRuleGone     = errors.New("找不到这条规则（可能刚被别处改过），请刷新页面再试")
	errSSHProtected = errors.New("这条规则正在放行当前的 SSH 端口，删除会让你的连接立刻断开，所以先拦住")
	errNoHandle     = errors.New("找不到这条规则在后端里的位置，请刷新页面再试")
)

// ---------- 命令计划 ----------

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

// ---------- HTTP：状态 ----------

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

// ---------- HTTP：规则列表 ----------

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

// ---------- HTTP：命令预览 ----------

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

// ---------- HTTP：应用 / 确认 / 回滚 ----------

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
	persistPending(p, p.at.Add(rollbackWindow))

	audit(r, planAction(req.Op), planLevel(req.Op), out.Rule.auditTarget(), "ok",
		"backend="+be.Name()+"；命令："+clip(strings.Join(displayCommands(all), " && "), 240))
	writeJSON(w, http.StatusOK, applyResponse{
		Backend:    be.Name(),
		RollbackID: id,
		ExpiresIn:  int(rollbackWindow / time.Second),
		Commands:   displayCommands(all),
		Warnings:   out.Warnings,
	})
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

// ---------- HTTP：默认策略 ----------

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
	persistPending(p, p.at.Add(rollbackWindow))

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

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---------- HTTP：持久化 ----------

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

// ---------- 页面与路由 ----------

func serveIndex(w http.ResponseWriter, r *http.Request) {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		http.Error(w, "页面不可用", http.StatusInternalServerError)
		return
	}
	data, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		http.Error(w, "页面缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// routes 抽成方法是为了让测试直接打 HTTP 层（不必起真实端口）。
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/rules", s.handleRules)
	mux.HandleFunc("POST /api/plan", s.handlePlan)
	mux.HandleFunc("POST /api/apply", s.handleApply)
	mux.HandleFunc("POST /api/apply/{id}/confirm", s.handleConfirm)
	mux.HandleFunc("POST /api/rollback/{id}", s.handleRollback)
	mux.HandleFunc("PUT /api/default-policy", s.handleDefaultPolicy)
	mux.HandleFunc("POST /api/policy-plan", s.handlePolicyPlan)
	mux.HandleFunc("POST /api/persist", s.handlePersist)
	mux.HandleFunc("GET /{$}", serveIndex)
	return mux
}

func main() {
	port := os.Getenv("PLUGIN_PORT")
	bind := os.Getenv("PLUGIN_BIND")
	if bind == "" {
		bind = "127.0.0.1"
	}
	if port == "" {
		log.Fatalf("[%s] 缺少 PLUGIN_PORT（应由面板注入）", pluginName)
	}
	srv := &server{
		run:   execRunner{},
		probe: &prober{},
		store: &ruleStore{dir: stateDir},
		rolls: newRollbackStore(),
	}
	// 恢复上次进程留下的未确认变更：过期的立即回滚，未过期的重新武装计时器。
	srv.recoverPending()
	// 启动时先探一次并打日志：页面说「没有防火墙」时，日志里能立刻看到我们找过什么。
	pr := srv.probe.get(context.Background(), srv.run)
	addr := net.JoinHostPort(bind, port)
	log.Printf("[%s] 就绪: %s（后端: %s，面板目录: %s）", pluginName, addr, kindText(pr.Kind), panelHome)
	httpSrv := &http.Server{Addr: addr, Handler: srv.routes(), ReadHeaderTimeout: 10 * time.Second}
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatalf("[%s] 监听失败: %v", pluginName, err)
	}
}
