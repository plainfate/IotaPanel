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
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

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

// backup 保存一份 crontab 旧内容，便于改坏后人工找回。
func backup(content string) {
	if home == "" || strings.TrimSpace(content) == "" {
		return
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "cron-backups"), 0o755); err != nil {
		log.Printf("[cron] 创建备份目录失败: %v", err)
		return
	}
	name := filepath.Join(dataDir, "cron-backups", time.Now().Format("20060102-150405")+".crontab.bak")
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		log.Printf("[cron] 写入 crontab 备份失败（%s）: %v", name, err)
	}
	// 只保留最近 N 份，避免无限增长
	entries, err := os.ReadDir(filepath.Join(dataDir, "cron-backups"))
	if err != nil || len(entries) <= backupKeepCount {
		return
	}
	for i := 0; i < len(entries)-backupKeepCount; i++ {
		if err := os.Remove(filepath.Join(dataDir, "cron-backups", entries[i].Name())); err != nil {
			log.Printf("[cron] 清理旧备份失败（%s）: %v", entries[i].Name(), err)
		}
	}
}
