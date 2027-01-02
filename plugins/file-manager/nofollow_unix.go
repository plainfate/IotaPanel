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

package plugin

import "syscall"

// oNoFollow 让 open 在【最后一个路径分量】是符号链接时直接失败（ELOOP），而不是跟随它。
//
// 为什么需要：任何「先校验、后打开」的流程都有时间差，校验通过后文件被换成指向根外的
// 软链，跟随打开就把根外文件读出来了（TOCTOU）。加上 O_NOFOLLOW 后，打开的要么是
// 刚校验的那个普通文件，要么直接失败，没有第三种结果。
// 只管最后一个分量：中间层目录由 verifyWithin 解析真实路径后再拼接来保证。
const oNoFollow = syscall.O_NOFOLLOW
