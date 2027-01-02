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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// handleInfo 返回根目录与平台信息（前端标题栏展示）。
func handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"root":     root,
		"sep":      string(filepath.Separator),
		"platform": runtime.GOOS,
	})
}

// GET /api/list?path=... 返回目录下的条目列表
func handleList(w http.ResponseWriter, r *http.Request) {
	relPath := r.URL.Query().Get("path")
	dir, err := resolve(relPath)
	if err != nil {
		writeErr(w, err)
		return
	}
	// 列举同样用真实路径：否则 resolve 之后被换成根外软链，会把根外目录列出来
	if dir, err = verifyWithin(dir); err != nil {
		writeErr(w, err)
		return
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		writeErr(w, err)
		return
	}
	entries := make([]entry, 0, len(items))
	for _, it := range items {
		info, err := it.Info()
		if err != nil {
			continue // 读取失败的条目（权限/已删除）跳过，不影响整页
		}
		entries = append(entries, entry{
			Name:  it.Name(),
			Dir:   it.IsDir(),
			Link:  it.Type()&fs.ModeSymlink != 0,
			Size:  info.Size(),
			Mode:  info.Mode().String(),
			Owner: fileOwner(info),
			Mtime: info.ModTime().Format("2006-01-02 15:04"),
		})
	}
	// 目录在前，按名称排序
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Dir != entries[j].Dir {
			return entries[i].Dir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	truncated := false
	if len(entries) > maxListEntries {
		entries = entries[:maxListEntries]
		truncated = true
	}
	writeJSON(w, map[string]any{
		"path": relPath, "root": root, "entries": entries, "truncated": truncated,
	})
}

// GET /api/read?path=... 读取文本文件内容（限制 2MB，二进制返回错误）
func handleRead(w http.ResponseWriter, r *http.Request) {
	p, err := resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	// 用重新解析过的真实路径读：resolve 的结果只是「字符串上」在根内
	target, err := verifyWithin(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		writeErr(w, err)
		return
	}
	if info.IsDir() {
		writeErr(w, errors.New("目录不支持在线查看"))
		return
	}
	if info.Size() > maxEditSize {
		writeErr(w, fmt.Errorf("文件过大（超过 %dMB），请使用下载", maxEditSize>>20))
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		writeErr(w, err)
		return
	}
	// 简单二进制检测：前 8KB 出现 NUL 字节视为二进制
	head := data
	if len(head) > 8192 {
		head = head[:8192]
	}
	if strings.ContainsRune(string(head), 0) {
		writeErr(w, errors.New("二进制文件不支持在线编辑，请使用下载"))
		return
	}
	writeJSON(w, map[string]any{"content": string(data), "size": info.Size(), "encoding": "utf-8"})
}

// POST /api/write  {"path": "...", "content": "..."} 保存文本文件（保留原权限，原子写入）
func handleWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, err)
		return
	}
	if len(req.Content) > maxEditSize {
		writeErr(w, fmt.Errorf("内容过大（超过 %dMB）", maxEditSize>>20))
		return
	}
	p, err := resolve(req.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if info, err := os.Stat(p); err == nil && info.IsDir() {
		writeErr(w, errors.New("目标是目录，无法写入"))
		return
	}
	// 写入是破坏性操作：resolve 到落盘之间路径可能被换成根外软链，这里再校验一次
	target, err := verifyWithin(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	// 只保留 rwx 位：避免把 SUID/SGID 位一路复制下去（提权面）
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	if err := writeFileAtomic(target, []byte(req.Content), mode); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "size": len(req.Content)})
}

// GET /api/download?path=... 下载文件
func handleDownload(w http.ResponseWriter, r *http.Request) {
	p, err := resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, err)
		return
	}
	target, err := verifyWithin(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeErr(w, err)
		return
	}
	if info.IsDir() {
		writeErr(w, errors.New("不支持下载目录"))
		return
	}
	// RFC 5987：filename* 用 UTF-8 百分号编码，中文名在主流浏览器均正常
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename*=UTF-8''%s", urlEncode(filepath.Base(target))))
	// ServeContent 自动处理 Range（断点续传）与 If-Modified-Since
	http.ServeContent(w, r, filepath.Base(target), info.ModTime(), f)
}

// POST /api/upload  multipart 流式上传（字段 path=目标目录，file=文件内容，可多文件）
//
// 为什么用 MultipartReader 而不是 ParseMultipartForm：
// 后者会把整个请求先缓冲（内存 + 临时文件），大文件上传时内存与磁盘双份占用，
// 且默认 32MB 上限会让稍大的文件直接失败。流式处理边收边写，内存恒定。
func handleUpload(w http.ResponseWriter, r *http.Request) {
	// 目标目录：优先表单字段/查询参数，缺省为根
	target := r.URL.Query().Get("path")
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, fmt.Errorf("上传数据格式错误: %w", err))
		return
	}
	saved := []string{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeErr(w, fmt.Errorf("读取上传数据失败: %w", err))
			return
		}
		name := part.FormName()
		switch name {
		case "path":
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			target = string(b)
			part.Close()
			continue
		case "file":
			// 继续往下处理
		default:
			part.Close()
			continue
		}
		dir, err := resolve(target)
		if err != nil {
			part.Close()
			writeErr(w, err)
			return
		}
		// 上传会在这目录里建临时文件并改名，属于写入：落盘前用真实路径再校验一次
		if dir, err = verifyWithin(dir); err != nil {
			part.Close()
			writeErr(w, err)
			return
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			part.Close()
			writeErr(w, errors.New("目标目录不存在"))
			return
		}
		base := filepath.Base(part.FileName())
		if !validName(base) || base == "." || base == string(filepath.Separator) {
			part.Close()
			writeErr(w, fmt.Errorf("文件名不合法: %s", part.FileName()))
			return
		}
		dst := filepath.Join(dir, base)
		// 临时文件 + 原子改名：上传中断不会留下半截文件覆盖原文件
		tmp, err := os.CreateTemp(dir, ".fm-upload-*")
		if err != nil {
			part.Close()
			writeErr(w, err)
			return
		}
		n, cpErr := io.Copy(tmp, part)
		part.Close()
		if cpErr != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			writeErr(w, fmt.Errorf("写入失败: %w", cpErr))
			return
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			writeErr(w, err)
			return
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmp.Name())
			writeErr(w, err)
			return
		}
		if err := os.Chmod(tmp.Name(), 0o644); err != nil {
			log.Printf("[file-manager] 设置上传文件权限失败（%s）: %v", dst, err)
		}
		if err := os.Rename(tmp.Name(), dst); err != nil {
			os.Remove(tmp.Name())
			writeErr(w, err)
			return
		}
		saved = append(saved, base)
		log.Printf("[file-manager] 上传完成 %s (%d 字节)", dst, n)
	}
	if len(saved) == 0 {
		writeErr(w, errors.New("没有收到文件"))
		return
	}
	writeJSON(w, map[string]any{"ok": true, "files": saved})
}

// POST /api/mkdir  {"path": "/foo/bar"} 递归新建目录
func handleMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := resolve(req.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if p, err = verifyWithin(p); err != nil {
		writeErr(w, err)
		return
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// POST /api/rename  {"path": "...", "new_name": "..."} 重命名（同一目录内）
func handleRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		NewName string `json:"new_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, err)
		return
	}
	if !validName(req.NewName) {
		writeErr(w, errors.New("非法的新名称"))
		return
	}
	p, err := resolve(req.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if isRoot(p) {
		writeErr(w, errors.New("不能重命名根目录"))
		return
	}
	// 源与目标都要复核：源被换成根外软链则读取越界，目标目录被换则写入越界
	if p, err = verifyWithin(p); err != nil {
		writeErr(w, err)
		return
	}
	dst, err := verifyWithin(filepath.Join(filepath.Dir(p), req.NewName))
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := os.Rename(p, dst); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// POST /api/delete  {"path": "..."} 删除文件或目录
func handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := resolve(req.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	if isRoot(p) {
		writeErr(w, errors.New("不能删除根目录"))
		return
	}
	// 最后一道闸：用真实路径再确认仍在根内，避免 resolve 之后被换成根外软链
	if p, err = verifyWithin(p); err != nil {
		writeErr(w, err)
		return
	}
	if err := os.RemoveAll(p); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// POST /api/delete-batch  {"paths": ["a","b"]} 批量删除（跳过根目录与非法项）
func handleDeleteAll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, err)
		return
	}
	deleted, failed := []string{}, []string{}
	for _, rel := range req.Paths {
		p, err := resolve(rel)
		if err != nil || isRoot(p) {
			failed = append(failed, rel)
			continue
		}
		if p, err = verifyWithin(p); err != nil {
			failed = append(failed, rel)
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			failed = append(failed, rel)
			continue
		}
		deleted = append(deleted, rel)
	}
	writeJSON(w, map[string]any{"ok": len(failed) == 0, "deleted": deleted, "failed": failed})
}

// POST /api/copy  {"paths": ["a","b"], "dest": "/target"} 复制到目标目录
func handleCopy(w http.ResponseWriter, r *http.Request) {
	doTransfer(w, r, false)
}

// POST /api/move  {"paths": ["a","b"], "dest": "/target"} 移动到目标目录
func handleMove(w http.ResponseWriter, r *http.Request) {
	doTransfer(w, r, true)
}
