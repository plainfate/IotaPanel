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
)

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
	if err := os.Chmod(tmpName, mode); err != nil && runtime.GOOS != "windows" {
		log.Printf("[file-manager] 设置文件权限失败（%s）: %v", p, err)
	}
	if err := os.Rename(tmpName, p); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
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
