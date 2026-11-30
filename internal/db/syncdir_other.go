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

//go:build !unix && !windows

package db

// syncDir 在既非 Unix 也非 Windows 的平台（js/wasm、plan9 等）上退化为空实现：
// 这些平台没有「对目录 fsync」的 POSIX 语义，写盘持久性只能依赖运行时的既有保证。
// 保留这个文件是为了让本包在任何 GOOS 下都能编译，而不只是三平台。
func syncDir(string) error { return nil }
