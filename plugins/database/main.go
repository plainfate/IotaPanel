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

package main

import (
	"embed"
	"encoding/json"
	// 空导入：内嵌页面只在本包内用，放在这里是为了让 main.go 一看就知道有 web/。
	// （当 web/index.html 缺失时，编译期就会报错，而不是运行时给用户一个空白页。）
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	// pluginName 同时用于日志前缀与审计日志的 plugin 字段，必须与 manifest.yaml 的 name 一致。
	pluginName = "database"
)

// server 是插件的全部状态。
//
// home 放在结构体里而不是包级变量：测试要能在临时目录里反复搭建，
// 包级变量会让并行测试互相污染（也会让「跑一次测试就改了真配置」变成可能）。
type server struct {
	run  runner
	home string

	cfgMu sync.Mutex // 配置文件读-改-写互斥

	envMu     sync.Mutex // 探测缓存互斥
	envCached envInfo
	envAt     time.Time
	envTTL    time.Duration

	now func() time.Time // 测试注入时钟（备份文件名、duration_ms 都依赖它）
}

func newServer(run runner, home string) *server {
	return &server{run: run, home: home, envTTL: envCacheTTL, now: time.Now}
}

func logf(format string, args ...any) {
	log.Printf("["+pluginName+"] "+format, args...)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// handleGetConfig 回显插件设置（不创建/不改写文件：读接口不该有副作用）。
func (s *server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.readConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		"system_enabled":       cfg.SystemEnabled,
		"notice_seen":          cfg.NoticeSeen,
		"jwt_secret_available": panelJWTSecret(s.home) != "",
		"config_path":          s.configPath(),
		"backup_dir":           s.backupDir(),
		"connections_count":    len(cfg.Connections),
	})
}

// handleSetConfig 保存插件设置：目前只有「系统操作开关」和「首次提示已读」。
func (s *server) handleSetConfig(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SystemEnabled *bool `json:"system_enabled"`
		NoticeSeen    *bool `json:"notice_seen"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	err := s.mutateConfig(func(cfg *Config) error {
		if in.SystemEnabled != nil {
			cfg.SystemEnabled = *in.SystemEnabled
		}
		if in.NoticeSeen != nil {
			cfg.NoticeSeen = *in.NoticeSeen
		}
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cfg := s.readConfig()
	detail := "system_enabled=" + boolText(cfg.SystemEnabled) + " notice_seen=" + boolText(cfg.NoticeSeen)
	s.audit(r, "config.update", levelWrite, "plugin-settings", "ok", detail)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "system_enabled": cfg.SystemEnabled, "notice_seen": cfg.NoticeSeen,
	})
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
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

// routes 单独抽出来，测试才能直接打 HTTP 层（不必起真实端口）。
//
// 注意 POST /api/env/install 与 POST /api/env/{action} 同时存在：
// 字面量路径更具体，net/http 的路由会优先匹配它，install 不会被当成一个 action。
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/env", s.handleEnv)
	mux.HandleFunc("POST /api/env/install", s.handleInstall)
	mux.HandleFunc("POST /api/env/{action}", s.handleEnvAction)

	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/config", s.handleSetConfig)

	mux.HandleFunc("GET /api/connections", s.handleListConnections)
	mux.HandleFunc("POST /api/connections", s.handleCreateConnection)
	mux.HandleFunc("PUT /api/connections/{id}", s.handleUpdateConnection)
	mux.HandleFunc("DELETE /api/connections/{id}", s.handleDeleteConnection)
	mux.HandleFunc("POST /api/connections/{id}/test", s.handleTestConnection)

	mux.HandleFunc("GET /api/schema", s.handleSchema)
	mux.HandleFunc("POST /api/query", s.handleQuery)

	mux.HandleFunc("POST /api/backup", s.handleBackup)
	mux.HandleFunc("GET /api/backups", s.handleBackups)
	mux.HandleFunc("GET /api/backups/{name}", s.handleDownload)
	mux.HandleFunc("POST /api/restore", s.handleRestore)

	mux.HandleFunc("GET /{$}", serveIndex)
	return mux
}

func main() {
	home := os.Getenv("PANEL_HOME")
	if home == "" {
		home = "/data/panel"
	}
	port := os.Getenv("PLUGIN_PORT")
	if port == "" {
		log.Fatalf("[%s] 缺少 PLUGIN_PORT（应由面板注入）", pluginName)
	}
	bind := os.Getenv("PLUGIN_BIND")
	if bind == "" {
		bind = "127.0.0.1"
	}
	srv := newServer(execRunner{}, home)
	if err := srv.ensureConfig(); err != nil {
		logf("初始化默认配置失败: %v", err)
	}
	// 明文密码在启动时就地加密：不等「用户下次点保存」，
	// 手工改过配置的机器可能一年都不会再点那次保存。
	srv.migratePlaintextPasswords()

	client := "（未检测到）"
	if p, ok := srv.run.LookPath("mysql"); ok {
		client = p
	}
	addr := net.JoinHostPort(bind, port)
	httpSrv := &http.Server{Addr: addr, Handler: srv.routes(), ReadHeaderTimeout: 10 * time.Second}
	logf("就绪: %s（面板目录: %s，mysql 客户端: %s）", addr, home, client)
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatalf("[%s] 监听失败: %v", pluginName, err)
	}
}
