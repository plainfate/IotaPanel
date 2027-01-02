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

//go:build !unix

package plugin

// oNoFollow 在 Windows 等平台没有可直接使用的等价语义。
//
// 与 Unix 的差异说明：Win32 避免跟随重解析点（reparse point，即符号链接/junction）
// 需要给 CreateFile 传 FILE_FLAG_OPEN_REPARSE_POINT，而 os.OpenFile 不暴露该开关；
// 自己走 syscall.CreateFile 又要重写一整套句柄→*os.File 的转换（含路径前缀、长路径、
// 目录语义等），收益远小于风险。
// 因此这里退化为 0：安全性完全依赖调用前的 Lstat / verifyWithin 校验，
// 也就是说 Windows 上「校验与打开之间文件被换成链接」的竞态窗口仍然存在，
// 只是窗口极短（需要本地并发写权限）；Unix 上这个窗口被 O_NOFOLLOW 关掉。
//
// 另一个 Windows 专有差异记录在此（未在本插件内解决，属已知残余风险）：
// junction（目录联接）不需要管理员权限即可创建，而 Go 的 Lstat 只对
// IO_REPARSE_TAG_SYMLINK 置 ModeSymlink，filepath.EvalSymlinks 也不会解析 junction，
// 所以「FM_ROOT 内放一个指向根外的 junction」用 resolve/verifyWithin 拦不住（读路径仍可穿透）；
// 递归复制侧因为 junction 的 Lstat 既非目录也非普通文件，已在 copyPath 的 default 分支跳过。
// 彻底修复需要在 Windows 上用 FILE_FLAG_OPEN_REPARSE_POINT 打开并比较 GetFinalPathNameByHandle，
// 那是另一套平台实现，超出本次改动范围。
const oNoFollow = 0
