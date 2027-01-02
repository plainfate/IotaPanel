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
