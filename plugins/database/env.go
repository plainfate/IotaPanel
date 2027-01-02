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
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// envCacheTTL 探测结果缓存 30 秒（设计稿 §1.3）：页面每次切库都会问一次 env，
	// 每次都真跑系统命令太重；但装完/重启后用户又希望马上看到新状态，所以只缓存 30 秒。
	envCacheTTL = 30 * time.Second

	aptTimeout         = 30 * time.Minute
	systemctlTimeout   = 60 * time.Second
	installOutputLimit = 4000
	probeOutputLimit   = 256 << 10
	versionOutputLimit = 8 << 10
)

// allowedPackages 是安装白名单（设计稿 §3.2）：只允许这两个包名。
// 即使探测结果被污染，也装不了任意包。
var allowedPackages = map[string]bool{
	"mariadb-server": true,
	"mysql-server":   true,
}

// unitRe 限制 systemd 服务名形状，拦住把 --force 之类参数塞进「unit」的做法。
var unitRe = regexp.MustCompile(`^[A-Za-z0-9@._-]+\.service$`)

// envInfo 是环境条的真相来源（GET api/env 的响应体）。
type envInfo struct {
	SystemEnabled bool   `json:"system_enabled"`
	Installed     bool   `json:"installed"`
	Client        string `json:"client"`
	Version       string `json:"version"`
	Unit          string `json:"unit"`
	Running       bool   `json:"running"`
	Port          int    `json:"port"`
	Datadir       string `json:"datadir"`
	Package       string `json:"package"`
	Message       string `json:"message,omitempty"`
	CheckedAt     string `json:"checked_at"`
}

// parseUnitFiles 从 `systemctl list-unit-files --no-legend` 的输出挑出 mysql/mariadb 服务。
// 优先 mariadb：本插件默认安装的就是它（Debian 的 mysql-server 实际也是 MariaDB）。
func parseUnitFiles(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, ln := range strings.Split(text, "\n") {
		fields := strings.Fields(ln)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if !strings.HasSuffix(name, ".service") || strings.Contains(name, "@") {
			// mysql@.service 这类模板单元需要实例名，不能直接 start
			continue
		}
		base := strings.TrimSuffix(name, ".service")
		if !strings.HasPrefix(base, "mysql") && !strings.HasPrefix(base, "mariadb") {
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.SliceStable(out, func(i, j int) bool {
		mi, mj := strings.HasPrefix(out[i], "mariadb"), strings.HasPrefix(out[j], "mariadb")
		if mi != mj {
			return mi
		}
		return out[i] < out[j]
	})
	return out
}

// parseClientVersion 从 `mysql --version` 里抽出「10.11.6-MariaDB」这种版本号。
//
// 两种常见格式：
//
//	mysql  Ver 15.1 Distrib 10.11.6-MariaDB, for debian-linux-gnu
//	mysql  Ver 8.0.36 for Linux on x86_64 (MySQL Community Server - GPL)
func parseClientVersion(text string) string {
	if i := strings.Index(text, "Distrib "); i >= 0 {
		rest := text[i+len("Distrib "):]
		if j := strings.IndexAny(rest, ", \r\n"); j >= 0 {
			rest = rest[:j]
		}
		return strings.TrimSpace(rest)
	}
	if i := strings.Index(text, "Ver "); i >= 0 {
		fields := strings.Fields(text[i+len("Ver "):])
		if len(fields) > 0 {
			return strings.TrimSuffix(fields[0], ",")
		}
	}
	return ""
}

// parseListenPort 从 `ss -ltn(p)` / `netstat -ltn` 输出里找数据库监听的端口。
//
// 先按进程名找（3306 上也可能跑着别的东西），找不到再退回「监听端口里有 3306 就算」，
// 两个都没有就返回 0——页面显示「端口未知」比显示一个猜出来的端口诚实。
func parseListenPort(text string) int {
	fallback := 0
	for _, ln := range strings.Split(text, "\n") {
		fields := strings.Fields(ln)
		if len(fields) == 0 {
			continue
		}
		byProcess := strings.Contains(ln, "mysqld") || strings.Contains(ln, "mariadbd")
		port := 0
		for _, f := range fields {
			if strings.Contains(f, "users:") || strings.HasPrefix(f, "--") {
				continue
			}
			i := strings.LastIndex(f, ":")
			if i < 0 || i == len(f)-1 {
				continue
			}
			if p, err := strconv.Atoi(f[i+1:]); err == nil && p > 0 && p < 65536 {
				port = p
				break
			}
		}
		if port == 0 {
			continue
		}
		if byProcess {
			return port
		}
		if port == defaultPort && fallback == 0 {
			fallback = port
		}
	}
	return fallback
}

// parseDatadirConf 从 my.cnf 文本里取 datadir。
func parseDatadirConf(text string) string {
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") || strings.HasPrefix(ln, ";") {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(ln), "datadir") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(ln, "datadir"))
		v = strings.TrimPrefix(v, "=")
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if v != "" {
			return v
		}
	}
	return ""
}

// clipTail 保留输出的尾部：apt 真正的原因（缺依赖、dpkg 锁被占用）总在最后几行。
func clipTail(s string, max int) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	r := []rune(s)
	if len(r) <= max {
		return s, false
	}
	return "…（前面的输出已省略）\n" + string(r[len(r)-max:]), true
}

// ---------- 探测 ----------

func (s *server) detectDatadir() string {
	// 先看默认目录是否真的存在：配置文件有时写的是相对路径或已迁移的旧值
	for _, d := range []string{"/var/lib/mysql", "/var/lib/mariadb"} {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			return d
		}
	}
	for _, p := range []string{
		"/etc/mysql/my.cnf",
		"/etc/mysql/mariadb.cnf",
		"/etc/mysql/mariadb.conf.d/50-server.cnf",
		"/etc/my.cnf",
	} {
		if b, err := os.ReadFile(p); err == nil {
			if v := parseDatadirConf(string(b)); v != "" {
				return v
			}
		}
	}
	return ""
}

// pickUnit 从候选服务名里挑出要操作的那一个：运行中的优先，其次 mariadb。
func (s *server) pickUnit(ctx context.Context, units []string) (string, bool) {
	for _, u := range units {
		res, err := s.run.Run(ctx, execRequest{Name: "systemctl", Args: []string{"is-active", u}, MaxStdout: versionOutputLimit})
		if err != nil {
			continue
		}
		switch strings.TrimSpace(string(res.Stdout)) {
		case "active":
			return u, true
		case "activating", "reloading":
			return u, false
		}
	}
	if len(units) > 0 {
		return units[0], false
	}
	return "", false
}

func (s *server) detectPort(ctx context.Context) int {
	for _, tool := range []struct {
		name string
		args []string
	}{
		{"ss", []string{"-ltnp"}},
		{"ss", []string{"-ltn"}},
		{"netstat", []string{"-ltn"}},
	} {
		if _, ok := s.run.LookPath(tool.name); !ok {
			continue
		}
		res, err := s.run.Run(ctx, execRequest{Name: tool.name, Args: tool.args, MaxStdout: probeOutputLimit})
		if err != nil || res.ExitCode != 0 {
			continue
		}
		if p := parseListenPort(string(res.Stdout)); p > 0 {
			return p
		}
	}
	return 0
}

func (s *server) probeEnv(ctx context.Context, cfg Config) envInfo {
	info := envInfo{
		SystemEnabled: cfg.SystemEnabled,
		Package:       "mariadb-server",
		CheckedAt:     s.now().Format(time.RFC3339),
	}
	// Debian 的 mariadb-client 通常也提供 mysql 这个名字，两个都找
	for _, name := range []string{"mysql", "mariadb"} {
		if p, ok := s.run.LookPath(name); ok {
			info.Client = p
			break
		}
	}
	if info.Client != "" {
		if res, err := s.run.Run(ctx, execRequest{Name: info.Client, Args: []string{"--version"}, MaxStdout: versionOutputLimit}); err == nil {
			info.Version = parseClientVersion(string(res.Stdout) + " " + string(res.Stderr))
			// 客户端在 = 这套软件至少装上了；服务跑没跑由下面的 systemctl 说了算
			info.Installed = true
		}
	}
	info.Datadir = s.detectDatadir()

	if !cfg.SystemEnabled {
		// 用户关掉了系统操作：这里连 systemctl 都不调用，行为上真正做到「只留连接与查询」
		info.Message = "已关闭系统操作：本插件不会调用 apt / systemctl，只剩连接、查询与备份"
		return info
	}
	if _, ok := s.run.LookPath("systemctl"); !ok {
		info.Message = "这台机器没有 systemd（或 systemctl 不在 PATH 里）：无法启停服务，只能管理连接与查询"
		return info
	}
	res, err := s.run.Run(ctx, execRequest{
		Name:      "systemctl",
		Args:      []string{"list-unit-files", "--type=service", "--no-legend", "--no-pager", "mysql*", "mariadb*"},
		MaxStdout: probeOutputLimit,
	})
	if err == nil && res.ExitCode == 0 {
		info.Unit, info.Running = s.pickUnit(ctx, parseUnitFiles(string(res.Stdout)))
	}
	if info.Unit != "" {
		info.Installed = true
		if strings.HasPrefix(info.Unit, "mysql") {
			info.Package = "mysql-server"
		}
	}
	info.Port = s.detectPort(ctx)
	if info.Installed && info.Unit == "" {
		info.Message = "检测到 mysql 客户端，但没有找到 mysql/mariadb 的 systemd 服务：服务可能用其它方式启动"
	}
	return info
}

// env 返回（默认走缓存的）环境信息。
func (s *server) env(ctx context.Context, cfg Config, refresh bool) envInfo {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	if !refresh && s.envCached.CheckedAt != "" && s.now().Sub(s.envAt) < s.envTTL {
		cached := s.envCached
		cached.SystemEnabled = cfg.SystemEnabled
		return cached
	}
	info := s.probeEnv(ctx, cfg)
	s.envCached, s.envAt = info, s.now()
	return info
}

// invalidateEnv 让下一次探测真的去问系统（装完/启停后调用）。
func (s *server) invalidateEnv() {
	s.envMu.Lock()
	s.envCached = envInfo{}
	s.envAt = time.Time{}
	s.envMu.Unlock()
}

// ---------- 命令生成（与执行分离） ----------

// planInstall 生成安装命令。
func planInstall(pkg string) (execRequest, error) {
	if !allowedPackages[pkg] {
		return execRequest{}, fmt.Errorf("不支持的包名 %q（只允许 mariadb-server / mysql-server）", pkg)
	}
	return execRequest{
		Name: "apt-get",
		Args: []string{"install", "-y", pkg},
		// 插件没有终端可以回答 dpkg 的交互提问，必须让它全自动
		Env: []string{"DEBIAN_FRONTEND=noninteractive"},
	}, nil
}

// planSystemctl 生成启停命令。
//
// unit 只能来自探测结果，而且必须形如 xxx.service：
// 一旦允许任意字符串，unit 位置就能塞进 --force / --now 之类的参数。
func planSystemctl(action, unit string) (execRequest, error) {
	switch action {
	case "start", "stop", "restart":
	default:
		return execRequest{}, fmt.Errorf("只支持 start / stop / restart")
	}
	if !unitRe.MatchString(unit) || strings.HasPrefix(unit, "-") {
		return execRequest{}, fmt.Errorf("系统服务名不合法：%q", unit)
	}
	return execRequest{Name: "systemctl", Args: []string{action, unit}}, nil
}

// ---------- HTTP ----------

func (s *server) handleEnv(w http.ResponseWriter, r *http.Request) {
	cfg := s.readConfig()
	refresh := r.URL.Query().Get("refresh") != ""
	writeJSON(w, http.StatusOK, s.env(r.Context(), cfg, refresh))
}

// handleInstall 安装数据库服务端（白名单包名，apt-get 输出截断后回传）。
func (s *server) handleInstall(w http.ResponseWriter, r *http.Request) {
	cfg := s.readConfig()
	if !cfg.SystemEnabled {
		writeErr(w, http.StatusForbidden, "系统操作已在设置里关闭：打开「系统操作」开关后才能安装")
		return
	}
	if _, ok := s.run.LookPath("apt-get"); !ok {
		writeErr(w, http.StatusBadRequest, "这台机器上没有 apt-get（不是 Debian/Ubuntu 系？）请用系统自带的包管理器安装 mariadb-server")
		return
	}
	info := s.env(r.Context(), cfg, true)
	req, err := planInstall(info.Package)
	if err != nil {
		// 探测给出意外包名时不安装，退回默认白名单值
		req, err = planInstall("mariadb-server")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	start := s.now()
	ctx, cancel := context.WithTimeout(r.Context(), aptTimeout)
	defer cancel()
	res, rawErr := s.run.Run(ctx, req)
	dur := s.now().Sub(start).Milliseconds()
	output, truncated := clipTail(string(res.Stdout)+("\n"+string(res.Stderr)), installOutputLimit)
	s.invalidateEnv()
	if rawErr != nil {
		s.audit(r, "env.install", levelWrite, strings.Join(req.Args, " "), "failed", rawErr.Error())
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": rawErr.Error(), "duration_ms": dur})
		return
	}
	ok := res.ExitCode == 0
	result := "ok"
	if !ok {
		result = "failed"
	}
	s.audit(r, "env.install", levelWrite, strings.Join(req.Args, " "), result,
		fmt.Sprintf("exit=%d %dms", res.ExitCode, dur))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": ok, "package": info.Package, "exit_code": res.ExitCode,
		"output": output, "truncated": truncated, "duration_ms": dur,
		"hint": installHint(ok),
	})
}

// installHint 给出「下一步做什么」——安装失败时最常见的三种原因各不相同。
func installHint(ok bool) string {
	if ok {
		return "安装完成。如果服务没自动起来，点一下「重启服务」；然后到连接管理里建一条连接。"
	}
	return "安装失败。常见原因：没有 root 权限、apt 源需要先 apt-get update、或软件源里没有这个包——把上面的输出贴给管理员看一下。"
}

// handleEnvAction 启停服务。unit 只从探测结果取，不接受请求里传入的服务名。
func (s *server) handleEnvAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	cfg := s.readConfig()
	if !cfg.SystemEnabled {
		writeErr(w, http.StatusForbidden, "系统操作已在设置里关闭：打开「系统操作」开关后才能启停服务")
		return
	}
	info := s.env(r.Context(), cfg, true)
	if info.Unit == "" {
		writeErr(w, http.StatusBadRequest, "没检测到 mysql / mariadb 的系统服务：可能还没安装，或这台机器没有 systemd")
		return
	}
	req, err := planSystemctl(action, info.Unit)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	start := s.now()
	ctx, cancel := context.WithTimeout(r.Context(), systemctlTimeout)
	defer cancel()
	res, rawErr := s.run.Run(ctx, req)
	dur := s.now().Sub(start).Milliseconds()
	s.invalidateEnv()
	// 启停会中断业务连接：除 start 外的动作都按破坏性级别记审计
	level := levelWrite
	if action != "start" {
		level = levelDestructive
	}
	if rawErr != nil {
		s.audit(r, "env."+action, level, info.Unit, "failed", rawErr.Error())
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": rawErr.Error(), "duration_ms": dur})
		return
	}
	ok := res.ExitCode == 0
	detail := strings.TrimSpace(string(res.Stdout) + " " + string(res.Stderr))
	if ok {
		s.audit(r, "env."+action, level, info.Unit, "ok", fmt.Sprintf("%dms", dur))
	} else {
		s.audit(r, "env."+action, level, info.Unit, "failed", detail)
	}
	out := map[string]any{"ok": ok, "action": action, "unit": info.Unit, "exit_code": res.ExitCode, "duration_ms": dur}
	if detail != "" {
		out["output"], _ = clipTail(detail, 1200)
	}
	writeJSON(w, http.StatusOK, out)
}
