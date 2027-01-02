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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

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
