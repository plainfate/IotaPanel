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

// docker 插件：用面板管理这台机器上的容器、镜像、卷、网络与 compose 项目。
//
// 设计取舍（对应 docs/M3-design.md §5）：
//   - 不引 docker/docker SDK，只走 docker CLI + `--format '{{json .}}'`：
//     依赖树小、不用跟着 SDK 升级修 CVE，代价是要自己解析输出（parse* 那一层单测覆盖）；
//   - 每条命令都先 plan*() 生成参数再交给 runner：参数可预览、可单测，执行可整体替换；
//   - 全程 exec.Command 传参数数组，任何用户输入都不拼进 shell 字符串；
//   - 不提供 docker system prune / 一键清理：清理只能逐条删除，且删除必须输入目标名；
//   - 长耗时命令（拉镜像、compose up）走后台任务 + 轮询，否则会被面板网关的 30 秒首字节超时掐断。
package main

import (
	"context"
	"embed"
	"encoding/json"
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
	pluginName    = "docker"
	auditFileName = "audit.jsonl"

	// defaultTail / maxTail 是日志接口的默认行数与上限：
	// 行数限制是第一道闸，字节上限（maxLogBytes）是第二道，两者都要。
	defaultTail = 200
	maxTail     = 2000
)

// home 是面板目录（PANEL_HOME）。生产里启动时设一次就再不改，但测试会临时替换它，
// 而审计是在**后台任务协程**里写的（jobs.go 的 st.start 起了 goroutine）——
// 「写 home」与「读 home」必须互斥，否则测试结束时的 Cleanup 会和一个还没跑完的
// compose 任务撞上。CI 的 `go test -race` 就是这么抓到这条 data race 的。
var (
	homeMu sync.RWMutex
	home   = os.Getenv("PANEL_HOME")
)

// panelHome 返回当前面板目录（并发安全）。
func panelHome() string {
	homeMu.RLock()
	defer homeMu.RUnlock()
	return home
}

// setPanelHome 改面板目录并返回旧值；只该在启动或测试里调用。
func setPanelHome(dir string) string {
	homeMu.Lock()
	defer homeMu.Unlock()
	old := home
	home = dir
	return old
}

// server 是插件的全部状态。
//
// mu 串行化「读列表 → 校验确认 → 执行」这一整段：两个页面同时点删除时，
// 后一个不应该在前一个删完之后还按旧结果执行。
type server struct {
	mu         sync.Mutex
	run        runner
	composeDir string // $PANEL_HOME/compose；空表示面板没配 PANEL_HOME
	jobs       *jobStore

	probeMu     sync.Mutex
	probeAt     time.Time
	probeVer    string
	probeOK     bool
	probeReason string
}

// ---------- 输出与审计 ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeText(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// auditIP 追加一行审计日志（格式见设计稿 §1.2）。
// 审计写失败绝不影响主流程，但会打到插件日志里——面板的核心承诺是「操作有记录」。
func auditIP(ip, action, level, target, result, detail string) {
	// 只读一次 home（经锁）：分两次读的话，两次之间被别人改掉就会得到一个相对路径，
	// 结果是在进程当前目录里凭空冒出一个 logs/（测试里真撞到过）；
	// 而这里通常跑在后台任务协程里，读必须与「测试替换 home」互斥。
	root := panelHome()
	if root == "" {
		return
	}
	dir := filepath.Join(root, "logs")
	rec := map[string]any{
		"ts":     time.Now().Format(time.RFC3339),
		"plugin": pluginName,
		"action": action,
		"level":  level,
		"target": target,
		"result": result,
		"detail": detail,
		"actor":  "panel-user",
		"ip":     ip,
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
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

func audit(r *http.Request, action, level, target, result, detail string) {
	auditIP(clientIP(r), action, level, target, result, detail)
}

// clientIP 取请求来源地址（面板网关会注入 X-Forwarded-For），只用于审计留痕。
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ---------- 可用性探测（缓存 30 秒） ----------

func (s *server) probe(ctx context.Context) (version string, ok bool, reason string) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if !s.probeAt.IsZero() && time.Since(s.probeAt) < probeTTL {
		return s.probeVer, s.probeOK, s.probeReason
	}
	cctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := s.run.Run(cctx, planVersion())
	s.probeAt = time.Now()
	if err != nil {
		s.probeOK, s.probeVer, s.probeReason = false, "", dockerUnavailableReason(err)
		return "", false, s.probeReason
	}
	s.probeOK = true
	s.probeVer = strings.TrimSpace(out)
	if s.probeVer == "" {
		s.probeVer = "版本未知"
	}
	s.probeReason = ""
	return s.probeVer, true, ""
}

// requireDocker 在写操作前把关：docker 不可用时直接 503 并说清原因。
func (s *server) requireDocker(w http.ResponseWriter, r *http.Request) bool {
	if _, ok, reason := s.probe(r.Context()); !ok {
		writeErr(w, http.StatusServiceUnavailable, reason)
		return false
	}
	return true
}

// findContainer 在 `docker ps --all` 的结果里按完整 ID / ID 前缀 / 名字找容器。
// 统一换算成完整 ID 再执行命令：用户手上可能是截断 ID 或名字，混着用会撞名。
func (s *server) findContainer(ctx context.Context, ref string) (Container, error) {
	out, err := s.run.Run(ctx, planPS(true))
	if err != nil {
		return Container{}, err
	}
	list, err := parseContainers(out)
	if err != nil {
		return Container{}, err
	}
	for _, c := range list {
		if c.ID == ref || c.Name == ref || strings.HasPrefix(c.ID, ref) {
			return c, nil
		}
	}
	return Container{}, errNotFound
}

// ---------- 只读接口 ----------

// dockerInfo 是顶部概览栏的数据。
type dockerInfo struct {
	Supported  bool      `json:"supported"`
	Reason     string    `json:"reason,omitempty"`
	Version    string    `json:"version"`
	Containers int       `json:"containers"`
	Running    int       `json:"running"`
	Images     int       `json:"images"`
	DiskUsage  string    `json:"disk_usage"`
	DiskBytes  int64     `json:"disk_bytes"`
	DiskRows   []DiskRow `json:"disk_rows,omitempty"`
	Warnings   []string  `json:"warnings,omitempty"`
}

func (s *server) handleInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ver, ok, reason := s.probe(ctx)
	info := dockerInfo{Supported: ok, Version: ver, Reason: reason, DiskRows: []DiskRow{}}
	if !ok {
		writeJSON(w, http.StatusOK, info)
		return
	}
	if out, err := s.run.Run(ctx, planPS(true)); err != nil {
		info.Warnings = append(info.Warnings, "读容器数失败："+err.Error())
	} else if list, err := parseContainers(out); err != nil {
		info.Warnings = append(info.Warnings, err.Error())
	} else {
		info.Containers = len(list)
		for _, c := range list {
			if c.running() {
				info.Running++
			}
		}
	}
	if out, err := s.run.Run(ctx, planImages()); err != nil {
		info.Warnings = append(info.Warnings, "读镜像数失败："+err.Error())
	} else if imgs, err := parseImages(out); err != nil {
		info.Warnings = append(info.Warnings, err.Error())
	} else {
		info.Images = len(imgs)
	}
	// 磁盘占用单独兜底：docker system df 在某些存储驱动上会失败或很慢，不能因此让整页报错
	if out, err := s.run.Run(ctx, planDiskUsage()); err != nil {
		info.Warnings = append(info.Warnings, "读磁盘占用失败："+err.Error())
	} else if rows, total, err := parseDiskUsage(out); err != nil {
		info.Warnings = append(info.Warnings, err.Error())
	} else {
		info.DiskRows = rows
		info.DiskBytes = total
		info.DiskUsage = formatBytes(total)
	}
	writeJSON(w, http.StatusOK, info)
}

// ---------- 容器写操作 ----------

// ---------- 镜像 ----------

// ---------- 卷 ----------

// ---------- compose ----------

func (s *server) handleJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobs.get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "找不到这个任务（可能已经过期了，刷新页面重新操作）")
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// ---------- 命令预览 ----------

// ---------- 页面与路由 ----------

// serveIndex 输出插件页面（web/ 目录编译期内嵌，不需要额外静态文件）。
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

// routes 抽成方法是为了让测试能直接打 HTTP 层（httptest，不必起真实端口）。
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", s.handleInfo)
	mux.HandleFunc("GET /api/containers", s.handleContainers)
	mux.HandleFunc("GET /api/containers/{id}", s.handleContainerDetail)
	mux.HandleFunc("GET /api/containers/{id}/logs", s.handleContainerLogs)
	mux.HandleFunc("POST /api/containers/{id}/{action}", s.handleContainerAction)
	mux.HandleFunc("DELETE /api/containers/{id}", s.handleContainerDelete)
	mux.HandleFunc("GET /api/images", s.handleImages)
	mux.HandleFunc("POST /api/images/pull", s.handleImagePull)
	mux.HandleFunc("DELETE /api/images/{id}", s.handleImageDelete)
	mux.HandleFunc("GET /api/volumes", s.handleVolumes)
	mux.HandleFunc("DELETE /api/volumes/{name}", s.handleVolumeDelete)
	mux.HandleFunc("GET /api/networks", s.handleNetworks)
	mux.HandleFunc("GET /api/compose", s.handleComposeList)
	mux.HandleFunc("POST /api/compose/{project}/{action}", s.handleComposeAction)
	mux.HandleFunc("GET /api/jobs/{id}", s.handleJob)
	mux.HandleFunc("GET /api/plan", s.handlePlan)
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
	path, _ := exec.LookPath("docker")
	srv := &server{
		run:        execRunner{path: path},
		composeDir: composeRoot(panelHome()),
		jobs:       newJobStore(),
	}

	addr := net.JoinHostPort(bind, port)
	httpSrv := &http.Server{Addr: addr, Handler: srv.routes(), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("[%s] 就绪: %s（docker: %q，compose 探测中，compose 目录: %s，面板目录: %s）",
		pluginName, addr, path, srv.composeDir, panelHome())
	// compose 形态异步探测：老发行版只有 Python 版 docker-compose，它的 `version`
	// 启动就要几秒（本机实测约 3.8s），串行放在监听前会拖过面板 6 秒的冷启动就绪窗口，
	// 导致整个插件被判启动失败。先监听、再探测，探测完成前按 v2 处理。
	go func() {
		kind, v1 := detectCompose(path)
		setComposeCmd(kind, v1)
		composeHow := "docker compose"
		if kind == composeV1 {
			composeHow = v1
		}
		log.Printf("[%s] compose 形态已确定: %s", pluginName, composeHow)
	}()
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatalf("[%s] 监听失败: %v", pluginName, err)
	}
}
