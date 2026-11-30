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

// cron 插件：用面板管理系统的 crontab。
//
// 设计取舍：
//   - 不自己实现调度器，直接读写系统 crontab（用户已有的任务、其它工具加的任务都能看到）；
//   - 用行尾标记 "# iota:<id>" 区分「面板管理的条目」与「手工条目」，
//     手工条目只读展示，避免面板一保存就把别人的任务清掉；
//   - 停用 = 把该行注释掉，而不是删除（用户随时能恢复）；
//   - 每次保存前把旧内容备份到 logs/cron-backup-<时间>.txt，改坏了能人工找回来。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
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
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	pluginName       = "cron"
	runTimeout       = 30 * time.Second
	maxRunOutput     = 64 << 10
	maxCommandLen    = 1024
	maxScheduleLen   = 128
	maxCommentLen    = 120
	auditFileName    = "audit.jsonl"
	backupKeepCount  = 20
	markerPrefix     = "# iota:"
	journalTailLines = 200
)

var (
	home    = os.Getenv("PANEL_HOME")
	dataDir = filepath.Join(home, "logs")
)

// runner 抽象「读写 crontab」这件事，测试里替换成内存实现。
type runner interface {
	Available() (bool, string)
	Read() (string, error)
	Write(content string) error
}

type execRunner struct{ path string }

func (r execRunner) Available() (bool, string) {
	if r.path == "" {
		return false, "系统里找不到 crontab 命令（Debian/Ubuntu 可执行 apt install cron，CentOS 可执行 yum install cronie）"
	}
	return true, ""
}

func (r execRunner) Read() (string, error) {
	out, err := exec.Command(r.path, "-l").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr := strings.ToLower(string(ee.Stderr))
			// 没有任何任务时 crontab -l 会以非 0 退出并写 "no crontab for xxx"，这不是错误
			if strings.Contains(stderr, "no crontab") {
				return "", nil
			}
		}
		return "", fmt.Errorf("读取 crontab 失败: %w", err)
	}
	return string(out), nil
}

func (r execRunner) Write(content string) error {
	cmd := exec.Command(r.path, "-")
	cmd.Stdin = strings.NewReader(content)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("写入 crontab 失败: %w（%s）", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func asExitError(err error, target **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

// ---------- 条目模型 ----------

// Entry 是界面上的一条任务。
type Entry struct {
	ID       string `json:"id"`
	Schedule string `json:"schedule"`
	Command  string `json:"command"`
	Comment  string `json:"comment"`
	Managed  bool   `json:"managed"` // 面板管理的（可编辑/删除）
	Enabled  bool   `json:"enabled"`
	Human    string `json:"human"`    // 人话描述，例如「每天 03:00」
	NextRun  string `json:"next_run"` // 下次运行时间（本地时区，空=算不出来）
	Raw      string `json:"raw"`      // 原始行，便于「手工条目」原样展示
}

// line 表示 crontab 里的一行：要么是面板管理的条目，要么是原样保留的其它行。
type line struct {
	entry *Entry
	raw   string
}

// parseCrontab 把 crontab 文本解析成行列表（保留顺序与原样内容）。
func parseCrontab(text string) []line {
	var out []line
	for _, raw := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if e, ok := parseManagedLine(trimmed); ok {
			out = append(out, line{entry: e})
			continue
		}
		out = append(out, line{raw: raw})
	}
	return out
}

// parseManagedLine 识别并解析面板写入的行：
//
//	启用的：*/5 * * * * cmd  # iota:<id> 备注
//	停用的：# */5 * * * * cmd  # iota:<id> 备注
func parseManagedLine(s string) (*Entry, bool) {
	enabled := true
	body := s
	if strings.HasPrefix(body, "# ") {
		// 可能是我们停用的行：剥掉注释前缀后再看有没有标记
		body = strings.TrimSpace(strings.TrimPrefix(body, "#"))
		enabled = false
	}
	idx := strings.Index(body, markerPrefix)
	if idx < 0 {
		return nil, false
	}
	head := strings.TrimSpace(body[:idx])
	rest := strings.TrimSpace(body[idx+len(markerPrefix):])
	id, comment := rest, ""
	if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
		id = rest[:sp]
		comment = strings.TrimSpace(rest[sp+1:])
	}
	if id == "" {
		return nil, false
	}
	fields := strings.Fields(head)
	if len(fields) < 6 {
		return nil, false
	}
	sched := strings.Join(fields[:5], " ")
	cmd := strings.Join(fields[5:], " ")
	e := &Entry{
		ID: id, Schedule: sched, Command: cmd, Comment: comment,
		Managed: true, Enabled: enabled, Raw: s,
	}
	enrich(e)
	return e, true
}

// parseExternalLine 尽力解析手工条目（只读展示用）。
func parseExternalLine(raw string) *Entry {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return nil
	}
	// 宏写法（@daily cmd）只有两段，必须先判断，否则会被「至少 6 段」的条件挡掉
	if strings.HasPrefix(fields[0], "@") {
		e := &Entry{Schedule: fields[0], Command: strings.Join(fields[1:], " "), Raw: raw, Managed: false, Enabled: true}
		enrich(e)
		return e
	}
	if len(fields) < 6 {
		return nil
	}
	e := &Entry{Schedule: strings.Join(fields[:5], " "), Command: strings.Join(fields[5:], " "), Raw: raw, Managed: false, Enabled: true}
	enrich(e)
	return e
}

// enrich 补齐「人话」与「下次运行」。
func enrich(e *Entry) {
	if e == nil {
		return
	}
	if strings.HasPrefix(strings.TrimSpace(e.Schedule), "#") {
		e.Human = "（已停用的手工条目）"
		return
	}
	sc, err := parseSchedule(e.Schedule)
	if err != nil {
		e.Human = "（时间写法无法识别）"
		return
	}
	e.Human = sc.Human()
	if !e.Enabled {
		e.Human += "（已停用）"
	}
	if next, ok := sc.Next(time.Now()); ok {
		e.NextRun = next.Format("2006-01-02 15:04")
	}
}

// render 把行列表写回 crontab 文本。
//
// 停用的条目写成「整行注释」而不是删除：用户随时能恢复，也不会因为一次误点丢掉任务。
func render(lines []line) string {
	var b strings.Builder
	for _, ln := range lines {
		if ln.entry == nil {
			b.WriteString(ln.raw)
			b.WriteString("\n")
			continue
		}
		e := ln.entry
		core := e.Schedule + " " + e.Command
		marker := markerPrefix + e.ID
		if e.Comment != "" {
			marker += " " + e.Comment
		}
		if e.Enabled {
			b.WriteString(core + "  " + marker + "\n")
		} else {
			b.WriteString("# " + core + "  " + marker + "\n")
		}
	}
	return b.String()
}

func newID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

// ---------- 审计 ----------

// audit 追加一行审计日志。任何失败都不影响主流程（但会打到插件日志）。
func audit(action, level, target, result, detail string) {
	if home == "" {
		return
	}
	rec := map[string]any{
		"ts":     time.Now().Format(time.RFC3339),
		"plugin": pluginName,
		"action": action,
		"level":  level,
		"target": target,
		"result": result,
		"detail": detail,
		"actor":  "panel-user",
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Printf("[%s] 创建日志目录失败: %v", pluginName, err)
		return
	}
	f, err := os.OpenFile(filepath.Join(dataDir, auditFileName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("[%s] 写审计日志失败: %v", pluginName, err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		log.Printf("[%s] 写审计日志失败: %v", pluginName, err)
	}
}

// backup 保存一份 crontab 旧内容，便于改坏后人工找回。
func backup(content string) {
	if home == "" || strings.TrimSpace(content) == "" {
		return
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "cron-backups"), 0o755); err != nil {
		return
	}
	name := filepath.Join(dataDir, "cron-backups", time.Now().Format("20060102-150405")+".crontab.bak")
	_ = os.WriteFile(name, []byte(content), 0o600)
	// 只保留最近 N 份，避免无限增长
	entries, err := os.ReadDir(filepath.Join(dataDir, "cron-backups"))
	if err != nil || len(entries) <= backupKeepCount {
		return
	}
	for i := 0; i < len(entries)-backupKeepCount; i++ {
		_ = os.Remove(filepath.Join(dataDir, "cron-backups", entries[i].Name()))
	}
}

// ---------- HTTP ----------

type server struct {
	mu  sync.Mutex
	run runner
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ok, reason := s.run.Available()
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": ok,
		"reason":    reason,
		"timezone":  time.Now().Format("MST"),
	})
}

func (s *server) loadEntries() ([]line, error) {
	text, err := s.run.Read()
	if err != nil {
		return nil, err
	}
	return parseCrontab(text), nil
}

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	if ok, reason := s.run.Available(); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "entries": []any{}})
		return
	}
	lines, err := s.loadEntries()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取系统任务失败："+err.Error())
		return
	}
	entries := make([]*Entry, 0, len(lines))
	managed, external, disabled := 0, 0, 0
	for _, ln := range lines {
		if ln.entry != nil {
			entries = append(entries, ln.entry)
			managed++
			if !ln.entry.Enabled {
				disabled++
			}
			continue
		}
		if e := parseExternalLine(ln.raw); e != nil {
			entries = append(entries, e)
			external++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": true,
		"timezone":  time.Now().Format("MST"),
		"entries":   entries,
		"stats": map[string]int{
			"total": len(entries), "managed": managed, "external": external, "disabled": disabled,
		},
	})
}

// validateEntryInput 校验并规范化用户输入。
func validateEntryInput(sched, command, comment string) (string, string, string, error) {
	sched = strings.TrimSpace(sched)
	command = strings.TrimSpace(command)
	comment = strings.TrimSpace(comment)
	if len(sched) > maxScheduleLen {
		return "", "", "", fmt.Errorf("时间表达式太长（最多 %d 字符）", maxScheduleLen)
	}
	if _, err := parseSchedule(sched); err != nil {
		return "", "", "", err
	}
	if command == "" {
		return "", "", "", fmt.Errorf("要执行的命令不能为空")
	}
	if strings.ContainsAny(command, "\n\r") {
		return "", "", "", fmt.Errorf("命令里不能换行（一行只能放一条命令）")
	}
	if len(command) > maxCommandLen {
		return "", "", "", fmt.Errorf("命令太长（最多 %d 字符）", maxCommandLen)
	}
	if strings.ContainsAny(comment, "\n\r") {
		return "", "", "", fmt.Errorf("备注里不能换行")
	}
	if len(comment) > maxCommentLen {
		return "", "", "", fmt.Errorf("备注太长（最多 %d 字符）", maxCommentLen)
	}
	return sched, command, comment, nil
}

func (s *server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Schedule string `json:"schedule"`
		Command  string `json:"command"`
		Comment  string `json:"comment"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	sched, command, comment, err := validateEntryInput(req.Schedule, req.Command, req.Comment)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lines, err := s.loadEntries()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取系统任务失败："+err.Error())
		return
	}
	old, _ := s.run.Read()
	e := &Entry{ID: newID(), Schedule: sched, Command: command, Comment: comment, Managed: true, Enabled: true}
	lines = append(lines, line{entry: e})
	if err := s.run.Write(render(lines)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	backup(old)
	enrich(e)
	audit("entry.add", "write", sched+" "+command, "ok", "id="+e.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": e})
}

// findEntry 在行列表里按 id 找条目。
func findEntry(lines []line, id string) (int, *Entry) {
	for i, ln := range lines {
		if ln.entry != nil && ln.entry.ID == id {
			return i, ln.entry
		}
	}
	return -1, nil
}

func (s *server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Schedule *string `json:"schedule"`
		Command  *string `json:"command"`
		Comment  *string `json:"comment"`
		Enabled  *bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lines, err := s.loadEntries()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取系统任务失败："+err.Error())
		return
	}
	idx, e := findEntry(lines, id)
	if e == nil {
		writeErr(w, http.StatusNotFound, "找不到这条任务（可能已被别处修改，刷新一下再试）")
		return
	}
	sched, command, comment := e.Schedule, e.Command, e.Comment
	if req.Schedule != nil {
		sched = *req.Schedule
	}
	if req.Command != nil {
		command = *req.Command
	}
	if req.Comment != nil {
		comment = *req.Comment
	}
	sched, command, comment, err = validateEntryInput(sched, command, comment)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	e.Schedule, e.Command, e.Comment = sched, command, comment
	if req.Enabled != nil {
		e.Enabled = *req.Enabled
	}
	old, _ := s.run.Read()
	lines[idx] = line{entry: e}
	if err := s.run.Write(render(lines)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	backup(old)
	enrich(e)
	audit("entry.update", "write", sched+" "+command, "ok", "id="+id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": e})
}

func (s *server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	lines, err := s.loadEntries()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取系统任务失败："+err.Error())
		return
	}
	idx, e := findEntry(lines, id)
	if e == nil {
		writeErr(w, http.StatusNotFound, "找不到这条任务（可能已被别处修改，刷新一下再试）")
		return
	}
	old, _ := s.run.Read()
	lines = append(lines[:idx], lines[idx+1:]...)
	if err := s.run.Write(render(lines)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	backup(old)
	audit("entry.delete", "destructive", e.Schedule+" "+e.Command, "ok", "id="+id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRun 立即执行一次（只允许面板管理的条目）。
func (s *server) handleRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	lines, err := s.loadEntries()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取系统任务失败："+err.Error())
		return
	}
	_, e := findEntry(lines, id)
	if e == nil {
		writeErr(w, http.StatusNotFound, "找不到这条任务")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	start := time.Now()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", e.Command)
	var buf cappedBuffer
	buf.limit = maxRunOutput
	cmd.Stdout, cmd.Stderr = &buf, &buf
	runErr := cmd.Run()
	out := buf.String()
	res := map[string]any{
		"ok":          runErr == nil,
		"output":      out,
		"duration_ms": time.Since(start).Milliseconds(),
		"timeout":     ctx.Err() == context.DeadlineExceeded,
	}
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			res["exit_code"] = ee.ExitCode()
			res["error"] = fmt.Sprintf("命令退出码 %d", ee.ExitCode())
		} else {
			res["error"] = runErr.Error()
		}
		audit("entry.run", "write", e.Command, "failed", fmt.Sprintf("%v", res["error"]))
	} else {
		audit("entry.run", "write", e.Command, "ok", fmt.Sprintf("%dms", time.Since(start).Milliseconds()))
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePreview 供前端边输入边校验：返回人话与下次运行时间。
func (s *server) handlePreview(w http.ResponseWriter, r *http.Request) {
	expr := r.URL.Query().Get("schedule")
	sc, err := parseSchedule(expr)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	res := map[string]any{"valid": true, "human": sc.Human()}
	if next, ok := sc.Next(time.Now()); ok {
		res["next"] = next.Format("2006-01-02 15:04")
	}
	writeJSON(w, http.StatusOK, res)
}

// handleLogs 读系统 cron 的最近日志（尽力而为，不同发行版路径不同）。
func (s *server) handleLogs(w http.ResponseWriter, r *http.Request) {
	tail := 80
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			tail = n
		}
	}
	for _, argv := range [][]string{
		{"journalctl", "-u", "cron", "-n", strconv.Itoa(journalTailLines), "--no-pager", "-o", "short-iso"},
		{"journalctl", "-u", "crond", "-n", strconv.Itoa(journalTailLines), "--no-pager", "-o", "short-iso"},
	} {
		out, err := exec.Command(argv[0], argv[1:]...).Output()
		if err == nil && len(out) > 0 {
			writeJSON(w, http.StatusOK, map[string]any{"source": strings.Join(argv[1:3], " "), "lines": tailLines(string(out), tail)})
			return
		}
	}
	// 退化为读 syslog
	data, err := os.ReadFile("/var/log/syslog")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"source": "unavailable", "lines": []string{}, "reason": "读不到系统 cron 日志（可能未安装 cron 或没有权限）"})
		return
	}
	var keep []string
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.Contains(strings.ToLower(ln), "cron") && strings.TrimSpace(ln) != "" {
			keep = append(keep, ln)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": "/var/log/syslog", "lines": tailLines(strings.Join(keep, "\n"), tail)})
}

func tailLines(text string, n int) []string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if len(lines) == 1 && lines[0] == "" {
		return []string{}
	}
	return lines
}

// cappedBuffer 限制单次输出大小，防止一条命令刷爆内存。
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	remain := b.limit - b.buf.Len()
	if remain <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remain {
		b.buf.Write(p[:remain])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	s := b.buf.String()
	if b.truncated {
		s += "\n…（输出过长，已截断）"
	}
	return s
}

// serveIndex 输出插件页面（web/ 目录编译期内嵌）。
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

// routes 组装路由表。抽成方法是为了让测试能直接打 HTTP 层（不必起真实端口）。
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/entries", s.handleList)
	mux.HandleFunc("POST /api/entries", s.handleCreate)
	mux.HandleFunc("PUT /api/entries/{id}", s.handleUpdate)
	mux.HandleFunc("DELETE /api/entries/{id}", s.handleDelete)
	mux.HandleFunc("POST /api/entries/{id}/run", s.handleRun)
	mux.HandleFunc("GET /api/preview", s.handlePreview)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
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
	path, _ := exec.LookPath("crontab")
	srv := &server{run: execRunner{path: path}}

	addr := net.JoinHostPort(bind, port)
	httpSrv := &http.Server{Addr: addr, Handler: srv.routes(), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("[%s] 就绪: %s（crontab: %q，面板目录: %s）", pluginName, addr, path, home)
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatalf("[%s] 监听失败: %v", pluginName, err)
	}
}
