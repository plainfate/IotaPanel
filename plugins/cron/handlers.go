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
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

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
