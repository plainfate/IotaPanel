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

//go:build !windows

// 平台相关：Unix 系（Linux / macOS / *BSD）的磁盘容量采集。
//
// syscall.Statfs 与 syscall.Statfs_t 只有 Unix 才有，Windows 上不存在，
// 因此拆到本文件（!windows）与 stats_windows.go（windows），保证三平台均可编译。
package plugin

import "syscall"

// diskUsageOf 通过 statfs 获取指定挂载点的总容量与可用容量（字节）。
// free 取 Bavail（非特权用户可用块数），与 df 的 Avail 列一致。
func diskUsageOf(path string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err = syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}
