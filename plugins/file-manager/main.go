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

// 文件管理插件。
//
// 插件是独立于面板核心的同级进程：由核心冷启动（注入 PLUGIN_PORT 等环境变量），
// 崩溃或被杀都不影响核心。
//
// 功能：目录浏览（含权限/属主）、文本文件在线查看与编辑、上传（流式，支持大文件）、
// 下载（支持 Range 断点续传）、新建目录/文件、重命名、删除、批量删除、复制、移动。
// 根目录可用 FM_ROOT 限制；默认取文件系统根（Unix 为 /，Windows 为当前盘符根）。
//
// 注意：前端页面里的 AJAX 一律使用【相对路径】api/...，
//
//	经面板网关转发后即为 /p/<插件名>/api/...（绝对路径会打到面板 404）。
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

// root 为文件浏览根目录的绝对路径，可用环境变量 FM_ROOT 覆盖。
var root string

const (
	// maxEditSize 在线编辑的单文件上限（2MB，防止误开超大文件把浏览器拖死）
	maxEditSize = 2 << 20
	// maxUploadBytes 单次上传请求体上限（16GB，够传镜像与备份）
	maxUploadBytes = 16 << 30
	// maxListEntries 单次目录列表返回的条目上限（防止 /usr/lib 这类超大目录卡死前端）
	maxListEntries = 20000
	// maxCopyBytes 复制单个文件的上限（避免误操作把几百 GB 数据拷两遍）
	maxCopyBytes = 8 << 30
)

// errOutOfRange 表示请求路径越出 FM_ROOT（含符号链接指向根外）。
var errOutOfRange = errors.New("路径越界")

func main() {
	root = cleanRoot(envOr("FM_ROOT", string(filepath.Separator)))
	port := os.Getenv("PLUGIN_PORT")
	bind := envOr("PLUGIN_BIND", "127.0.0.1")
	if port == "" {
		port = "19001" // 手动运行时使用默认端口
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handleIndex)                      // 前端页面
	mux.HandleFunc("GET /api/info", handleInfo)               // 根目录与平台信息
	mux.HandleFunc("GET /api/list", handleList)               // 目录列表
	mux.HandleFunc("GET /api/read", handleRead)               // 读取文本文件（预览/编辑）
	mux.HandleFunc("POST /api/write", handleWrite)            // 保存文本文件
	mux.HandleFunc("GET /api/download", handleDownload)       // 下载文件
	mux.HandleFunc("POST /api/upload", handleUpload)          // 上传文件（流式）
	mux.HandleFunc("POST /api/mkdir", handleMkdir)            // 新建目录
	mux.HandleFunc("POST /api/rename", handleRename)          // 重命名
	mux.HandleFunc("POST /api/delete", handleDelete)          // 删除文件/目录
	mux.HandleFunc("POST /api/delete-batch", handleDeleteAll) // 批量删除
	mux.HandleFunc("POST /api/copy", handleCopy)              // 复制到目标目录
	mux.HandleFunc("POST /api/move", handleMove)              // 移动到目标目录
	mux.HandleFunc("GET /api/disks", handleDisks)             // 挂载磁盘列表（平台实现见 disks_*.go）

	addr := bind + ":" + port
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	// 优雅退出：收到 SIGTERM（面板停止/空闲退出）时关闭 HTTP 服务
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		log.Printf("[file-manager] 收到退出信号，正在关闭")
		server.Close()
	}()

	log.Printf("[file-manager] listening on %s, root=%s", addr, root)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// cleanRoot 把配置的根目录规整为绝对路径（Windows 下 "/" 会落到当前驱动器根）。
func cleanRoot(p string) string {
	if p == "" {
		p = string(filepath.Separator)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// ---------- 前端 ----------

// handleIndex 返回内嵌的插件页面（纯 HTML/CSS/JS）
func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "页面资源缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// ---------- 路径安全 ----------

// ---------- API ----------

// isRoot 判断路径是否就是根目录本身。
func isRoot(p string) bool {
	a, err1 := filepath.Abs(p)
	b, err2 := filepath.Abs(root)
	return err1 == nil && err2 == nil && a == b
}

// ---------- 工具 ----------

// urlEncode 对文件名做 RFC 5987 百分号编码（下载响应头用）。
func urlEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

// writeErr 按错误类型映射 HTTP 状态码：
// 权限不足 403、不存在 404、越界 400，其余 500——让前端能分辨病因而不是一律「请求错误」。
func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, errOutOfRange):
		code = http.StatusBadRequest
	case errors.Is(err, fs.ErrPermission):
		code = http.StatusForbidden
	case errors.Is(err, fs.ErrNotExist):
		code = http.StatusNotFound
	case errors.Is(err, fs.ErrExist):
		code = http.StatusConflict
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
