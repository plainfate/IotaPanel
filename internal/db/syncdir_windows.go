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

package db

// syncDir 在 Windows 上直接返回 nil。
//
// 与 Unix 的差异（为什么这里做不了相同的事）：Win32 的 FlushFileBuffers 不接受目录句柄，
// 目录根本没有「可以打开并 flush 的句柄」这一路径；os.Open 目录虽能拿到句柄，
// 但 File.Sync 对其无意义/返回错误，反而会把一次成功的保存变成失败。
// Windows 上目录项（文件名→MFT 记录）的持久性由 NTFS 的日志（journal）保证，
// rename 是事务化的元数据操作，因此不需要、也无法在这里补一次目录 fsync。
func syncDir(string) error { return nil }
