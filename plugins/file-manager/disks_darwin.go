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

//go:build darwin

package plugin

import (
	"net/http"
	"path/filepath"
	"syscall"
)

// handleDisks 列出磁盘卷：根卷 + /Volumes/* 下的外接卷。
// macOS 没有 /proc/mounts，但外接磁盘都会被系统挂到 /Volumes/<名称>，
// 故按目录枚举再 statfs，足以覆盖运维日常（U 盘、移动硬盘、DMG 卷）。
func handleDisks(w http.ResponseWriter, r *http.Request) {
	mounts := []string{"/"}
	if vols, err := filepath.Glob("/Volumes/*"); err == nil {
		mounts = append(mounts, vols...)
	}
	out := []diskInfo{}
	for _, mp := range mounts {
		var st syscall.Statfs_t
		if err := syscall.Statfs(mp, &st); err != nil {
			continue
		}
		bsize := uint64(st.Bsize)
		total := uint64(st.Blocks) * bsize
		free := uint64(st.Bavail) * bsize
		used := total - free
		percent := 0.0
		if total > 0 {
			percent = float64(used) / float64(total) * 100
		}
		out = append(out, diskInfo{
			Mountpoint: mp,
			Device:     mp, // macOS 上取设备名需 ioctl，简化以挂载点代替
			FSType:     "apfs",
			Total:      total, Used: used, Free: free, Percent: percent,
		})
	}
	writeJSON(w, map[string]any{"disks": out})
}
