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

//go:build windows

package plugin

import (
	"net/http"
	"syscall"
	"unsafe"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetLogicalDrives = kernel32.NewProc("GetLogicalDrives")
	procGetDiskFreeSpace = kernel32.NewProc("GetDiskFreeSpaceExW")
)

// diskFreeSpace 返回指定卷的总量、剩余量与可用量（字节）。
// GetDiskFreeSpaceExW(lpDirectoryName, lpFreeBytesAvailable, lpTotalNumberOfBytes, lpTotalNumberOfFreeBytes)
func diskFreeSpace(rootPath string) (total, free, avail uint64, err error) {
	p, werr := syscall.UTF16PtrFromString(rootPath)
	if werr != nil {
		return 0, 0, 0, werr
	}
	r1, _, e := procGetDiskFreeSpace.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&free)),
	)
	if r1 == 0 {
		return 0, 0, 0, e
	}
	return total, free, avail, nil
}

// handleDisks 枚举 Windows 逻辑驱动器（C:\、D:\ …）及其空间占用。
func handleDisks(w http.ResponseWriter, r *http.Request) {
	mask, _, _ := procGetLogicalDrives.Call()
	out := []diskInfo{}
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		drive := string(rune('A'+i)) + ":\\"
		total, free, avail, err := diskFreeSpace(drive)
		if err != nil || total == 0 {
			continue // 光驱、未就绪的可移动盘等跳过
		}
		used := total - free
		percent := 0.0
		if total > 0 {
			percent = float64(used) / float64(total) * 100
		}
		out = append(out, diskInfo{
			Mountpoint: drive, Device: drive, FSType: "ntfs",
			Total: total, Used: used, Free: avail, Percent: percent,
		})
	}
	writeJSON(w, map[string]any{"disks": out})
}
