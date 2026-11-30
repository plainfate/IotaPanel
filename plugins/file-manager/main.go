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
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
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

// resolve 把请求中的相对路径规整为根目录内的绝对路径。
//
// 三重防护：
//  1. filepath.Join 先做词法清理（吃掉 ../ 与多余分隔符）；
//  2. filepath.Rel 校验结果仍在根目录之内；
//  3. 解析符号链接后再校验一次——否则根目录内的一个软链就能读写根外任意文件，
//     FM_ROOT 形同虚设。目标尚不存在时（新建文件）改校验其父目录。
//
// 只读路径用它的返回值即可；破坏性操作（删除/重命名/复制/移动/写入）必须在执行前
// 再过一次 verifyWithin——这里校验完到真正动盘之间，路径仍可能被换成根外软链。
func resolve(p string) (string, error) {
	if p == "" {
		p = string(filepath.Separator)
	}
	abs, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(p)))
	if err != nil {
		return "", err
	}
	realRootPath, err := realRoot()
	if err != nil {
		return "", err
	}
	// 目标存在则解析自身；不存在则解析父目录，再拼回文件名
	real := abs
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		real = r
	} else if r, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		real = filepath.Join(r, filepath.Base(abs))
	}
	if !within(realRootPath, real) {
		return "", errOutOfRange
	}
	return abs, nil
}

// realRoot 返回根目录解析符号链接后的真实路径（FM_ROOT 自身也可能是一个软链）。
func realRoot() (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(rootAbs); err == nil {
		return r, nil
	}
	return rootAbs, nil
}

// realPath 解析 p 的真实路径：已存在的部分逐层解析符号链接，尚不存在的尾部原样拼接。
//
// 为什么不能只用 EvalSymlinks：新建文件/目录时目标本身还不存在，EvalSymlinks 直接报
// ErrNotExist，调用方只能退化成「不校验」——那正是越界的入口。
func realPath(p string) (string, error) {
	cur := filepath.Clean(p)
	tail := ""
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if tail == "" {
				return r, nil
			}
			return filepath.Join(r, tail), nil
		}
		// 权限不足之类的错误不能当作「不存在」而放行
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// 一路退到卷根仍解析不出来，按越界处理（失败即拒）
			return "", errOutOfRange
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}

// verifyWithin 在真正动盘之前再确认一次路径仍在根目录内，并返回「可直接落盘的真实路径」。
//
// 为什么 resolve 之后还要再查一次：resolve 与真正的 RemoveAll/Rename/写入之间存在时间差，
// 攻击者（或并发脚本）可以在这段时间把根内某一层目录换成指向根外的符号链接（TOCTOU），
// 此时 resolve 返回的 abs 字符串「看起来」仍在根内，但内核会顺着链接打到根外。
// 这里重新解析父目录的真实路径并把操作落到真实路径上，不再使用可能过期的 abs。
//
// 末级分量单独处理：操作对象是目录项本身（删除/重命名一个链接只动链接、不动目标），
// 但如果该链接指向根外则直接拒绝——与 resolve 对软链的口径保持一致。
func verifyWithin(p string) (string, error) {
	rr, err := realRoot()
	if err != nil {
		return "", err
	}
	parent, err := realPath(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	target := filepath.Join(parent, filepath.Base(p))
	if !within(rr, target) {
		return "", errOutOfRange
	}
	if fi, lerr := os.Lstat(target); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if real, rerr := filepath.EvalSymlinks(target); rerr == nil && !within(rr, real) {
			return "", errOutOfRange
		}
	}
	return target, nil
}

// within 判断 target 是否位于 root 之内（含相等）。
func within(rootDir, target string) bool {
	rel, err := filepath.Rel(rootDir, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

// validName 校验单层文件名：不允许分隔符与 . / ..
func validName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return false
	}
	// Windows 保留字符
	if runtime.GOOS == "windows" && strings.ContainsAny(name, `<>:"|?*`) {
		return false
	}
	return true
}

// ---------- API ----------

type entry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Link  bool   `json:"link"` // 符号链接（前端加以区分显示）
	Size  int64  `json:"size"`
	Mode  string `json:"mode"`
	Owner string `json:"owner"` // 属主:属组（Windows 显示 "-"，平台相关见 stat_*.go）
	Mtime string `json:"mtime"`
}

// diskInfo 描述一个挂载点/卷（各平台实现见 disks_*.go）。
type diskInfo struct {
	Mountpoint string  `json:"mountpoint"`
	Device     string  `json:"device"`
	FSType     string  `json:"fstype"`
	Total      uint64  `json:"total"`
	Used       uint64  `json:"used"`
	Free       uint64  `json:"free"`
	Percent    float64 `json:"percent"`
}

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

// writeFileAtomic 先写同目录临时文件再改名替换，
// 避免写到一半失败（磁盘满、断电、进程被杀）留下半截文件。
func writeFileAtomic(p string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(p)
	tmp, err := os.CreateTemp(dir, ".fm-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	// Windows 上 Chmod 只影响只读位，失败不影响后续改名，故不视为致命错误
	_ = os.Chmod(tmpName, mode)
	if err := os.Rename(tmpName, p); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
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
		_ = os.Chmod(tmp.Name(), 0o644)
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

// transferReq 是复制/移动共用的请求体。
type transferReq struct {
	Paths []string `json:"paths"`
	Dest  string   `json:"dest"`
}

// doTransfer 执行批量复制/移动。move 以参数传入（不可用包级变量：
// HTTP 处理器天然并发，共享状态会让并发请求互相串改操作类型）。
func doTransfer(w http.ResponseWriter, r *http.Request, move bool) {
	var req transferReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, err)
		return
	}
	if len(req.Paths) == 0 {
		writeErr(w, errors.New("未选择任何条目"))
		return
	}
	dest, err := resolve(req.Dest)
	if err != nil {
		writeErr(w, err)
		return
	}
	if dest, err = verifyWithin(dest); err != nil {
		writeErr(w, err)
		return
	}
	if st, err := os.Stat(dest); err != nil || !st.IsDir() {
		writeErr(w, errors.New("目标目录不存在"))
		return
	}
	done, failed, skipped := []string{}, []string{}, []string{}
	for _, rel := range req.Paths {
		src, err := resolve(rel)
		if err != nil || isRoot(src) {
			failed = append(failed, rel)
			continue
		}
		// 复制/移动全程都在这两个路径上做真实的读写与删除，落盘前必须复核一次：
		// resolve 只保证「校验那一刻」在根内，之后目录被换成软链就会把操作带到根外。
		if src, err = verifyWithin(src); err != nil {
			log.Printf("[file-manager] 源路径复核不通过 %s: %v", rel, err)
			failed = append(failed, rel)
			continue
		}
		target := filepath.Join(dest, filepath.Base(src))
		if target == src {
			failed = append(failed, rel) // 目标即自身
			continue
		}
		if target, err = verifyWithin(target); err != nil {
			log.Printf("[file-manager] 目标路径复核不通过 %s: %v", target, err)
			failed = append(failed, rel)
			continue
		}
		var sk []string
		if move {
			err = os.Rename(src, target)
			if err != nil {
				// 跨设备移动：退化为「复制 + 删除」
				if sk, err = copyPath(src, target); err == nil {
					err = os.RemoveAll(src)
				}
			}
		} else {
			sk, err = copyPath(src, target)
		}
		// 被跳过的符号链接汇总返回给前端：静默跳过会让用户以为链接内容也复制过去了
		skipped = append(skipped, sk...)
		if len(sk) > 0 {
			log.Printf("[file-manager] 跳过 %d 个符号链接（不跟随复制）: %v", len(sk), sk)
		}
		if err != nil {
			action := "复制"
			if move {
				action = "移动"
			}
			log.Printf("[file-manager] %s失败 %s -> %s: %v", action, src, target, err)
			failed = append(failed, rel)
			continue
		}
		done = append(done, rel)
	}
	writeJSON(w, map[string]any{"ok": len(failed) == 0, "done": done, "failed": failed, "skipped": skipped})
}

// copyPath 递归复制文件或目录（保留权限位），并把跳过的符号链接汇总返回。
//
// 为什么绝不跟随符号链接：根目录里放一个指向 /etc 的软链，跟随复制就等于把系统文件
// 读出来写进目标目录——FM_ROOT 的读写边界被一条链接整体绕过，且复制结果是一堆普通文件，
// 用户根本看不出它是链接内容。所以遇到链接只记录、不打开、不复制。
// （复制链接本身也不合适：目标路径常在不同目录层级，复制出的相对链接会指向别处。）
func copyPath(src, dst string) (skipped []string, err error) {
	// 必须用 Lstat：Stat 会跟随链接，看不出这一条本身是不是链接
	info, err := os.Lstat(src)
	if err != nil {
		return nil, err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return []string{src}, nil
	case info.IsDir():
		// 往下走目录分支
	case info.Mode().IsRegular():
		if info.Size() > maxCopyBytes {
			return nil, fmt.Errorf("文件过大（超过 %dGB）", maxCopyBytes>>30)
		}
		if err := copyFile(src, dst, info.Mode().Perm()); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		// 其余类型一律跳过：Unix 的 FIFO/socket/设备文件（打开 FIFO 会把请求挂死），
		// 以及 Windows 的 junction 等重解析点——它们的 Lstat 结果既不是目录也不是普通文件
		// （Go 只在 IO_REPARSE_TAG_SYMLINK 上置 ModeSymlink，junction 看不出来），
		// 若按文件去复制只会在 io.Copy 阶段报一个莫名的错，不如明确跳过并告知。
		return []string{src}, nil
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()|0o700); err != nil {
		return nil, err
	}
	// ReadDir 返回的是 Lstat 语义的条目类型（不跟随链接），递归时再判一次更保险
	children, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}
	for _, c := range children {
		sk, err := copyPath(filepath.Join(src, c.Name()), filepath.Join(dst, c.Name()))
		skipped = append(skipped, sk...)
		if err != nil {
			return skipped, err
		}
	}
	return skipped, nil
}

// copyFile 复制单个文件（流式，内存恒定）。
//
// 两端都用 O_NOFOLLOW（Unix 生效，Windows 退化为普通 open，差异见 nofollow_*.go）：
// copyPath 的 Lstat 与这里的 open 之间仍有时间差，中间被换成指向根外的软链时，
// 不跟随才能保证「要么复制刚检查的那个文件，要么失败」。
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.OpenFile(src, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|oNoFollow, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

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
