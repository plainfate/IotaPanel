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
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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

// ---------- 探测与后端 ----------

// ---------- 规则清单 ----------

var (
	errRuleGone     = errors.New("找不到这条规则（可能刚被别处改过），请刷新页面再试")
	errSSHProtected = errors.New("这条规则正在放行当前的 SSH 端口，删除会让你的连接立刻断开，所以先拦住")
	errNoHandle     = errors.New("找不到这条规则在后端里的位置，请刷新页面再试")
)

// ---------- 命令计划 ----------

// ---------- HTTP：状态 ----------

// ---------- HTTP：规则列表 ----------

// ---------- HTTP：命令预览 ----------

// ---------- HTTP：应用 / 确认 / 回滚 ----------

// ---------- HTTP：默认策略 ----------

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---------- HTTP：持久化 ----------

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
