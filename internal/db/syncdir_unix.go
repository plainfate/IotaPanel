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

//go:build unix

package db

import "os"

// syncDir 对目录本身 fsync，把「目录项变更」（这里是 rename 产生的新文件名）刷到盘上。
//
// 为什么 rename 之后还要这一步：fsync(tmp) 只保证【数据】落盘，rename 改的是目录内容，
// 目录项还留在页缓存里；极端掉电后可能出现「新数据在盘上，但 panel.json 仍指向旧文件」
// 甚至主文件消失，所谓「原子写盘」就有了缺口。POSIX 的做法是 fsync 父目录，
// 把目录项的变更也提交下去。
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	// 关闭失败不影响已完成的 fsync，目录句柄只是用完即还
	defer f.Close()
	return f.Sync()
}
