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

//go:build linux

package plugin

import (
	"net/http"
	"os"
	"strings"
	"syscall"
)

// handleDisks 列出真实磁盘/挂载点及使用率（读取 /proc/mounts + statfs）。
// 外接 U 盘/移动硬盘挂载后即可在此显示并一键进入。
func handleDisks(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		writeErr(w, err)
		return
	}
	seen := map[string]bool{}
	out := []diskInfo{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		dev, mp, fstype := fields[0], fields[1], fields[2]
		// 只统计真实设备与根级别挂载，跳过 proc/sysfs/tmpfs 等伪文件系统
		if !strings.HasPrefix(dev, "/dev/") && !strings.HasPrefix(fstype, "nfs") &&
			!strings.HasPrefix(fstype, "cifs") && !strings.HasPrefix(fstype, "zfs") {
			continue
		}
		if strings.HasPrefix(fstype, "fuse.") || fstype == "squashfs" {
			continue
		}
		if seen[mp] {
			continue
		}
		seen[mp] = true
		var st syscall.Statfs_t
		if err := syscall.Statfs(mp, &st); err != nil {
			continue
		}
		bsize := uint64(st.Bsize)
		total := st.Blocks * bsize
		free := st.Bavail * bsize
		used := total - free
		percent := 0.0
		if total > 0 {
			percent = float64(used) / float64(total) * 100
		}
		out = append(out, diskInfo{
			Mountpoint: mp, Device: dev, FSType: fstype,
			Total: total, Used: used, Free: free, Percent: percent,
		})
	}
	writeJSON(w, map[string]any{"disks": out})
}
