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

func (s *server) handleContainers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "containers": []any{}})
		return
	}
	all := r.URL.Query().Get("all") == "1"
	out, err := s.run.Run(ctx, planPS(all))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取容器列表失败："+err.Error())
		return
	}
	list, err := parseContainers(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	running := 0
	for _, c := range list {
		if c.running() {
			running++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported":  true,
		"all":        all,
		"containers": list,
		"stats":      map[string]int{"total": len(list), "running": running},
	})
}

func (s *server) handleContainerDetail(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	argv, err := planInspect(ref)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := s.run.Run(r.Context(), argv)
	if err != nil {
		if errors.Is(err, errNoSuchContainer) {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	d, err := parseInspect(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "container": d})
}

// handleContainerLogs 返回纯文本日志（尾部读取 + 512KB 上限）。
// 用 text/plain 而不是包一层 JSON：日志里的换行、引号、控制字符不该再被转义一次。
func (s *server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	tail := defaultTail
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= maxTail {
			tail = n
		}
	}
	argv, err := planLogs(ref, tail)
	if err != nil {
		writeText(w, http.StatusBadRequest, "读取日志失败："+err.Error())
		return
	}
	out, err := s.run.Run(r.Context(), argv)
	if err != nil {
		if errors.Is(err, errNoSuchContainer) {
			writeText(w, http.StatusNotFound, err.Error())
			return
		}
		writeText(w, http.StatusInternalServerError, "读取日志失败："+err.Error())
		return
	}
	body, truncated := capTail(out, maxLogBytes)
	if strings.TrimSpace(body) == "" {
		body = "（这个容器暂时没有输出）"
	}
	if truncated {
		w.Header().Set("X-Logs-Truncated", "1")
	}
	writeText(w, http.StatusOK, body)
}

func (s *server) handleImages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "images": []any{}})
		return
	}
	out, err := s.run.Run(ctx, planImages())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取镜像列表失败："+err.Error())
		return
	}
	list, err := parseImages(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	dangling, size := 0, int64(0)
	for _, img := range list {
		if img.Dangling {
			dangling++
		}
		if n, ok := parseSize(img.Size); ok {
			size += n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"supported": true,
		"images":    list,
		"stats":     map[string]any{"total": len(list), "dangling": dangling, "size": formatBytes(size)},
	})
}

func (s *server) handleVolumes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "volumes": []any{}})
		return
	}
	out, err := s.run.Run(ctx, planVolumes())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取卷列表失败："+err.Error())
		return
	}
	list, err := parseVolumes(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	res := map[string]any{"supported": true, "volumes": list}
	// 「哪些卷在用」要靠容器列表倒推；这一步失败不该让卷列表整个打不开，
	// 只是把 in_use 全部标成 false 并附带说明（删除时后端还会再校验一次）。
	if ps, err := s.run.Run(ctx, planPS(true)); err != nil {
		res["note"] = "读取容器列表失败，卷的「是否在用」不可信：" + err.Error()
	} else if cs, err := parseContainers(ps); err == nil {
		used := usedVolumes(cs)
		inUse := 0
		for i := range list {
			list[i].InUse = used[list[i].Name]
			if list[i].InUse {
				inUse++
			}
		}
		res["volumes"] = list
		res["stats"] = map[string]int{"total": len(list), "in_use": inUse}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleNetworks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok, reason := s.probe(ctx); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "networks": []any{}})
		return
	}
	out, err := s.run.Run(ctx, planNetworks())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取网络列表失败："+err.Error())
		return
	}
	list, err := parseNetworks(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 网络上有几个容器同样从容器列表倒推（network ls 不给这个信息）
	if ps, err := s.run.Run(ctx, planPS(true)); err == nil {
		if cs, err := parseContainers(ps); err == nil {
			counts := networksInUse(cs)
			for i := range list {
				list[i].Containers = counts[list[i].Name]
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "networks": list})
}

// ---------- 容器写操作 ----------

func (s *server) handleContainerAction(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	action := r.PathValue("action")
	switch action {
	case "start", "stop", "restart":
	default:
		writeErr(w, http.StatusNotFound, "不支持的操作："+action)
		return
	}
	if _, err := validContainerRef(ref); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	ctx := r.Context()
	c, err := s.findContainer(ctx, ref)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeErr(w, http.StatusNotFound, "找不到这个容器（可能已经被删掉了，刷新一下）")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 先看状态再动手：对已经在跑的容器再点「启动」不该报错，而该告诉用户它本来就在跑
	switch {
	case action == "start" && c.running():
		writeErr(w, http.StatusConflict, "这个容器已经在运行了，不需要启动。")
		return
	case action == "stop" && !c.running():
		writeErr(w, http.StatusConflict, "这个容器已经是停止状态了。")
		return
	}
	argv, err := planContainerAction(action, c.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "container."+action, "write", c.Name, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "container."+action, "write", c.Name, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"name":     c.Name,
		"action":   action,
		"commands": []string{displayCommand(argv)},
	})
}

// handleContainerDelete 删除容器：必须把容器名原样输进来才算确认。
// 这一条是设计稿 §5.3 的硬要求，也是「误点一次就少一个生产容器」的唯一防线。
func (s *server) handleContainerDelete(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	if _, err := validContainerRef(ref); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := r.Context()
	c, err := s.findContainer(ctx, ref)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeErr(w, http.StatusNotFound, "找不到这个容器（可能已经被删掉了，刷新一下）")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	confirm := r.URL.Query().Get("confirm")
	if confirm == "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("删除容器需要输入容器名确认（请输入「%s」）", c.Name))
		return
	}
	if confirm != c.Name {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("确认的容器名不对：要删除「%s」得原样输入这个名字", c.Name))
		return
	}
	argv, err := planRemoveContainer(c.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "container.rm", "destructive", c.Name, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "container.rm", "destructive", c.Name, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": c.Name, "commands": []string{displayCommand(argv)}})
}

// ---------- 镜像 ----------

// handleImagePull 只负责起任务：拉取镜像可能几分钟，同步返回一定被网关超时掐断。
func (s *server) handleImagePull(w http.ResponseWriter, r *http.Request) {
	if !s.requireDocker(w, r) {
		return
	}
	var req struct {
		Ref string `json:"ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ref, err := validImageRef(req.Ref)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	argv, err := planPull(ref)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	j := s.jobs.start("image.pull", ref, clientIP(r), "image.pull", "write", pullTimeout,
		func(ctx context.Context) (string, error) {
			return s.run.Run(ctx, argv)
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"job_id":      j.ID,
		"ref":         ref,
		"state":       j.State,
		"timeout_sec": int(pullTimeout.Seconds()),
		"commands":    []string{displayCommand(argv)},
	})
}

// handleImageDelete 删除镜像：confirm 必须等于镜像标签（悬空镜像没有标签，用短 ID）。
func (s *server) handleImageDelete(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	if _, err := validImageRef(ref); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := r.Context()
	out, err := s.run.Run(ctx, planImages())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取镜像列表失败："+err.Error())
		return
	}
	list, err := parseImages(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var target *Image
	for i := range list {
		img := &list[i]
		if img.ID == ref || img.ShortID == ref || img.RepoTag == ref {
			target = img
			break
		}
	}
	if target == nil {
		writeErr(w, http.StatusNotFound, "找不到这个镜像（可能已经被删掉了，刷新一下）")
		return
	}
	// 悬空镜像的 repo:tag 是 <none>:<none>，让人手打这个没有意义，改用短 ID
	token := target.RepoTag
	if target.Dangling {
		token = target.ShortID
	}
	confirm := r.URL.Query().Get("confirm")
	if confirm == "" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("删除镜像需要输入确认标识（请输入「%s」）", token))
		return
	}
	if confirm != token {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("确认标识不对：要删除这个镜像得原样输入「%s」", token))
		return
	}
	argv, err := planRemoveImage(target.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "image.rm", "destructive", token, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "image.rm", "destructive", token, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": token, "commands": []string{displayCommand(argv)}})
}

// ---------- 卷 ----------

// handleVolumeDelete 只允许删「没有任何容器在用」的卷。
// 这条检查必须由面板自己做：docker volume rm 对在用卷只会报一句英文，
// 用户不知道是哪个容器占着，也不知道该先做什么。
func (s *server) handleVolumeDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	name, err := validVolumeName(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.URL.Query().Get("confirm") != "1" {
		writeErr(w, http.StatusBadRequest, "删除卷需要二次确认（confirm=1）：卷里的数据删掉就找不回来了")
		return
	}
	if !s.requireDocker(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := r.Context()
	volOut, err := s.run.Run(ctx, planVolumes())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取卷列表失败："+err.Error())
		return
	}
	vols, err := parseVolumes(volOut)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	for _, v := range vols {
		if v.Name == name {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "找不到这个卷（可能已经被删掉了，刷新一下）")
		return
	}
	psOut, err := s.run.Run(ctx, planPS(true))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取容器列表失败（没法确认这个卷是否在用）："+err.Error())
		return
	}
	cs, err := parseContainers(psOut)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if usedVolumes(cs)[name] {
		writeErr(w, http.StatusConflict, "这个卷还有容器在用，不能删除。先停止并删除那些容器，再回来删卷。")
		return
	}
	argv, err := planRemoveVolume(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.run.Run(ctx, argv); err != nil {
		audit(r, "volume.rm", "destructive", name, "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	audit(r, "volume.rm", "destructive", name, "ok", displayCommand(argv))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": name, "commands": []string{displayCommand(argv)}})
}

// ---------- compose ----------

func (s *server) handleComposeList(w http.ResponseWriter, r *http.Request) {
	if s.composeDir == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"supported": false,
			"reason":    "面板没有配置 PANEL_HOME，找不到 compose 目录",
			"projects":  []any{},
		})
		return
	}
	if _, ok, reason := s.probe(r.Context()); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "reason": reason, "projects": []any{}})
		return
	}
	projects, err := scanComposeProjects(s.composeDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取 compose 目录失败："+err.Error())
		return
	}
	ctx := r.Context()
	for i := range projects {
		p := &projects[i]
		out, err := s.run.Run(ctx, planComposePS(p.File))
		if err != nil {
			p.State = "unknown"
			p.Reason = err.Error()
			continue
		}
		total, running, err := parseComposePS(out)
		if err != nil {
			p.State = "unknown"
			p.Reason = err.Error()
			continue
		}
		p.ServicesTotal = total
		p.ServicesRunning = running
		p.State = composeState(total, running)
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "compose_dir": s.composeDir, "projects": projects})
}

// handleComposeAction 起一个后台任务执行 compose 动作。
//
// down 必须带 confirm=项目名：它会删掉这个项目下的所有容器，是设计稿里点名的破坏性操作。
// 注意 up/down 都不带 --remove-orphans、down 也不带 -v，卷一律保留。
func (s *server) handleComposeAction(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	action := r.PathValue("action")
	switch action {
	case "up", "down", "restart":
	default:
		writeErr(w, http.StatusNotFound, "不支持的 compose 操作："+action)
		return
	}
	file, err := resolveComposeProject(s.composeDir, project)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if action == "down" {
		confirm := r.URL.Query().Get("confirm")
		if confirm == "" {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("停止并删除项目需要输入项目名确认（请输入「%s」）", project))
			return
		}
		if confirm != project {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("确认的项目名不对：要停止「%s」得原样输入这个名字", project))
			return
		}
	}
	if !s.requireDocker(w, r) {
		return
	}
	argv, err := planComposeAction(file, action)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	level := "write"
	if action == "down" {
		level = "destructive"
	}
	j := s.jobs.start("compose."+action, project, clientIP(r), "compose."+action, level, composeTimeout,
		func(ctx context.Context) (string, error) {
			return s.run.Run(ctx, argv)
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"job_id":      j.ID,
		"project":     project,
		"action":      action,
		"state":       j.State,
		"timeout_sec": int(composeTimeout.Seconds()),
		"commands":    []string{displayCommand(argv)},
	})
}

func (s *server) handleJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobs.get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "找不到这个任务（可能已经过期了，刷新页面重新操作）")
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// ---------- 命令预览 ----------

var planWarnings = map[string]string{
	"container.start":   "启动后容器里的服务会开始对外提供访问。",
	"container.stop":    "这个容器现在在跑，停止后业务会中断，直到你重新启动它。",
	"container.restart": "重启期间这个容器的服务会短暂中断（通常几秒）。",
	"container.rm":      "容器会被删除，容器里没写进卷的数据会一起消失。镜像和卷不受影响。",
	"image.pull":        "会从镜像仓库下载，网速慢可能要几分钟；期间页面可以继续用。",
	"image.rmi":         "镜像会被删除；还有容器在用它时 docker 会拒绝，不会误删在用的镜像。",
	"volume.rm":         "卷里的数据会永久删除，找不回来。确认没有容器在用它。",
	"compose.up":        "会按 compose 文件把项目里还没跑的服务启动起来。",
	"compose.restart":   "项目里所有服务会重启，期间不可用。",
	"compose.down":      "会删除这个项目的所有容器和它自己的网络；卷默认保留，但服务会停。",
}

// handlePlan 返回「将要执行的命令」与风险提示，供前端确认弹窗展示（不执行任何东西）。
// 这也是「参数可预览」这条设计要求的落点：用户看到的是实际会跑的那一行。
func (s *server) handlePlan(w http.ResponseWriter, r *http.Request) {
	op := r.URL.Query().Get("op")
	target := strings.TrimSpace(r.URL.Query().Get("target"))
	var argv []string
	var err error
	switch op {
	case "container.start", "container.stop", "container.restart":
		argv, err = planContainerAction(strings.TrimPrefix(op, "container."), target)
	case "container.rm":
		argv, err = planRemoveContainer(target)
	case "image.pull":
		argv, err = planPull(target)
	case "image.rmi":
		argv, err = planRemoveImage(target)
	case "volume.rm":
		argv, err = planRemoveVolume(target)
	case "compose.up", "compose.down", "compose.restart":
		var file string
		file, err = resolveComposeProject(s.composeDir, target)
		if err == nil {
			argv, err = planComposeAction(file, strings.TrimPrefix(op, "compose."))
		}
	default:
		writeErr(w, http.StatusBadRequest, "未知操作："+op)
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"op":       op,
		"target":   target,
		"commands": []string{displayCommand(argv)},
		"warning":  planWarnings[op],
	})
}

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
