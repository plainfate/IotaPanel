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

// 平台相关：Windows 下的磁盘容量采集。
//
// Windows 没有 syscall.Statfs（也不存在 /proc），这里直接返回「不支持」的降级结果，
// 让插件在 Windows 上仍可编译、可启动：页面展示其余指标，磁盘一项显示原因。
package plugin

import "errors"

// errDiskUnsupported Windows 下无 statfs 等价实现时的提示
var errDiskUnsupported = errors.New("该平台暂不支持磁盘容量采集")

// diskUsageOf 在 Windows 上返回降级错误，不阻塞其余指标采集
func diskUsageOf(path string) (total, free uint64, err error) {
	return 0, 0, errDiskUnsupported
}
