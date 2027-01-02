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
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// auditFileName 与设计稿 §1.2 一致：四个插件共用 <PANEL_HOME>/logs/audit.jsonl
	auditFileName = "audit.jsonl"
	// auditLineLimit 一行不超过 4KB：多进程各自 O_APPEND 时，
	// 单次 write 小于管道缓冲才不会与别的插件写的内容交错。
	auditLineLimit = 4 << 10
)

// audit 追加一行审计日志。
//
// 任何失败都不影响主流程（审计写不进去时用户的操作仍应完成），但会打到插件日志。
// 这里刻意从 RemoteAddr 取来源 IP 而不读 X-Forwarded-For：
// 插件无法判断网关的 trustProxy 配置，直接相信 XFF 等于让调用方自己填审计记录。
func (s *server) audit(r *http.Request, action, level, target, result, detail string) {
	if s.home == "" {
		return
	}
	rec := map[string]any{
		"ts":     s.now().Format(time.RFC3339),
		"plugin": pluginName,
		"action": action,
		"level":  level,
		"target": clipAuditField(target, 200),
		"result": result,
		"detail": clipAuditField(detail, 400),
		"actor":  "panel-user",
		"ip":     remoteHost(r),
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if len(b) > auditLineLimit-1 {
		// 兜底：极端长内容再压一次，宁可少记也不要把一行撑过 4KB
		rec["detail"] = clipAuditField(detail, 80)
		rec["target"] = clipAuditField(target, 80)
		b, err = json.Marshal(rec)
		if err != nil {
			return
		}
	}
	dir := filepath.Join(s.home, "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[%s] 创建日志目录失败: %v", pluginName, err)
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, auditFileName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("[%s] 写审计日志失败: %v", pluginName, err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		log.Printf("[%s] 写审计日志失败: %v", pluginName, err)
	}
}

// remoteHost 取请求来源主机（去掉端口）。
func remoteHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	h := r.RemoteAddr
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
}

// clipAuditField 截断审计字段并压掉换行，保证一行 JSON 不会因为内嵌 \n 变成多行。
func clipAuditField(s string, max int) string {
	return clipRunes(strings.Join(strings.Fields(s), " "), max)
}

// clipRunes 按字符数（不是字节数）截断。
// 按字节切会把 UTF-8 中文切成半个字符，JSON 编码后会变成一串乱码占位符。
func clipRunes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		// len(s) 是字节数：字节都没超就可以直接返回，不必走 rune 转换
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
